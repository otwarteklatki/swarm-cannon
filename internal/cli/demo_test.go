package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/beads"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/testutil"
	"github.com/otwarteklatki/swarm-cannon/internal/testutil/uxfixture"
)

// stewardDemoAppEnv makes TestStewardDemoHelperApp the app `sc demo` serves
// instead of a test: "fixture" serves the directory it is started in with
// the fixture's own file server, "never" prints and never listens.
const stewardDemoAppEnv = "SC_STEWARD_DEMO_APP"

// stewardDemoPidEnv names a file the helper writes its pid into.
const stewardDemoPidEnv = "SC_STEWARD_DEMO_PID"

// TestStewardDemoHelperApp is not a test: it is the app the demo tests
// serve. Run on its own it does nothing.
func TestStewardDemoHelperApp(_ *testing.T) {
	mode := os.Getenv(stewardDemoAppEnv)
	if mode == "" {
		return
	}
	if pidFile := os.Getenv(stewardDemoPidEnv); pidFile != "" {
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
	}
	if mode == "never" {
		fmt.Println("compiling assets")
		fmt.Println("waiting for a database that is not there")
		select {}
	}
	addr, err := uxfixture.Addr()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if err := uxfixture.Serve(context.Background(), addr, ".", nil); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// stewardDemoCommand is a serve command that runs the helper as mode.
func stewardDemoCommand(mode, pidFile string) string {
	q := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	return fmt.Sprintf("%s=%s %s=%s exec %s -test.run '^TestStewardDemoHelperApp$'",
		stewardDemoAppEnv, mode, stewardDemoPidEnv, q(pidFile), q(os.Args[0]))
}

// stewardLockedBuffer is a buffer a command writes while a test reads it.
type stewardLockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *stewardLockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *stewardLockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// stewardDemo is one `sc demo` running in the background.
type stewardDemo struct {
	stdout, stderr *stewardLockedBuffer
	cancel         context.CancelFunc
	done           chan int
}

// stewardDemoStart runs `sc demo <args>` until the test interrupts it.
func stewardDemoStart(t *testing.T, args ...string) *stewardDemo {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	d := &stewardDemo{stdout: &stewardLockedBuffer{}, stderr: &stewardLockedBuffer{}, cancel: cancel, done: make(chan int, 1)}
	go func() { d.done <- ExecuteContext(ctx, append([]string{"demo"}, args...), d.stdout, d.stderr) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-d.done:
		case <-time.After(testutil.Patience(30 * time.Second)):
		}
	})
	return d
}

var stewardDemoURL = regexp.MustCompile(`http://127\.0\.0\.1:\d+`)

// url waits for the base URL the command prints once the app answers.
func (d *stewardDemo) url(t *testing.T) string {
	t.Helper()
	deadline := time.Now().Add(testutil.Patience(60 * time.Second))
	for time.Now().Before(deadline) {
		select {
		case code := <-d.done:
			d.done <- code
			require.FailNowf(t, "sc demo exited before the app was up", "exit %d\nstdout: %s\nstderr: %s", code, d.stdout.String(), d.stderr.String())
		default:
		}
		if url := stewardDemoURL.FindString(d.stdout.String()); url != "" {
			return url
		}
		time.Sleep(20 * time.Millisecond)
	}
	require.FailNowf(t, "sc demo never printed a URL", "stdout: %s\nstderr: %s", d.stdout.String(), d.stderr.String())
	return ""
}

// interrupt ends the command the way Ctrl-C does and returns its exit code.
func (d *stewardDemo) interrupt(t *testing.T) int {
	t.Helper()
	d.cancel()
	select {
	case code := <-d.done:
		d.done <- code
		return code
	case <-time.After(testutil.Patience(60 * time.Second)):
		require.FailNow(t, "sc demo did not stop when interrupted")
		return -1
	}
}

func stewardDemoGet(t *testing.T, url string) string {
	t.Helper()
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}
	resp, err := client.Get(url) //nolint:noctx // a test against a local server
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, url)
	return string(body)
}

// stewardDemoGone waits until the app's process is gone.
func stewardDemoGone(t *testing.T, pidFile string) {
	t.Helper()
	data, err := os.ReadFile(pidFile)
	require.NoError(t, err, "the app never recorded its pid")
	pid, err := strconv.Atoi(string(data))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return true
		}
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			return false
		}
		i := strings.LastIndexByte(string(stat), ')')
		return i >= 0 && i+2 < len(stat) && stat[i+2] == 'Z'
	}, testutil.Patience(20*time.Second), 20*time.Millisecond, "the app (pid %d) outlived sc demo", pid)
}

// stewardDemoRepo is a git repository holding the UX fixture, with a repo
// config whose [steward] table is body, and state and config homes of its
// own.
func stewardDemoRepo(t *testing.T, body string) *testutil.FixtureRepo {
	t.Helper()
	cartridgeTestEnv(t)
	r := testutil.NewFixtureRepo(t, testutil.WithSource(uxfixture.Dir()))
	if body != "" {
		path := config.RepoConfigPath(r.Dir)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	}
	return r
}

// TestStewardDemoHelpGolden pins what `sc demo --help` says: the serve
// contract in one paragraph, what is served with and without a bead id, and
// what happens when the app never answers.
func TestStewardDemoHelpGolden(t *testing.T) {
	out, err := rootRun(t, "demo", "--help")
	require.NoError(t, err)
	rootGolden(t, "demo-help", out)
}

// TestStewardDemoCommand runs `sc demo` for real: the fixture is served from
// a throwaway copy of the default branch, a bead's worktree is served when
// it is still there, the copy and the app are gone after an interrupt, and
// an app that never answers is stopped and reported.
func TestStewardDemoCommand(t *testing.T) {
	t.Run("the default branch, until interrupted", func(t *testing.T) {
		pidFile := filepath.Join(t.TempDir(), "pid")
		r := stewardDemoRepo(t, "[steward]\nserve_command = "+strconv.Quote(stewardDemoCommand("fixture", pidFile))+"\nready_path = \"/flows.md\"\n")
		head := r.Head(t)
		// What is in the user's checkout but not committed is not the
		// default branch, and is not served.
		require.NoError(t, os.WriteFile(filepath.Join(r.Dir, "chat.html"), []byte("uncommitted"), 0o644))

		d := stewardDemoStart(t, "--repo", r.Dir, "--json")
		url := d.url(t)
		var report DemoReport
		require.NoError(t, json.Unmarshal([]byte(d.stdout.String()), &report), d.stdout.String())
		assert.Equal(t, url, report.URL)
		assert.Equal(t, DemoSourceDefaultBranch, report.Source)
		assert.Equal(t, "main", report.Branch)
		assert.Equal(t, head, report.Commit)
		assert.Empty(t, report.Bead)
		assert.Empty(t, report.Notes)
		assert.Equal(t, testutil.RealPath(t, r.Dir), testutil.RealPath(t, report.Repo))
		assert.True(t, strings.HasPrefix(report.Dir, filepath.Join(config.StateDir(r.Dir), "demo")+string(filepath.Separator)),
			"the copy lives in the state directory, outside the repository: %s", report.Dir)
		assert.Equal(t, "wt", filepath.Base(report.Dir))
		assert.DirExists(t, report.Dir)

		// The fixture, as committed.
		assert.Contains(t, stewardDemoGet(t, url+"/chat.html"), "Here is an editable task-tracking spreadsheet.")
		assert.Contains(t, stewardDemoGet(t, url+"/object.html"), "Showing 3 of 3 rows")
		assert.Contains(t, stewardDemoGet(t, url+"/clear.html"), "<h1>Settings</h1>")
		assert.Contains(t, stewardDemoGet(t, url+"/"), "<h1>Workspace</h1>")
		assert.Contains(t, d.stderr.String(), "starting the app in "+report.Dir+" (waiting up to 10m for /flows.md to answer)")

		assert.Zero(t, d.interrupt(t), "an interrupted demo is a stop, not a failure; stderr: %s", d.stderr.String())
		stewardDemoGone(t, pidFile)
		assert.NoDirExists(t, report.Dir, "the copy is removed")
		assert.NoDirExists(t, filepath.Dir(report.Dir))
		assert.NotContains(t, r.Git(t, "worktree", "list", "--porcelain"), report.Dir, "and so is its registration")
		_, err := net.DialTimeout("tcp", strings.TrimPrefix(url, "http://"), time.Second)
		require.Error(t, err, "nothing listens on the demo's port any more")
		assert.Equal(t, head, r.Head(t))
		data, err := os.ReadFile(filepath.Join(r.Dir, "chat.html"))
		require.NoError(t, err)
		assert.Equal(t, "uncommitted", string(data), "the user's checkout is untouched")
	})

	t.Run("a bead's worktree when it is still there", func(t *testing.T) {
		pidFile := filepath.Join(t.TempDir(), "pid")
		r := stewardDemoRepo(t, "[steward]\nserve_command = "+strconv.Quote(stewardDemoCommand("fixture", pidFile))+"\n")
		// The most recent run has a worktree for sc-7 with a change of its
		// own, and none for sc-8.
		run := "20260101-120000-abcd"
		wt := filepath.Join(config.RunDir(r.Dir, run), "wt", "sc-7")
		r.Git(t, "worktree", "add", "-q", wt, "-b", "sc/sc-7-fewer-actions")
		require.NoError(t, os.WriteFile(filepath.Join(wt, "chat.html"), []byte("<title>the bead's version</title>"), 0o644))

		d := stewardDemoStart(t, "--repo", r.Dir, "sc-7")
		url := d.url(t)
		assert.Equal(t, "<title>the bead's version</title>", stewardDemoGet(t, url+"/chat.html"))
		assert.Equal(t, "serving bead sc-7 (its worktree in run "+run+")\n"+url+"\n\npress Ctrl-C to stop\n", d.stdout.String())
		assert.Zero(t, d.interrupt(t))
		stewardDemoGone(t, pidFile)
		assert.FileExists(t, filepath.Join(wt, "chat.html"), "a bead's worktree is the run's, and is never removed")
		assert.Contains(t, r.Git(t, "worktree", "list", "--porcelain"), "sc/sc-7-fewer-actions")

		// A bead whose worktree is gone: the default branch, and a note.
		d = stewardDemoStart(t, "--repo", r.Dir, "sc-8")
		url = d.url(t)
		assert.Contains(t, stewardDemoGet(t, url+"/chat.html"), "Here is an editable task-tracking spreadsheet.")
		assert.Contains(t, d.stderr.String(), "note: bead sc-8 has no worktree left in the most recent run ("+run+"); serving the default branch instead")
		assert.Contains(t, d.stdout.String(), "serving main at "+r.Head(t)[:12]+"\n"+url+"\n")
		assert.Zero(t, d.interrupt(t))
	})

	t.Run("an app that never answers is stopped and reported", func(t *testing.T) {
		pidFile := filepath.Join(t.TempDir(), "pid")
		r := stewardDemoRepo(t, "[steward]\nserve_command = "+strconv.Quote(stewardDemoCommand("never", pidFile))+"\nserve_timeout = \"2s\"\n")
		d := stewardDemoStart(t, "--repo", r.Dir)
		var code int
		select {
		case code = <-d.done:
			d.done <- code
		case <-time.After(testutil.Patience(60 * time.Second)):
			require.FailNow(t, "sc demo did not give up on an app that never answered")
		}
		assert.Equal(t, 1, code)
		assert.Empty(t, d.stdout.String(), "no URL is printed for an app that is not up")
		stderr := d.stderr.String()
		assert.Contains(t, stderr, "the serve command printed:\n  compiling assets\n  waiting for a database that is not there\n")
		assert.Regexp(t, regexp.MustCompile(`sc: the app did not come up: no 2xx from GET http://127\.0\.0\.1:\d+/ within 2s \(steward\.serve_timeout\); the last attempt: nothing was listening\n$`), stderr)
		stewardDemoGone(t, pidFile)
		left, err := filepath.Glob(filepath.Join(config.StateDir(r.Dir), "demo", "*"))
		require.NoError(t, err)
		assert.Empty(t, left, "the copy is removed after a failure too")
		assert.NotContains(t, r.Git(t, "worktree", "list", "--porcelain"), filepath.Join(config.StateDir(r.Dir), "demo"))
	})

	t.Run("it needs a serve command, and nothing else", func(t *testing.T) {
		r := stewardDemoRepo(t, "")
		out, err := rootRun(t, "demo", "--repo", r.Dir)
		require.ErrorIs(t, err, ErrDemoNoServeCommand)
		assert.Equal(t, "sc demo needs steward.serve_command: the command that starts the app on 127.0.0.1:$SC_UX_PORT; set it under [steward] in "+
			config.RepoConfigPath(r.Dir), err.Error())
		assert.Empty(t, out)
		assert.NoDirExists(t, filepath.Join(config.StateDir(r.Dir), "demo"))

		notRepo := t.TempDir()
		_, err = rootRun(t, "demo", "--repo", notRepo)
		require.ErrorContains(t, err, "is not a git repository")
	})
}

// TestStewardDemoPrintsTheDemoInForce: `sc demo <bead-id>` prints the steps
// of the bead's demo in force after the base URL: the latest one its
// engineer gave, whether in an implementation report or beside its answers.
func TestStewardDemoPrintsTheDemoInForce(t *testing.T) {
	first := &domain.Demo{Steps: []domain.DemoStep{{Open: "/chat.html", LookFor: "twelve actions"}}}
	latest := &domain.Demo{
		Steps: []domain.DemoStep{
			{Open: "/chat.html", LookFor: "One row of actions under the reply."},
			{Open: "/chat.html", Do: "Open the More menu.", LookFor: "Translate in it."},
		},
		Notes: "No sign-in needed.",
	}
	raw, err := beads.EncodeBlock(domain.MessageResponse, domain.ResponseSet{
		Responses: []domain.Response{{ItemID: "visual-r1-demo", Action: domain.ActionFixed, Rationale: "steps below"}},
		Demo:      latest,
	})
	require.NoError(t, err)
	var asked domain.BeadID
	prev := demoBeadMessages
	demoBeadMessages = func(_ context.Context, _ string, bead domain.BeadID) ([]beads.Message, error) {
		asked = bead
		return []beads.Message{
			{Type: domain.MessageImplReport, Payload: domain.ImplReport{Summary: "grouped them", Demo: first}},
			{Type: domain.MessageResponse, Raw: raw, Payload: []domain.Response{{ItemID: "visual-r1-demo", Action: domain.ActionFixed}}},
		}, nil
	}
	t.Cleanup(func() { demoBeadMessages = prev })

	pidFile := filepath.Join(t.TempDir(), "pid")
	r := stewardDemoRepo(t, "[steward]\nserve_command = "+strconv.Quote(stewardDemoCommand("fixture", pidFile))+"\n")
	run := "20260101-120000-abcd"
	wt := filepath.Join(config.RunDir(r.Dir, run), "wt", "sc-7")
	r.Git(t, "worktree", "add", "-q", wt, "-b", "sc/sc-7-fewer-actions")

	d := stewardDemoStart(t, "--repo", r.Dir, "sc-7")
	url := d.url(t)
	assert.Equal(t, domain.BeadID("sc-7"), asked)
	assert.Equal(t, "serving bead sc-7 (its worktree in run "+run+")\n"+url+"\n\n"+
		"demo steps for bead sc-7:\n\n"+
		"1. Open `/chat.html`.\n   Look for: One row of actions under the reply.\n"+
		"2. Open `/chat.html`. Open the More menu.\n   Look for: Translate in it.\n\n"+
		"Notes: No sign-in needed.\n\npress Ctrl-C to stop\n", d.stdout.String())
	assert.Zero(t, d.interrupt(t))
	stewardDemoGone(t, pidFile)

	// --json carries the same demo.
	d = stewardDemoStart(t, "--repo", r.Dir, "--json", "sc-7")
	_ = d.url(t)
	var report DemoReport
	require.NoError(t, json.Unmarshal([]byte(d.stdout.String()), &report), d.stdout.String())
	assert.Equal(t, latest, report.Demo)
	assert.Zero(t, d.interrupt(t))
	stewardDemoGone(t, pidFile)

	// No demo on the bead: a note, and no steps.
	demoBeadMessages = func(context.Context, string, domain.BeadID) ([]beads.Message, error) { return nil, nil }
	d = stewardDemoStart(t, "--repo", r.Dir, "sc-7")
	url = d.url(t)
	assert.Equal(t, "serving bead sc-7 (its worktree in run "+run+")\n"+url+"\n\npress Ctrl-C to stop\n", d.stdout.String())
	assert.Contains(t, d.stderr.String(), "note: bead sc-7 has no visual demo steps recorded")
	assert.Zero(t, d.interrupt(t))
}
