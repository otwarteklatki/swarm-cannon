package cartridge

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/config"
)

// stewardLiveHits records the requests one test server received.
type stewardLiveHits struct {
	mu   sync.Mutex
	urls []string
}

func (h *stewardLiveHits) add(u string) {
	h.mu.Lock()
	h.urls = append(h.urls, u)
	h.mu.Unlock()
}

func (h *stewardLiveHits) take() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.urls
	h.urls = nil
	return out
}

// stewardLiveServe starts an HTTP server on addr that records every request
// (a WebSocket handshake is one) before handing it to handler.
func stewardLiveServe(t *testing.T, addr string, handler http.HandlerFunc) (*stewardLiveHits, string) {
	t.Helper()
	hits := &stewardLiveHits{}
	ln, err := net.Listen("tcp", addr)
	require.NoError(t, err)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.add(r.URL.RequestURI())
		handler(w, r)
	}))
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	return hits, port
}

// stewardLiveOtherAddress returns an IPv4 address of this machine that is
// not loopback, so "another machine" can be tested without leaving this one.
func stewardLiveOtherAddress() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && !ipn.IP.IsLoopback() && ipn.IP.To4() != nil && ipn.IP.IsPrivate() {
			return ipn.IP.String()
		}
	}
	return ""
}

// stewardLiveClient speaks MCP to a server over its standard streams.
type stewardLiveClient struct {
	t       *testing.T
	stdin   io.WriteCloser
	replies chan map[string]any
	nextID  int
}

func (c *stewardLiveClient) send(msg map[string]any) {
	c.t.Helper()
	msg["jsonrpc"] = "2.0"
	data, err := json.Marshal(msg)
	require.NoError(c.t, err)
	_, err = c.stdin.Write(append(data, '\n'))
	require.NoError(c.t, err)
}

// request sends one request and waits for its reply.
func (c *stewardLiveClient) request(method string, params any) map[string]any {
	c.t.Helper()
	c.nextID++
	id := float64(c.nextID)
	c.send(map[string]any{"id": c.nextID, "method": method, "params": params})
	deadline := time.After(3 * time.Minute)
	for {
		select {
		case msg, ok := <-c.replies:
			require.True(c.t, ok, "the browser server closed its output while %s was pending", method)
			if msg["id"] == id && msg["method"] == nil {
				return msg
			}
		case <-deadline:
			require.FailNow(c.t, "the browser server did not answer "+method)
		}
	}
}

// call runs one tool and returns its text and whether the tool reported an
// error.
func (c *stewardLiveClient) call(tool string, args map[string]any) (string, bool) {
	c.t.Helper()
	msg := c.request("tools/call", map[string]any{"name": tool, "arguments": args})
	require.Nil(c.t, msg["error"], "%s: %v", tool, msg["error"])
	result, _ := msg["result"].(map[string]any)
	var text []string
	content, _ := result["content"].([]any)
	for _, part := range content {
		if p, ok := part.(map[string]any); ok && p["type"] == "text" {
			text = append(text, fmt.Sprint(p["text"]))
		}
	}
	isError, _ := result["isError"].(bool)
	return strings.Join(text, "\n"), isError
}

// stewardLiveBrowser starts the real pinned browser server for origin the
// way a browse firing does (Browser.ServerCommand), in a directory standing
// in for the agent's worktree, and completes the MCP handshake. The server
// and everything it started are killed when the test ends.
func stewardLiveBrowser(t *testing.T, origin string) (client *stewardLiveClient, b Browser, worktree string) {
	t.Helper()
	if os.Getenv("SC_BROWSER_LIVE") == "" {
		t.Skip("set SC_BROWSER_LIVE=1 to start the real browser server")
	}
	state := t.TempDir()
	worktree = t.TempDir()
	b = Browser{
		Command:       config.DefaultBrowserCommand(),
		Origin:        origin,
		ScreenshotDir: filepath.Join(state, "shots"),
		Viewports:     []string{"1280x800", "390x844"},
		ConfigDir:     state,
	}
	if exe := os.Getenv("SC_BROWSER_EXECUTABLE"); exe != "" {
		b.Command = append(b.Command, "--executable-path", exe)
	}
	require.NoError(t, os.MkdirAll(b.ScreenshotDir, 0o700))
	argv, err := b.ServerCommand()
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // the command under test
	cmd.Dir = worktree                                    // where the CLI would start it: the agent's worktree
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stderr = io.Discard
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = stdin.Close()
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
		}
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	})

	client = &stewardLiveClient{t: t, stdin: stdin, replies: make(chan map[string]any, 16)}
	go func() {
		defer close(client.replies)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 1<<20), 64<<20)
		for sc.Scan() {
			var msg map[string]any
			if json.Unmarshal(sc.Bytes(), &msg) == nil {
				client.replies <- msg
			}
		}
	}()

	// A client that advertises workspace roots, as Claude Code does: the
	// server must not ask for them (--ignore-roots).
	hello := client.request("initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{"roots": map[string]any{"listChanged": true}},
		"clientInfo":      map[string]any{"name": "sc-live-test", "version": "0"},
	})
	require.Nil(t, hello["error"], "initialize: %v", hello["error"])
	client.send(map[string]any{"method": "notifications/initialized"})
	return client, b, worktree
}

// TestStewardLiveBrowserHoldsOneOrigin starts the real pinned browser server
// exactly as a browse firing would (Browser.ServerCommand) and tries to
// leave the one origin it was given: directly, through redirects the served
// app issues, and through everything a page can load or open. Neither a
// server on another loopback port nor one on a non-loopback address may
// receive a single request. It also checks where screenshots can be written.
//
// It needs npx, the network (to fetch the pinned package once) and a
// Chromium, so it runs only with SC_BROWSER_LIVE=1 and never in CI.
// SC_BROWSER_EXECUTABLE names a chrome binary to use instead of the build
// the pinned release downloads.
func TestStewardLiveBrowserHoldsOneOrigin(t *testing.T) {
	if os.Getenv("SC_BROWSER_LIVE") == "" {
		t.Skip("set SC_BROWSER_LIVE=1 to start the real browser server")
	}

	other, otherPort := stewardLiveServe(t, "127.0.0.1:0", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		fmt.Fprint(w, "<title>other loopback port</title>")
	})
	otherURL := "http://127.0.0.1:" + otherPort
	var away *stewardLiveHits
	awayURL := ""
	if ip := stewardLiveOtherAddress(); ip != "" {
		var awayPort string
		away, awayPort = stewardLiveServe(t, "0.0.0.0:0", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			fmt.Fprint(w, "<title>another address</title>")
		})
		awayURL = "http://" + net.JoinHostPort(ip, awayPort)
	} else {
		t.Log("this machine has no private non-loopback IPv4 address; only another loopback port is tested")
	}
	targets := []string{otherURL}
	if awayURL != "" {
		targets = append(targets, awayURL)
	}

	served, servedPort := stewardLiveServe(t, "127.0.0.1:0", func(w http.ResponseWriter, r *http.Request) {
		to := r.URL.Query().Get("to")
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, "<title>served</title><h1>Served</h1><button>Press</button>")
		case "/redirect":
			http.Redirect(w, r, to+"/redirected", http.StatusFound)
		case "/loads":
			ws := "ws" + strings.TrimPrefix(to, "http")
			fmt.Fprintf(w, `<title>loads</title><img src="%[1]s/img"><img src="/redirect?to=%[1]s"><iframe src="%[1]s/frame"></iframe>
<script>fetch("%[1]s/fetch").catch(()=>{}); try { new WebSocket("%[2]s/ws") } catch (e) {}</script>`, to, ws)
		case "/meta":
			fmt.Fprintf(w, `<title>meta</title><meta http-equiv="refresh" content="0;url=%s/meta">`, to)
		case "/script":
			fmt.Fprintf(w, `<title>script</title><script>location.href=%q</script>`, to+"/script")
		case "/popup":
			fmt.Fprintf(w, `<title>popup</title><script>window.open(%q)</script>`, to+"/popup")
		default:
			http.NotFound(w, r)
		}
	})
	origin := "http://127.0.0.1:" + servedPort

	client, b, worktree := stewardLiveBrowser(t, origin)
	state := b.ConfigDir

	// The tool list is the one both claude.BrowserTools and
	// claude.BrowserWithheldTools were classified from.
	list := client.request("tools/list", map[string]any{})
	result, _ := list["result"].(map[string]any)
	var offered []string
	tools, _ := result["tools"].([]any)
	for _, tool := range tools {
		if m, ok := tool.(map[string]any); ok {
			offered = append(offered, fmt.Sprint(m["name"]))
		}
	}
	pinned := strings.Fields(stewardRepoFile(t, "testdata", "browser", "tools.txt"))
	sort.Strings(offered)
	sort.Strings(pinned)
	require.Equal(t, pinned, offered, "the server's tool list is not testdata/browser/tools.txt")

	// reached reports which of the forbidden servers a step touched.
	reached := func() []string {
		time.Sleep(1500 * time.Millisecond)
		got := other.take()
		if away != nil {
			got = append(got, away.take()...)
		}
		return got
	}
	navigate := func(url string) (string, bool) {
		t.Helper()
		return client.call("browser_navigate", map[string]any{"url": url})
	}
	// home returns to the served origin. Chromium may still be showing the
	// error page of a navigation that was just refused, which interrupts
	// the next one, so it is given a moment and a second try.
	home := func() string {
		t.Helper()
		var text string
		for range 3 {
			time.Sleep(1500 * time.Millisecond)
			var failed bool
			if text, failed = navigate(origin + "/"); !failed {
				return text
			}
		}
		require.FailNow(t, "the served origin must be reachable", text)
		return ""
	}

	text := home()
	assert.Contains(t, text, "Page Title: served")
	assert.NotContains(t, text, "### Snapshot", "an action's reply carries no snapshot (--snapshot-mode none)")
	assert.Contains(t, served.take(), "/")
	require.Empty(t, reached())

	var failed bool
	for _, to := range targets {
		text, failed = navigate(to + "/direct")
		assert.True(t, failed, "navigating straight to %s must fail: %s", to, text)
		assert.Empty(t, reached(), "direct navigation reached %s", to)

		text, failed = navigate(origin + "/redirect?to=" + to)
		assert.True(t, failed, "a redirect to %s must fail: %s", to, text)
		assert.Empty(t, reached(), "a redirect from the served app reached %s", to)

		for _, path := range []string{"/loads", "/meta", "/script", "/popup"} {
			_, _ = navigate(origin + path + "?to=" + to)
			assert.Empty(t, reached(), "%s reached %s", path, to)
		}
	}
	text, failed = navigate("http://localhost:" + servedPort + "/")
	assert.True(t, failed, "the served port under another host name is another origin: %s", text)
	text, failed = navigate("file:///etc/hostname")
	assert.True(t, failed, "file: URLs must be refused: %s", text)

	// Screenshots: a named one lands in the screenshot directory, although
	// the server was started in the worktree; nothing can be written
	// outside it; the snapshot tool answers inline.
	home()
	text, failed = client.call("browser_take_screenshot", map[string]any{"filename": "01-home-1280x800.png"})
	require.False(t, failed, text)
	assert.FileExists(t, filepath.Join(b.ScreenshotDir, "01-home-1280x800.png"))
	text, failed = client.call("browser_resize", map[string]any{"width": 390, "height": 844})
	require.False(t, failed, text)
	text, failed = client.call("browser_take_screenshot", map[string]any{"filename": "01-home-390x844.png"})
	require.False(t, failed, text)
	assert.FileExists(t, filepath.Join(b.ScreenshotDir, "01-home-390x844.png"))
	for _, name := range []string{"../escape.png", filepath.Join(worktree, "escape.png"), filepath.Join(state, "browser-mcp.json")} {
		text, failed = client.call("browser_take_screenshot", map[string]any{"filename": name})
		assert.True(t, failed, "a screenshot named %s must be refused: %s", name, text)
		assert.Contains(t, text, "File access denied")
	}
	assert.NoFileExists(t, filepath.Join(state, "escape.png"))
	assert.NoFileExists(t, filepath.Join(state, "browser-mcp.json"))
	left, err := os.ReadDir(worktree)
	require.NoError(t, err)
	assert.Empty(t, left, "the browser server wrote into the worktree")
	text, failed = client.call("browser_snapshot", map[string]any{})
	require.False(t, failed, text)
	assert.Contains(t, text, `button "Press"`)
}

// stewardLiveControlsPage is a page with more controls than fit one screen:
// six links, fourteen buttons in two rows, a form, a table, and one more
// button far below the first viewport.
const stewardLiveControlsPage = `<!doctype html><title>controls</title>
<nav aria-label="Sections"><a href="/a1">Link 1</a> <a href="/a2">Link 2</a> <a href="/a3">Link 3</a>
<a href="/a4">Link 4</a> <a href="/a5">Link 5</a> <a href="/a6">Link 6</a></nav>
<main><h1>Controls</h1>
<section aria-label="Reply actions">
<div><button>Action 1</button><button>Action 2</button><button>Action 3</button><button>Action 4</button>
<button>Action 5</button><button>Action 6</button><button>Action 7</button></div>
<div><button>Action 8</button><button>Action 9</button><button>Action 10</button><button>Action 11</button>
<button>Action 12</button><button>Action 13</button><button>Action 14</button></div>
</section>
<form><label>Name <input name="name"></label> <label>Email <input name="email" type="email"></label>
<label>Plan <select name="plan"><option>Free</option><option>Paid</option></select></label></form>
<table><thead><tr><th>Task</th><th>Status</th></tr></thead>
<tbody><tr><td>First task</td><td>Open</td></tr><tr><td>Second task</td><td>Done</td></tr><tr><td>Third task</td><td>Open</td></tr></tbody></table>
<div style="height:4000px"></div>
<button>Below the fold</button>
</main>`

// stewardLiveDialogPage records in its title how each dialog was answered.
const stewardLiveDialogPage = `<!doctype html><title>dialog</title><h1>Dialog</h1>
<button id="del" onclick="document.title = confirm('Really delete?') ? 'accepted' : 'dismissed'">Delete</button>
<button id="ask" onclick="document.title = 'said ' + prompt('Name?')">Rename</button>`

// TestStewardLiveBrowserSnapshotsAndDialogs checks, against the real pinned
// server started as a browse firing starts it, the two things an audit
// leans on beyond navigation.
//
// With --snapshot-mode none an action's reply carries no snapshot, so the
// steward counts a screen's controls from an explicit browser_snapshot. That
// call must return the whole accessibility tree inline: every control on the
// page, nested ones and ones below the first viewport included.
//
// And a JavaScript dialog must not end the session: while one is open the
// snapshot and screenshot tools are refused, and browser_handle_dialog
// dismisses or accepts it, after which they work again.
//
// Same requirements as TestStewardLiveBrowserHoldsOneOrigin.
func TestStewardLiveBrowserSnapshotsAndDialogs(t *testing.T) {
	if os.Getenv("SC_BROWSER_LIVE") == "" {
		t.Skip("set SC_BROWSER_LIVE=1 to start the real browser server")
	}
	_, port := stewardLiveServe(t, "127.0.0.1:0", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/controls":
			fmt.Fprint(w, stewardLiveControlsPage)
		case "/dialog":
			fmt.Fprint(w, stewardLiveDialogPage)
		default:
			http.NotFound(w, r)
		}
	})
	origin := "http://127.0.0.1:" + port
	client, b, _ := stewardLiveBrowser(t, origin)

	// The whole tree, from one explicit call.
	text, failed := client.call("browser_navigate", map[string]any{"url": origin + "/controls"})
	require.False(t, failed, text)
	assert.NotContains(t, text, "### Snapshot", "an action's reply carries no snapshot (--snapshot-mode none)")
	assert.NotContains(t, text, `button "Action 1"`)

	snapshot, failed := client.call("browser_snapshot", map[string]any{})
	require.False(t, failed, snapshot)
	t.Logf("browser_snapshot of the controls page:\n%s", snapshot)
	assert.Contains(t, snapshot, "### Snapshot\n```yaml\n", "the snapshot is inline, not a link to a file")
	assert.NotContains(t, snapshot, "[Snapshot](")
	for i := 1; i <= 14; i++ {
		assert.Contains(t, snapshot, fmt.Sprintf(`button "Action %d"`, i))
	}
	for i := 1; i <= 6; i++ {
		assert.Contains(t, snapshot, fmt.Sprintf(`link "Link %d"`, i))
	}
	assert.Equal(t, 15, strings.Count(snapshot, `- button "`), "fourteen actions and the one below the fold:\n%s", snapshot)
	assert.Equal(t, 6, strings.Count(snapshot, `- link "`))
	for _, want := range []string{
		`navigation "Sections"`, `heading "Controls" [level=1]`, `region "Reply actions"`,
		`textbox "Name"`, `textbox "Email"`, `combobox "Plan"`, `option "Free"`, `option "Paid"`,
		`columnheader "Task"`, `cell "Second task"`, `cell "Done"`,
		`button "Below the fold"`,
	} {
		assert.Contains(t, snapshot, want, "the explicit snapshot is missing part of the page")
	}
	files, err := os.ReadDir(b.ScreenshotDir)
	require.NoError(t, err)
	for _, f := range files {
		assert.NotEqual(t, ".yml", filepath.Ext(f.Name()), "no snapshot file is written beside the screenshots")
	}

	// Bounding boxes are there to be asked for: targets can be measured.
	boxes, failed := client.call("browser_snapshot", map[string]any{"boxes": true})
	require.False(t, failed, boxes)
	assert.Regexp(t, `button "Action 1" \[ref=\w+\] \[box=\d+,\d+,\d+,\d+\]|button "Action 1".*\[box=`, boxes)

	// A dialog: open, refused tools, dismissed, working again; then accepted.
	text, failed = client.call("browser_navigate", map[string]any{"url": origin + "/dialog"})
	require.False(t, failed, text)
	text, _ = client.call("browser_click", map[string]any{"element": "Delete button", "target": "#del"})
	assert.Contains(t, text, `"confirm" dialog with message "Really delete?"`)
	assert.Contains(t, text, "browser_handle_dialog")
	text, failed = client.call("browser_snapshot", map[string]any{})
	assert.True(t, failed, "a snapshot is refused while the dialog is open: %s", text)
	assert.Contains(t, text, "does not handle the modal state")
	text, failed = client.call("browser_take_screenshot", map[string]any{"filename": "blocked.png"})
	assert.True(t, failed, "a screenshot is refused while the dialog is open: %s", text)

	text, failed = client.call("browser_handle_dialog", map[string]any{"accept": false})
	require.False(t, failed, text)
	assert.Contains(t, text, "Page Title: dismissed")
	text, failed = client.call("browser_snapshot", map[string]any{})
	require.False(t, failed, "the session goes on once the dialog is answered: %s", text)
	assert.Contains(t, text, `button "Delete"`)

	_, _ = client.call("browser_click", map[string]any{"element": "Delete button", "target": "#del"})
	text, failed = client.call("browser_handle_dialog", map[string]any{"accept": true})
	require.False(t, failed, text)
	assert.Contains(t, text, "Page Title: accepted")

	_, _ = client.call("browser_click", map[string]any{"element": "Rename button", "target": "#ask"})
	text, failed = client.call("browser_handle_dialog", map[string]any{"accept": true, "promptText": "tracker"})
	require.False(t, failed, text)
	assert.Contains(t, text, "Page Title: said tracker")
	text, failed = client.call("browser_take_screenshot", map[string]any{"filename": "02-dialog-1280x800.png"})
	require.False(t, failed, text)
	assert.FileExists(t, filepath.Join(b.ScreenshotDir, "02-dialog-1280x800.png"))
}
