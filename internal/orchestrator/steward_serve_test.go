package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/testutil"
)

// The serve tests need a real program for the serve command: something
// that binds the port it is given, forks, prints, ignores a signal. The
// test binary plays it. A serve command re-runs this binary with
// stewardServeAppEnv set, and TestStewardServeHelperApp then behaves as the
// app that variable names instead of as a test.
const (
	// stewardServeAppEnv selects what the helper does; see
	// stewardServeApp.
	stewardServeAppEnv = "SC_STEWARD_HELPER_APP"
	// stewardServeDirEnv is where the helper writes what it saw: its
	// environment, its children's pids and the requests it was sent.
	stewardServeDirEnv = "SC_STEWARD_HELPER_DIR"
	// stewardServeUnreadyEnv is how many requests to /ready get a 503
	// before the first 200.
	stewardServeUnreadyEnv = "SC_STEWARD_HELPER_UNREADY"
)

// stewardServeSeen is what the helper records about itself.
type stewardServeSeen struct {
	Port     string `json:"port"`
	BaseURL  string `json:"base_url"`
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Dir      string `json:"dir"`
	Home     string `json:"home"`
	PID      int    `json:"pid"`
	Child    int    `json:"child"`
	Detached int    `json:"detached"`
}

// TestStewardServeHelperApp is not a test: it is the app the serve tests
// serve. Run on its own it does nothing.
func TestStewardServeHelperApp(_ *testing.T) {
	if mode := os.Getenv(stewardServeAppEnv); mode != "" {
		stewardServeApp(mode)
	}
}

// stewardServeApp is the served app. It never returns.
//
//	serve      listen on 127.0.0.1:$SC_UX_PORT with one child in its process
//	           group and, on Linux, one that left it for a session of its own
//	stubborn   the same, and ignore SIGTERM
//	silent     print a long log and never listen
//	exit       complain on standard error and exit 3
//	redirect   listen, and answer the ready path with a redirect
func stewardServeApp(mode string) {
	dir := os.Getenv(stewardServeDirEnv)
	id := os.Getenv(ServeEnvID)
	cwd, _ := os.Getwd()
	seen := stewardServeSeen{
		Port: os.Getenv(ServeEnvPort), BaseURL: os.Getenv(ServeEnvBaseURL), ID: id, Kind: os.Getenv(ServeEnvKind),
		Dir: cwd, Home: os.Getenv("HOME"), PID: os.Getpid(),
	}
	record := func() {
		data, _ := json.Marshal(seen)
		_ = os.WriteFile(filepath.Join(dir, id+".json"), data, 0o600)
	}

	switch mode {
	case "exit":
		record()
		fmt.Fprintln(os.Stderr, "boom: the database is not there")
		os.Exit(3)
	case "silent":
		record()
		fmt.Println("line 1 is long gone by the time anybody reads the tail")
		for i := 2; i <= 400; i++ {
			fmt.Printf("line %d of the boot log, padded so the log is far longer than the tail\n", i)
		}
		fmt.Println("\x1b[31mconnecting with API_TOKEN=hunter2secret\x1b[0m")
		fmt.Println("last line before hanging")
		_ = os.WriteFile(filepath.Join(dir, id+".printed"), nil, 0o600)
		select {}
	}

	if mode == "stubborn" {
		signal.Ignore(syscall.SIGTERM)
	}
	// A child in the app's own process group, and one that left it: what a
	// dev server that forks a watcher, or a database, looks like.
	child := exec.Command("sleep", "300")
	if child.Start() == nil {
		seen.Child = child.Process.Pid
	}
	if runtime.GOOS == "linux" {
		detached := exec.Command("sleep", "300")
		detached.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if detached.Start() == nil {
			seen.Detached = detached.Process.Pid
		}
	}
	record()

	unready, _ := strconv.Atoi(os.Getenv(stewardServeUnreadyEnv))
	var mu sync.Mutex
	asked := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/ready", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		asked++
		n := asked
		_ = os.WriteFile(filepath.Join(dir, id+".asked"), []byte(strconv.Itoa(n)), 0o600)
		mu.Unlock()
		switch {
		case mode == "redirect":
			w.Header().Set("Location", "/")
			w.WriteHeader(http.StatusFound)
		case n <= unready:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			fmt.Fprint(w, "ready")
		}
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "served by "+id) })
	fmt.Println("listening on", seen.BaseURL)
	if err := http.ListenAndServe(net.JoinHostPort("127.0.0.1", seen.Port), mux); err != nil { //nolint:gosec // a test helper on loopback
		fmt.Fprintln(os.Stderr, err)
		os.Exit(4)
	}
}

// stewardServeCommand is a serve command that runs the helper as mode,
// recording into dir.
func stewardServeCommand(dir, mode string, unready int) string {
	return fmt.Sprintf("%s=%s %s=%s %s=%d exec %s -test.run '^TestStewardServeHelperApp$'",
		stewardServeAppEnv, mode, stewardServeDirEnv, stewardServeQuote(dir), stewardServeUnreadyEnv, unready,
		stewardServeQuote(os.Args[0]))
}

func stewardServeQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// stewardServeRead waits for the helper's record of the copy id.
func stewardServeRead(t *testing.T, dir, id string) stewardServeSeen {
	t.Helper()
	var seen stewardServeSeen
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(filepath.Join(dir, id+".json"))
		return err == nil && json.Unmarshal(data, &seen) == nil
	}, testutil.Patience(10*time.Second), 10*time.Millisecond, "the helper never recorded what it saw")
	return seen
}

// stewardServeOnlyRecord returns the one record in dir, for a copy that
// never came up and so never told the test its id.
func stewardServeOnlyRecord(t *testing.T, dir string) stewardServeSeen {
	t.Helper()
	var names []string
	require.Eventually(t, func() bool {
		names, _ = filepath.Glob(filepath.Join(dir, "*.json"))
		return len(names) == 1
	}, testutil.Patience(10*time.Second), 10*time.Millisecond, "expected one helper record in %s", dir)
	return stewardServeRead(t, dir, strings.TrimSuffix(filepath.Base(names[0]), ".json"))
}

// stewardServeGone reports whether a process is gone: no such pid, or a
// zombie that only waits to be reaped.
func stewardServeGone(pid int) bool {
	if pid <= 0 {
		return true
	}
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return true
	}
	if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		// "pid (comm) state …": the state follows the last ")".
		if i := strings.LastIndexByte(string(data), ')'); i >= 0 && i+2 < len(data) {
			return data[i+2] == 'Z'
		}
	}
	return false
}

// stewardServeAllGone waits until the app, its child and the process that
// left its group are all gone.
func stewardServeAllGone(t *testing.T, seen stewardServeSeen, why string) {
	t.Helper()
	for name, pid := range map[string]int{"the app": seen.PID, "its child": seen.Child, "the process that left its group": seen.Detached} {
		require.Eventuallyf(t, func() bool { return stewardServeGone(pid) },
			testutil.Patience(10*time.Second), 20*time.Millisecond, "%s (pid %d) is still running %s", name, pid, why)
	}
}

func stewardServeGet(t *testing.T, url string) (int, string) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}
	resp, err := client.Get(url) //nolint:noctx // a test helper
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

// TestStewardServeLifecycle is the serve contract, against a real process:
// the four variables and the working directory the command is given, the
// ready polling, the timeout and what it is reported with, the copy and
// everything it started being gone after Stop and after the context ends,
// and two copies never sharing a port or an id.
func TestStewardServeLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fast := func(o ServeOptions) ServeOptions {
		if o.PollInterval == 0 {
			o.PollInterval = 20 * time.Millisecond
		}
		if o.Timeout == 0 {
			o.Timeout = testutil.Patience(30 * time.Second)
		}
		if o.Grace == 0 {
			o.Grace = 2 * time.Second
		}
		return o
	}

	t.Run("the contract, ready polling, stop, and two copies", func(t *testing.T) {
		t.Parallel()
		dir, wt, wt2 := t.TempDir(), t.TempDir(), t.TempDir()
		srv := NewAppServer(fast(ServeOptions{Command: stewardServeCommand(dir, "serve", 2), ReadyPath: "/ready", MaxServers: 2}))
		assert.Equal(t, 2, srv.MaxServers())

		app, err := srv.Serve(ctx, ServeRequest{Dir: wt, Kind: ServeVisual})
		require.NoError(t, err)
		t.Cleanup(app.Stop)

		// What the command was given.
		seen := stewardServeRead(t, dir, app.ID)
		assert.Regexp(t, regexp.MustCompile(`^visual_[0-9a-f]{10}$`), app.ID)
		assert.Regexp(t, regexp.MustCompile(`^[A-Za-z0-9_]+$`), app.ID, "letters, digits and _ only")
		assert.Equal(t, app.ID, seen.ID)
		assert.Equal(t, strconv.Itoa(app.Port), seen.Port)
		assert.Equal(t, "http://127.0.0.1:"+strconv.Itoa(app.Port), app.BaseURL)
		assert.Equal(t, app.BaseURL, seen.BaseURL)
		assert.Equal(t, "visual", seen.Kind)
		assert.Equal(t, ServeVisual, app.Kind)
		assert.Equal(t, testutil.RealPath(t, wt), testutil.RealPath(t, seen.Dir), "the command runs in the worktree being served")
		assert.Equal(t, wt, app.Dir)
		assert.Equal(t, os.Getenv("HOME"), seen.Home, "the command has the user's environment")

		// Serve came back only once the ready path answered 2xx: two 503s
		// came first.
		asked, err := os.ReadFile(filepath.Join(dir, app.ID+".asked"))
		require.NoError(t, err)
		n, err := strconv.Atoi(string(asked))
		require.NoError(t, err)
		assert.GreaterOrEqual(t, n, 3, "two unready answers, then the first 2xx")
		status, body := stewardServeGet(t, app.BaseURL+"/")
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, "served by "+app.ID, body)
		select {
		case <-app.Done():
			require.Fail(t, "a running copy is not done")
		default:
		}
		assert.NoError(t, app.Err())
		assert.Contains(t, app.Output(), "listening on "+app.BaseURL)
		assert.Equal(t, 1, srv.Serving())

		// A second copy has its own port and its own id.
		app2, err := srv.Serve(ctx, ServeRequest{Dir: wt2, Kind: ServeAudit})
		require.NoError(t, err)
		t.Cleanup(app2.Stop)
		seen2 := stewardServeRead(t, dir, app2.ID)
		assert.Regexp(t, regexp.MustCompile(`^audit_[0-9a-f]{10}$`), app2.ID)
		assert.NotEqual(t, app.ID, app2.ID)
		assert.NotEqual(t, app.Port, app2.Port)
		assert.NotEqual(t, seen.Port, seen2.Port)
		assert.Equal(t, "audit", seen2.Kind)
		assert.Equal(t, testutil.RealPath(t, wt2), testutil.RealPath(t, seen2.Dir))
		_, body2 := stewardServeGet(t, app2.BaseURL+"/")
		assert.Equal(t, "served by "+app2.ID, body2)
		_, body = stewardServeGet(t, app.BaseURL+"/")
		assert.Equal(t, "served by "+app.ID, body, "the first copy is untouched by the second")
		assert.Equal(t, 2, srv.Serving())

		// max_servers: a third copy waits for a slot, and gives up with the
		// context.
		waitCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		_, err = srv.Serve(waitCtx, ServeRequest{Dir: wt, Kind: ServeVisual})
		cancel()
		var se *ServeError
		require.ErrorAs(t, err, &se)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Contains(t, se.Reason, "waiting for a free server slot (steward.max_servers)")
		assert.Equal(t, 2, srv.Serving(), "a copy that never got a slot holds none")

		// Stop: the app, its child and the process that left its group are
		// gone, and the port is closed.
		app.Stop()
		select {
		case <-app.Done():
		default:
			require.Fail(t, "Stop returned before the copy was gone")
		}
		assert.NoError(t, app.Err(), "a copy that was stopped did not fail")
		stewardServeAllGone(t, seen, "after Stop")
		_, err = net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", seen.Port), time.Second)
		require.Error(t, err, "something still listens on the stopped copy's port")
		app.Stop() // a second Stop is nothing
		assert.Equal(t, 1, srv.Serving())

		// Audits hold at most one copy, even with a slot free.
		waitCtx, cancel = context.WithTimeout(ctx, 300*time.Millisecond)
		_, err = srv.Serve(waitCtx, ServeRequest{Dir: wt, Kind: ServeAudit})
		cancel()
		require.ErrorAs(t, err, &se)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, 1, srv.Serving())

		// The freed slot serves the next copy.
		app3, err := srv.Serve(ctx, ServeRequest{Dir: wt, Kind: ServeDemo})
		require.NoError(t, err)
		seen3 := stewardServeRead(t, dir, app3.ID)
		assert.Equal(t, "demo", seen3.Kind)
		assert.Regexp(t, regexp.MustCompile(`^demo_[0-9a-f]{10}$`), app3.ID)

		// StopAll stops what is left and refuses anything new.
		srv.StopAll()
		for _, a := range []*ServedApp{app2, app3} {
			select {
			case <-a.Done():
			default:
				require.Fail(t, "StopAll returned before copy "+a.ID+" was gone")
			}
		}
		stewardServeAllGone(t, seen2, "after StopAll")
		stewardServeAllGone(t, seen3, "after StopAll")
		assert.Zero(t, srv.Serving())
		_, err = srv.Serve(ctx, ServeRequest{Dir: wt, Kind: ServeDemo})
		require.ErrorAs(t, err, &se)
		assert.Contains(t, se.Error(), "the app server is shut down")
	})

	t.Run("the context ending stops the copy", func(t *testing.T) {
		t.Parallel()
		dir, wt := t.TempDir(), t.TempDir()
		srv := NewAppServer(fast(ServeOptions{Command: stewardServeCommand(dir, "serve", 0), ReadyPath: "/ready"}))
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		app, err := srv.Serve(runCtx, ServeRequest{Dir: wt, Kind: ServeAudit})
		require.NoError(t, err)
		t.Cleanup(app.Stop)
		seen := stewardServeRead(t, dir, app.ID)
		require.False(t, stewardServeGone(seen.PID))
		require.False(t, stewardServeGone(seen.Child))

		cancel()
		select {
		case <-app.Done():
		case <-time.After(testutil.Patience(20 * time.Second)):
			require.Fail(t, "the copy outlived its context")
		}
		stewardServeAllGone(t, seen, "after the context ended")
		require.Error(t, app.Err(), "nobody called Stop: the copy says why it is gone")
		assert.ErrorIs(t, app.Err(), context.Canceled)
		assert.Zero(t, srv.Serving(), "its slot is free again")
		app.Stop() // stopping what is already gone is nothing
	})

	t.Run("a copy that ignores SIGTERM is killed after the grace period", func(t *testing.T) {
		t.Parallel()
		dir, wt := t.TempDir(), t.TempDir()
		srv := NewAppServer(fast(ServeOptions{Command: stewardServeCommand(dir, "stubborn", 0), ReadyPath: "/ready", Grace: 200 * time.Millisecond}))
		app, err := srv.Serve(ctx, ServeRequest{Dir: wt, Kind: ServeVisual})
		require.NoError(t, err)
		seen := stewardServeRead(t, dir, app.ID)
		stopped := make(chan struct{})
		go func() { app.Stop(); close(stopped) }()
		select {
		case <-stopped:
		case <-time.After(testutil.Patience(20 * time.Second)):
			require.Fail(t, "Stop did not return for a copy that ignores SIGTERM")
		}
		stewardServeAllGone(t, seen, "after Stop")
	})

	t.Run("no 2xx in time is a failure with the output tail", func(t *testing.T) {
		t.Parallel()
		dir, wt := t.TempDir(), t.TempDir()
		srv := NewAppServer(fast(ServeOptions{
			Command: stewardServeCommand(dir, "silent", 0), ReadyPath: "/ready",
			Timeout: testutil.Patience(1500 * time.Millisecond),
		}))
		started := time.Now()
		app, err := srv.Serve(ctx, ServeRequest{Dir: wt, Kind: ServeVisual})
		require.Nil(t, app)
		var se *ServeError
		require.ErrorAs(t, err, &se)
		assert.GreaterOrEqual(t, time.Since(started), time.Second, "it waited for the timeout")
		seen := stewardServeOnlyRecord(t, dir)
		require.FileExists(t, filepath.Join(dir, seen.ID+".printed"), "the helper had not finished printing; the machine is too slow for this timeout")

		assert.Equal(t, "orchestrator: the app did not come up: "+se.Reason, se.Error())
		assert.Contains(t, se.Reason, "no 2xx from GET http://127.0.0.1:"+seen.Port+"/ready within ")
		assert.Contains(t, se.Reason, "(steward.serve_timeout)")
		assert.Contains(t, se.Reason, "nothing was listening")
		assert.Equal(t, wt, se.Dir)
		assert.NotContains(t, se.Error(), "line 399", "the one-line error does not carry the output")

		// The last 4 KiB, from a line boundary, scrubbed and masked.
		// (Standard error is part of the output too: the command that
		// exits, below, is reported with what it wrote there. The two
		// streams are read separately, so a line's place among the other
		// stream's lines is not promised.)
		assert.LessOrEqual(t, len(se.Output), ServeOutputTail)
		assert.Greater(t, len(se.Output), ServeOutputTail/2, "a full tail, not a fragment")
		assert.True(t, strings.HasSuffix(se.Output, "last line before hanging"), "the tail ends with the last thing printed: %q", se.Output[max(0, len(se.Output)-80):])
		assert.NotContains(t, se.Output, "line 1 is long gone")
		first, _, _ := strings.Cut(se.Output, "\n")
		assert.Regexp(t, regexp.MustCompile(`^line \d+ of the boot log, padded`), first, "the tail starts at a line boundary")
		assert.Contains(t, se.Output, "line 400 of the boot log")
		assert.NotContains(t, se.Output, "hunter2secret", "a secret in the output is masked")
		assert.Contains(t, se.Output, "API_TOKEN=")
		assert.NotContains(t, se.Output, "\x1b", "terminal controls are scrubbed")
		assert.Equal(t, se.Reason+"\n\n"+se.Output, se.Detail())

		// It was stopped like any other copy.
		stewardServeAllGone(t, seen, "after the timeout")
		assert.Zero(t, srv.Serving())
	})

	t.Run("a command that exits is reported at once, with why", func(t *testing.T) {
		t.Parallel()
		dir, wt := t.TempDir(), t.TempDir()
		srv := NewAppServer(fast(ServeOptions{Command: stewardServeCommand(dir, "exit", 0), Timeout: 10 * time.Minute}))
		done := make(chan error, 1)
		go func() {
			_, err := srv.Serve(ctx, ServeRequest{Dir: wt, Kind: ServeDemo})
			done <- err
		}()
		var err error
		select {
		case err = <-done:
		case <-time.After(testutil.Patience(30 * time.Second)):
			require.Fail(t, "Serve waited for the timeout although the command had exited")
		}
		var se *ServeError
		require.ErrorAs(t, err, &se)
		assert.Equal(t, "the serve command exited before the app answered: exit status 3", se.Reason)
		assert.Equal(t, "boom: the database is not there", se.Output)
		assert.Zero(t, srv.Serving())
	})

	t.Run("a redirect is not an answer", func(t *testing.T) {
		t.Parallel()
		dir, wt := t.TempDir(), t.TempDir()
		srv := NewAppServer(fast(ServeOptions{
			Command: stewardServeCommand(dir, "redirect", 0), ReadyPath: "/ready",
			Timeout: testutil.Patience(1500 * time.Millisecond),
		}))
		_, err := srv.Serve(ctx, ServeRequest{Dir: wt, Kind: ServeDemo})
		var se *ServeError
		require.ErrorAs(t, err, &se)
		assert.Contains(t, se.Reason, "the last attempt: status 302")
		stewardServeAllGone(t, stewardServeOnlyRecord(t, dir), "after the timeout")
	})

	t.Run("what cannot be served is refused before anything starts", func(t *testing.T) {
		t.Parallel()
		dir, wt := t.TempDir(), t.TempDir()
		for _, tc := range []struct {
			name, command string
			req           ServeRequest
			want          string
		}{
			{"no command", "  ", ServeRequest{Dir: wt, Kind: ServeDemo}, "no steward.serve_command is configured"},
			{"no directory", "true", ServeRequest{Kind: ServeDemo}, "no directory to serve was named"},
			{"a directory that is not there", "true", ServeRequest{Dir: filepath.Join(wt, "gone"), Kind: ServeDemo}, "is not a directory to serve"},
			{"an unknown kind", "true", ServeRequest{Dir: wt, Kind: "browse"}, `"browse" is not a kind of served copy`},
		} {
			srv := NewAppServer(fast(ServeOptions{Command: tc.command}))
			app, err := srv.Serve(ctx, tc.req)
			require.Nil(t, app, tc.name)
			var se *ServeError
			require.ErrorAs(t, err, &se, tc.name)
			assert.Contains(t, se.Reason, tc.want, tc.name)
			assert.Zero(t, srv.Serving(), tc.name)
		}
		left, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Empty(t, left)

		// The defaults of a server whose options leave them out.
		d := NewAppServer(ServeOptions{Command: "true"})
		assert.Equal(t, 1, d.MaxServers())
		assert.Equal(t, "/", d.opts.ReadyPath)
		assert.Equal(t, 10*time.Minute, d.opts.Timeout)
		assert.Equal(t, time.Second, d.opts.PollInterval)
		assert.Equal(t, DefaultServeGrace, d.opts.Grace)
	})

	t.Run("the seam: a fake copy", func(t *testing.T) {
		t.Parallel()
		stops := 0
		fake := ServingFunc(func(_ context.Context, req ServeRequest) (*ServedApp, error) {
			return NewServedApp("http://127.0.0.1:4000", 4000, "audit_fake", req.Kind, req.Dir, func() { stops++ }), nil
		})
		var serving AppServing = fake
		app, err := serving.Serve(ctx, ServeRequest{Dir: "/wt", Kind: ServeAudit})
		require.NoError(t, err)
		assert.Equal(t, "http://127.0.0.1:4000", app.BaseURL)
		assert.Equal(t, "/wt", app.Dir)
		select {
		case <-app.Done():
			require.Fail(t, "a fake copy runs until it is stopped")
		default:
		}
		app.Stop()
		app.Stop()
		<-app.Done()
		assert.Equal(t, 1, stops, "stop is called once")
		assert.NoError(t, app.Err())
		assert.Empty(t, app.Output())
		var none *ServedApp
		none.Stop() // nil is safe to stop
	})
}
