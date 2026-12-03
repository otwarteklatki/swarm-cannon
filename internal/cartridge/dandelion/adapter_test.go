package dandelion

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/claude"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/testutil"
)

// routerShimScript is the fake "dandelion". "accounts --json" serves the
// configured account list (or error) from files in its directory; "route"
// records DANDELION_DISABLE and whether a Claude Code session marker reached
// it, then answers from files so a test can change the answer between calls.
const routerShimScript = `
d="$SC_FAKEBIN_DIR"
if [ "$1" = "accounts" ]; then
  printf '%s' "${CLAUDECODE-unset}" > "$d/accounts-marker.$SC_FAKEBIN_SEQ"
  printf '%s' "${SC_ROUTER_KNOB-unset}" > "$d/accounts-knob.$SC_FAKEBIN_SEQ"
  if [ -f "$d/accounts-stderr" ]; then cat "$d/accounts-stderr" >&2; fi
  if [ -f "$d/accounts" ]; then cat "$d/accounts"; fi
  if [ -f "$d/accounts-exit" ]; then exit "$(cat "$d/accounts-exit")"; fi
  exit 0
fi
printf '%s' "$DANDELION_DISABLE" > "$d/disable.$SC_FAKEBIN_SEQ"
printf '%s' "${CLAUDECODE-unset}" > "$d/marker.$SC_FAKEBIN_SEQ"
printf '%s' "${SC_ROUTER_KNOB-unset}" > "$d/knob.$SC_FAKEBIN_SEQ"
printf '%s' "$$" > "$d/pid.$SC_FAKEBIN_SEQ"
if [ -f "$d/sleep" ]; then sleep "$(cat "$d/sleep")"; fi
if [ -f "$d/stderr" ]; then cat "$d/stderr" >&2; fi
if [ -f "$d/line" ]; then cat "$d/line"; fi
if [ -f "$d/exit" ]; then exit "$(cat "$d/exit")"; fi
exit 0
`

// claudeShimScript is the fake "claude": probes answer at once, a firing
// records its CLAUDE_CONFIG_DIR and replays a fixture or fails with the
// stderr and exit status the spec's environment asks for.
const claudeShimScript = `
case "$1" in
  --version) echo "2.1.309 (Claude Code)"; exit 0;;
  auth) echo '{"loggedIn":true,"email":"user@example.com","subscriptionType":"max"}'; exit 0;;
esac
printf '%s' "${CLAUDE_CONFIG_DIR-unset}" > "$SC_FAKEBIN_DIR/config.$SC_FAKEBIN_SEQ"
if [ -n "$SC_CLAUDE_STDERR" ]; then echo "$SC_CLAUDE_STDERR" >&2; fi
if [ -n "$SC_CLAUDE_FIXTURE" ]; then cat "$SC_CLAUDE_FIXTURE"; fi
exit "${SC_CLAUDE_EXIT:-0}"
`

const codexShimScript = `
printf '%s' "${CODEX_HOME-unset}" > "$SC_FAKEBIN_DIR/home.$SC_FAKEBIN_SEQ"
if [ -n "$SC_CODEX_FIXTURE" ]; then cat "$SC_CODEX_FIXTURE"; fi
exit "${SC_CODEX_EXIT:-0}"
`

const cursorShimScript = `
if [ -n "$SC_CURSOR_FIXTURE" ]; then cat "$SC_CURSOR_FIXTURE"; fi
exit 0
`

const kiloShimScript = `
d="$SC_FAKEBIN_DIR"
if [ "$1" = "--version" ]; then echo "7.5.6"; exit 0; fi
if [ "$1" = "profile" ]; then
  printf '%s' "${SC_KILO_MIN_BALANCE_USD-unset}" > "$d/profile-floor.$SC_FAKEBIN_SEQ"
  if [ -n "$SC_KILO_NEXT_ROUTE" ]; then printf '%s\n' "$SC_KILO_NEXT_ROUTE_LINE" > "$SC_KILO_NEXT_ROUTE"; fi
  if [ -n "$SC_KILO_PROFILE_FIXTURE" ]; then cat "$SC_KILO_PROFILE_FIXTURE"; fi
  exit "${SC_KILO_PROFILE_EXIT:-0}"
fi
printf '%s' "${SC_KILO_MIN_BALANCE_USD-unset}" > "$d/run-floor.$SC_FAKEBIN_SEQ"
if [ -n "$SC_KILO_FIXTURE" ]; then cat "$SC_KILO_FIXTURE"; fi
exit "${SC_KILO_EXIT:-0}"
`

// fakes are the shims one test runs against.
type fakes struct {
	router, claude, codex, cursor, kilo *testutil.Shim
}

// defaultTestAccounts is a small synthetic account table with made-up ids for
// tests that do not need a custom table.
func defaultTestAccounts(t *testing.T) []Account {
	t.Helper()
	return []Account{
		{ID: "acct-a", Driver: DriverClaude, Vision: true},
		{ID: "acct-alt", Driver: DriverClaude, Home: filepath.Join(t.TempDir(), "claude-alt")},
		{ID: "acct-cur", Driver: DriverCursor},
		{ID: "acct-kilo", Driver: DriverKilo},
	}
}

// isolate gives the test a PATH with only the system tools the shims need,
// so a real dandelion, claude or cursor-agent on the machine is never found.
// It uses t.Setenv, so callers must not be parallel.
func isolate(t *testing.T, withCursor bool) fakes {
	t.Helper()
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv(disableEnv, "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	require.NoError(t, os.Unsetenv("CLAUDE_CONFIG_DIR"))
	f := fakes{
		router: testutil.FakeBin(t, DefaultBinary, routerShimScript),
		claude: testutil.FakeBin(t, "claude", claudeShimScript, testutil.WithStdinCapture()),
	}
	setAccounts(t, f.router, defaultTestAccounts(t))
	if withCursor {
		f.cursor = testutil.FakeBin(t, "cursor-agent", cursorShimScript, testutil.WithStdinCapture())
	}
	return f
}

func isolateKilo(t *testing.T) fakes {
	t.Helper()
	f := isolate(t, false)
	f.kilo = testutil.FakeBin(t, "kilo", kiloShimScript, testutil.WithStdinCapture())
	return f
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func setAccounts(t *testing.T, router *testutil.Shim, accounts []Account) {
	t.Helper()
	data, err := json.Marshal(accounts)
	require.NoError(t, err)
	setAccountsJSON(t, router, string(data)+"\n")
}

func setAccountsJSON(t *testing.T, router *testutil.Shim, raw string) {
	t.Helper()
	writeFile(t, filepath.Join(router.Dir, "accounts"), raw)
	_ = os.Remove(filepath.Join(router.Dir, "accounts-exit"))
	_ = os.Remove(filepath.Join(router.Dir, "accounts-stderr"))
}

func failAccounts(t *testing.T, router *testutil.Shim, code int, stderr string) {
	t.Helper()
	writeFile(t, filepath.Join(router.Dir, "accounts-exit"), strconv.Itoa(code))
	writeFile(t, filepath.Join(router.Dir, "accounts-stderr"), stderr)
	_ = os.Remove(filepath.Join(router.Dir, "accounts"))
}

// say makes the fake router print line and exit 0 for "route".
func say(t *testing.T, router *testutil.Shim, line string) {
	t.Helper()
	writeFile(t, filepath.Join(router.Dir, "line"), line+"\n")
	_ = os.Remove(filepath.Join(router.Dir, "exit"))
}

// fail makes the fake router exit code with stderr for "route".
func fail(t *testing.T, router *testutil.Shim, code int, stderr string) {
	t.Helper()
	writeFile(t, filepath.Join(router.Dir, "exit"), strconv.Itoa(code))
	writeFile(t, filepath.Join(router.Dir, "stderr"), stderr)
	_ = os.Remove(filepath.Join(router.Dir, "line"))
}

// recorded reads what call seq of a shim wrote to name.
func recorded(t *testing.T, s *testutil.Shim, name string, seq int) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.Dir, name+"."+strconv.Itoa(seq)))
	require.NoError(t, err)
	return string(data)
}

func accountCalls(t *testing.T, router *testutil.Shim) [][]string {
	t.Helper()
	var out [][]string
	for _, args := range router.ArgLists(t) {
		if len(args) > 0 && args[0] == accountsSubcommand {
			out = append(out, args)
		}
	}
	return out
}

func routeCalls(t *testing.T, router *testutil.Shim) [][]string {
	t.Helper()
	var out [][]string
	for _, args := range router.ArgLists(t) {
		if len(args) > 0 && args[0] == routeSubcommand {
			out = append(out, args)
		}
	}
	return out
}

// routeCallSeq returns the 1-based SC_FAKEBIN_SEQ of the nth (1-based) route call.
func routeCallSeq(t *testing.T, router *testutil.Shim, n int) int {
	t.Helper()
	seen := 0
	for i, args := range router.ArgLists(t) {
		if len(args) > 0 && args[0] == routeSubcommand {
			seen++
			if seen == n {
				return i + 1
			}
		}
	}
	t.Fatalf("router had only %d route call(s), want #%d", seen, n)
	return 0
}

func routeRecorded(t *testing.T, router *testutil.Shim, name string, n int) string {
	t.Helper()
	return recorded(t, router, name, routeCallSeq(t, router, n))
}

// firings returns the argument lists of a shim's session calls (probes
// excluded).
func firings(t *testing.T, s *testutil.Shim) [][]string {
	t.Helper()
	var out [][]string
	for _, args := range s.ArgLists(t) {
		if len(args) > 0 && (args[0] == "--version" || args[0] == "auth") {
			continue
		}
		out = append(out, args)
	}
	return out
}

func fixture(t *testing.T, dir, name string) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "..", "..", "testdata", dir, name))
	require.NoError(t, err)
	_, err = os.Stat(p)
	require.NoError(t, err)
	return p
}

// newAdapter builds the adapter with a log buffer and a controllable clock.
func newAdapter(t *testing.T, cfg config.Cartridge) (*Adapter, *bytes.Buffer, *fakeClock) {
	t.Helper()
	c, err := New(Name, cfg)
	require.NoError(t, err)
	a, ok := c.(*Adapter)
	require.True(t, ok)
	var logs bytes.Buffer
	a.logger = slog.New(slog.NewTextHandler(&logs, nil))
	clock := &fakeClock{t: time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)}
	a.now = clock.Now
	return a, &logs, clock
}

// seedAccounts populates a's cached account list directly for unit tests that
// exercise policy or delegation without spawning a fake dandelion binary.
func seedAccounts(a *Adapter, accounts ...Account) {
	a.accountsOnce.Do(func() {
		a.accounts = append([]Account(nil), accounts...)
	})
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func spec(t *testing.T, policy cartridge.ToolPolicy, env map[string]string) cartridge.RunSpec {
	t.Helper()
	return cartridge.RunSpec{
		Prompt:     "Reply with exactly the word PONG",
		Workdir:    t.TempDir(),
		Model:      "sonnet",
		ToolPolicy: policy,
		Timeout:    20 * time.Second,
		Env:        env,
		Labels:     cartridge.Labels{cartridge.LabelAgent: "eng-1"},
	}
}

// okEnv makes the fake claude replay a successful session.
func okEnv(t *testing.T) map[string]string {
	return map[string]string{"SC_CLAUDE_FIXTURE": fixture(t, "claude", "text-reply.jsonl")}
}

func okCodexEnv(t *testing.T) map[string]string {
	return map[string]string{"SC_CODEX_FIXTURE": fixture(t, "codex", "success.jsonl")}
}

func okKiloEnv(t *testing.T) map[string]string {
	return map[string]string{
		"SC_KILO_PROFILE_FIXTURE": fixture(t, "kilo", "profile.json"),
		"SC_KILO_FIXTURE":         fixture(t, "kilo", "success.jsonl"),
	}
}

func collect(t *testing.T, s cartridge.Session) ([]cartridge.SessionEvent, cartridge.Result, error) {
	t.Helper()
	var evs []cartridge.SessionEvent
	res, err := cartridge.Collect(s, func(ev cartridge.SessionEvent) { evs = append(evs, ev) })
	return evs, res, err
}

func fire(t *testing.T, a *Adapter, sp cartridge.RunSpec) error {
	t.Helper()
	s, err := a.Run(context.Background(), sp)
	if err != nil {
		return err
	}
	_, _, err = collect(t, s)
	return err
}

func cerr(t *testing.T, err error) *cartridge.Error {
	t.Helper()
	require.Error(t, err)
	var ce *cartridge.Error
	require.ErrorAs(t, err, &ce)
	return ce
}

func TestRegistered(t *testing.T) {
	c, err := cartridge.New(Name, config.Cartridge{Model: "high"})
	require.NoError(t, err)
	assert.Equal(t, Name, c.Name())
	a, ok := c.(*Adapter)
	require.True(t, ok)
	assert.Equal(t, ModeHigh, a.Mode())
}

func TestNew_Modes(t *testing.T) {
	for model, want := range map[string]Mode{"high": ModeHigh, " HIGH ": ModeHigh, "standard": ModeStandard, "": ModeStandard} {
		c, err := New(Name, config.Cartridge{Model: model})
		require.NoError(t, err, model)
		a, ok := c.(*Adapter)
		require.True(t, ok)
		assert.Equal(t, want, a.Mode(), model)
	}
	_, err := New(Name, config.Cartridge{Model: "claude-opus-5-5"})
	require.EqualError(t, err, `cartridge "dandelion" takes model "high" or "standard", not "claude-opus-5-5": the router picks the real model`)
}

func TestParseRoute(t *testing.T) {
	r, err := ParseRoute("claude-fable-5-1 max acct-a")
	require.NoError(t, err)
	assert.Equal(t, Route{Model: "claude-fable-5-1", Effort: "max", Account: "acct-a"}, r)
	assert.Equal(t, "claude-fable-5-1 max acct-a", r.String())
	r, err = ParseRoute("auto acct-cur")
	require.NoError(t, err)
	assert.Equal(t, Route{Model: "auto", Account: "acct-cur"}, r)
	assert.Equal(t, "auto acct-cur", r.String())
	for _, bad := range []string{"", "acct-a", "a b c d"} {
		_, err := ParseRoute(bad)
		assert.Error(t, err, bad)
	}
}

// TestRun_DynamicAccountsContract exercises the exact accounts contract:
// acct-a (claude, vision:true, no home), acct-b (codex, explicit home), and
// acct-c (unsupported driver).
func TestRun_DynamicAccountsContract(t *testing.T) {
	f := isolate(t, false)
	f.codex = testutil.FakeBin(t, "codex", codexShimScript, testutil.WithStdinCapture())
	codexHome := filepath.Join(t.TempDir(), "codex-b")
	raw := `[{"id":"acct-a","driver":"claude","vision":true},{"id":"acct-b","driver":"codex","home":` + strconv.Quote(codexHome) + `},{"id":"acct-c","driver":"nosuchcli"}]`
	setAccountsJSON(t, f.router, raw+"\n")

	a, logs, clock := newAdapter(t, config.Cartridge{})

	// read_exec routed to acct-b launches codex with CODEX_HOME=<tmp>/codex-b.
	say(t, f.router, "gpt-5.1 high acct-b")
	require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadExec, okCodexEnv(t))))
	assert.Equal(t, codexHome, recorded(t, f.codex, "home", 1))
	assert.Equal(t, "acct-c", routeRecorded(t, f.router, "disable", 1))

	// read_exec routed to acct-a launches Claude Code with no CLAUDE_CONFIG_DIR set by sc.
	clock.Advance(CacheTTL)
	say(t, f.router, "claude-fable-5-1 max acct-a")
	require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadExec, okEnv(t))))
	assert.Equal(t, "unset", recorded(t, f.claude, "config", 1))

	// read_only DANDELION_DISABLE contains acct-b and acct-c and no id the fake did not list.
	say(t, f.router, "claude-fable-5-1 max acct-a")
	require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadOnly, okEnv(t))))
	assert.Equal(t, "acct-b,acct-c", routeRecorded(t, f.router, "disable", 3))

	// Only acct-a may serve browse (both EnforcementFor and an actual firing).
	en, err := agents.EnforcementFor(a, cartridge.ToolBrowse)
	require.NoError(t, err)
	assert.True(t, en.Native())
	assert.Contains(t, en.Detail, "(acct-a)")
	assert.NotContains(t, en.Detail, "acct-b")
	assert.NotContains(t, en.Detail, "acct-c")

	clock.Advance(CacheTTL)
	say(t, f.router, "claude-fable-5-1 max acct-a")
	require.NoError(t, fire(t, a, stewardBrowseSpec(t, okEnv(t))))
	assert.Equal(t, "acct-b,acct-c", routeRecorded(t, f.router, "disable", 4))

	clock.Advance(CacheTTL)
	say(t, f.router, "gpt-5.1 high acct-b")
	eb := cerr(t, fire(t, a, stewardBrowseSpec(t, okCodexEnv(t))))
	assert.Equal(t, cartridge.KindRateLimited, eb.Kind)
	assert.Contains(t, eb.Msg, "which cannot hold browse")

	// Even if the router ignores DANDELION_DISABLE and returns acct-c, sc refuses it.
	clock.Advance(CacheTTL)
	say(t, f.router, "some-model acct-c")
	e := cerr(t, fire(t, a, spec(t, cartridge.ToolReadWrite, okEnv(t))))
	assert.Equal(t, cartridge.KindRateLimited, e.Kind)
	assert.Contains(t, e.Msg, `dandelion routed to "acct-c" (some-model acct-c), which is not one sc can drive`)

	// Accounts were loaded once across all firings and ToolPolicyEnforcement,
	// and acct-c was named in exactly one warning.
	assert.Equal(t, [][]string{{"accounts", "--json"}}, accountCalls(t, f.router))
	assert.Equal(t, 1, strings.Count(logs.String(), "dandelion account is never routed; disabled in DANDELION_DISABLE"))
	assert.Equal(t, 1, strings.Count(logs.String(), "account=acct-c"))
}

func TestRun_ClaudeHomeAndTildeExpansion(t *testing.T) {
	f := isolate(t, false)
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	t.Setenv("CLAUDE_CONFIG_DIR", "/ambient/claude-home")
	claudeHome := filepath.Join(t.TempDir(), "claude-x")
	setAccounts(t, f.router, []Account{
		{ID: "acct-default", Driver: DriverClaude},
		{ID: "acct-abs", Driver: DriverClaude, Home: claudeHome},
		{ID: "acct-tilde", Driver: DriverClaude, Home: "~/.claude-tilde"},
	})

	a, _, clock := newAdapter(t, config.Cartridge{})

	// Absolute home overrides ambient CLAUDE_CONFIG_DIR.
	say(t, f.router, "claude-opus-5-5 acct-abs")
	require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadExec, okEnv(t))))
	assert.Equal(t, claudeHome, recorded(t, f.claude, "config", len(f.claude.ArgLists(t))))

	// ~/ home is expanded against the user's home directory.
	clock.Advance(CacheTTL)
	say(t, f.router, "claude-opus-5-5 acct-tilde")
	require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadExec, okEnv(t))))
	assert.Equal(t, filepath.Join(userHome, ".claude-tilde"), recorded(t, f.claude, "config", len(f.claude.ArgLists(t))))

	// An account without home does not have CLAUDE_CONFIG_DIR set by sc (so it
	// inherits whatever ambient CLAUDE_CONFIG_DIR is present).
	clock.Advance(CacheTTL)
	say(t, f.router, "claude-opus-5-5 acct-default")
	require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadExec, okEnv(t))))
	assert.Equal(t, "/ambient/claude-home", recorded(t, f.claude, "config", len(f.claude.ArgLists(t))))

	// One accounts call across all three firings.
	assert.Len(t, accountCalls(t, f.router), 1)
}

func TestRun_UnroutableHomeAccountsAreDisabledAndWarnedOnce(t *testing.T) {
	f := isolate(t, true)
	setAccounts(t, f.router, []Account{
		{ID: "acct-ok", Driver: DriverClaude},
		{ID: "acct-cursor-home", Driver: DriverCursor, Home: filepath.Join(t.TempDir(), "cur")},
		{ID: "acct-rel-home", Driver: DriverClaude, Home: "relative/dir"},
		{ID: "acct-other-tilde", Driver: DriverClaude, Home: "~other/dir"},
		{ID: "acct-bad-driver", Driver: "nosuchcli"},
	})
	a, logs, _ := newAdapter(t, config.Cartridge{})
	say(t, f.router, "claude-opus-5-5 acct-ok")
	require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadWrite, okEnv(t))))
	require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadOnly, okEnv(t))))

	wantDisabled := "acct-cursor-home,acct-rel-home,acct-other-tilde,acct-bad-driver"
	assert.Equal(t, wantDisabled, routeRecorded(t, f.router, "disable", 1))
	for _, id := range []string{"acct-cursor-home", "acct-rel-home", "acct-other-tilde", "acct-bad-driver"} {
		assert.Equal(t, 1, strings.Count(logs.String(), "account="+id), id)
	}
	assert.Equal(t, 4, strings.Count(logs.String(), "dandelion account is never routed; disabled in DANDELION_DISABLE"))
	assert.Len(t, accountCalls(t, f.router), 1)

	// Defence in depth: even if the router returns an unroutable account, nothing starts.
	for _, badID := range []string{"acct-cursor-home", "acct-rel-home", "acct-other-tilde", "acct-bad-driver"} {
		b, _, _ := newAdapter(t, config.Cartridge{})
		say(t, f.router, "some-model "+badID)
		e := cerr(t, fire(t, b, spec(t, cartridge.ToolReadWrite, okEnv(t))))
		assert.Equal(t, cartridge.KindRateLimited, e.Kind, badID)
		assert.Contains(t, e.Msg, "which is not one sc can drive", badID)
	}
	assert.Empty(t, f.cursor.ArgLists(t))
}

func TestRun_AccountsLoadedOncePerAdapter(t *testing.T) {
	f := isolate(t, true)
	say(t, f.router, "claude-opus-5-5 high acct-a")
	a, _, clock := newAdapter(t, config.Cartridge{Model: "high"})

	_, err := a.Detect(context.Background())
	require.NoError(t, err)
	_, err = a.ToolPolicyEnforcement(cartridge.ToolReadOnly)
	require.NoError(t, err)
	for range 3 {
		require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadOnly, okEnv(t))))
		clock.Advance(CacheTTL)
	}
	require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadWrite, okEnv(t))))

	assert.Equal(t, [][]string{{"accounts", "--json"}}, accountCalls(t, f.router),
		"accounts --json must run once per adapter across Detect, ToolPolicyEnforcement and several firings")
	assert.Len(t, routeCalls(t, f.router), 4)
}

func TestRun_RouterArgsPerMode(t *testing.T) {
	f := isolate(t, false)
	say(t, f.router, "claude-opus-5-5 high acct-a")

	high, _, _ := newAdapter(t, config.Cartridge{Model: "high", Args: []string{"--why-not"}})
	require.NoError(t, fire(t, high, spec(t, cartridge.ToolReadOnly, okEnv(t))))
	std, _, _ := newAdapter(t, config.Cartridge{})
	require.NoError(t, fire(t, std, spec(t, cartridge.ToolReadOnly, okEnv(t))))

	// Configured args are route arguments only and must not be passed to accounts --json.
	assert.Equal(t, [][]string{
		{"accounts", "--json"},
		{"accounts", "--json"},
	}, accountCalls(t, f.router))
	assert.Equal(t, [][]string{
		{"route", "--high", "--max-age", "120", "--why-not"},
		{"route", "--max-age", "120"},
	}, routeCalls(t, f.router))
}

func TestRun_PerFiringModeOverrides(t *testing.T) {
	cases := []struct {
		name       string
		configured Mode
		override   string
		want       Mode
		wantArgs   []string
	}{
		{"high default to standard", ModeHigh, "standard", ModeStandard, []string{"route", "--max-age", "120"}},
		{"standard default to high", ModeStandard, "high", ModeHigh, []string{"route", "--high", "--max-age", "120"}},
		{"standard case and whitespace", ModeHigh, " \tStAnDaRd\n", ModeStandard, []string{"route", "--max-age", "120"}},
		{"high case and whitespace", ModeStandard, "\t hIgH \n", ModeHigh, []string{"route", "--high", "--max-age", "120"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := isolate(t, false)
			say(t, f.router, "routed-model acct-a")
			a, logs, _ := newAdapter(t, config.Cartridge{Model: string(tc.configured)})
			run := spec(t, cartridge.ToolReadOnly, okEnv(t))
			run.Model = tc.override
			require.NoError(t, fire(t, a, run))
			assert.Equal(t, tc.configured, a.Mode(), "the configured default is unchanged")
			assert.Equal(t, tc.wantArgs, routeCalls(t, f.router)[0])
			assert.Contains(t, logs.String(), "mode="+string(tc.want))
			calls := firings(t, f.claude)
			require.Len(t, calls, 1)
			i := slices.Index(calls[0], "--model")
			require.GreaterOrEqual(t, i, 0)
			assert.Equal(t, "routed-model", calls[0][i+1])
			assert.NotContains(t, calls[0], string(ModeStandard))
			assert.NotContains(t, calls[0], string(ModeHigh))
		})
	}
}

func TestRun_PerFiringModeLegacyFallback(t *testing.T) {
	cases := []struct {
		name       string
		configured Mode
		model      string
		wantArgs   []string
	}{
		{"empty keeps high", ModeHigh, "", []string{"route", "--high", "--max-age", "120"}},
		{"empty keeps standard", ModeStandard, "", []string{"route", "--max-age", "120"}},
		{"legacy model keeps high", ModeHigh, "sonnet", []string{"route", "--high", "--max-age", "120"}},
		{"provider model keeps standard", ModeStandard, "claude-opus-5-5", []string{"route", "--max-age", "120"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := isolate(t, false)
			say(t, f.router, "routed-model acct-a")
			a, _, _ := newAdapter(t, config.Cartridge{Model: string(tc.configured)})
			run := spec(t, cartridge.ToolReadOnly, okEnv(t))
			run.Model = tc.model
			require.NoError(t, fire(t, a, run))
			assert.Equal(t, tc.configured, a.Mode())
			assert.Equal(t, tc.wantArgs, routeCalls(t, f.router)[0])
			calls := firings(t, f.claude)
			require.Len(t, calls, 1)
			i := slices.Index(calls[0], "--model")
			require.GreaterOrEqual(t, i, 0)
			assert.Equal(t, "routed-model", calls[0][i+1], "the routed model wins over every legacy value")
		})
	}
}

func TestRun_PerFiringModesHaveSeparateCacheEntries(t *testing.T) {
	f := isolate(t, false)
	say(t, f.router, "routed-model acct-a")
	a, logs, _ := newAdapter(t, config.Cartridge{Model: "high"})
	for _, model := range []string{"standard", "standard", "high", "high"} {
		run := spec(t, cartridge.ToolReadOnly, okEnv(t))
		run.Model = model
		require.NoError(t, fire(t, a, run))
	}
	assert.Equal(t, ModeHigh, a.Mode())
	assert.Equal(t, [][]string{
		{"route", "--max-age", "120"},
		{"route", "--high", "--max-age", "120"},
	}, routeCalls(t, f.router), "only the first firing of each mode calls the router")
	assert.Len(t, accountCalls(t, f.router), 1)

	logLines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	require.Len(t, logLines, 4)
	for i, want := range []struct {
		mode   Mode
		cached bool
	}{{ModeStandard, false}, {ModeStandard, true}, {ModeHigh, false}, {ModeHigh, true}} {
		assert.Contains(t, logLines[i], "mode="+string(want.mode))
		assert.Contains(t, logLines[i], "cached="+strconv.FormatBool(want.cached))
		assert.Contains(t, logLines[i], "model=routed-model")
	}
	calls := firings(t, f.claude)
	require.Len(t, calls, 4)
	for _, args := range calls {
		i := slices.Index(args, "--model")
		require.GreaterOrEqual(t, i, 0)
		assert.Equal(t, "routed-model", args[i+1])
		assert.NotContains(t, args, string(ModeStandard))
		assert.NotContains(t, args, string(ModeHigh))
	}
}

func TestRun_DelegatesToClaudeWithRoutedModelAndEffort(t *testing.T) {
	f := isolate(t, false)
	t.Setenv("CLAUDE_CONFIG_DIR", "/sc-env/claude-home")
	say(t, f.router, "claude-fable-5-1 max acct-a")
	a, logs, _ := newAdapter(t, config.Cartridge{Model: "high"})

	s, err := a.Run(context.Background(), spec(t, cartridge.ToolReadOnly, okEnv(t)))
	require.NoError(t, err)
	evs, res, err := collect(t, s)
	require.NoError(t, err)
	assert.NotEmpty(t, res.Output)
	require.NotEmpty(t, evs)
	assert.Equal(t, cartridge.EventDone, evs[len(evs)-1].Kind)

	calls := firings(t, f.claude)
	require.Len(t, calls, 1)
	args := calls[0]
	i := slices.Index(args, "--model")
	require.GreaterOrEqual(t, i, 0)
	assert.Equal(t, "claude-fable-5-1", args[i+1], "the routed model wins over spec.Model")
	assert.NotContains(t, args, "sonnet")
	assert.Equal(t, []string{"--effort", "max"}, args[len(args)-2:])
	assert.Equal(t, claude.ToolFlags(cartridge.ToolReadOnly), args[slices.Index(args, "--permission-mode"):len(args)-2],
		"the read_only firing carries Claude Code's own tool controls")
	// An account without home inherits sc's CLAUDE_CONFIG_DIR untouched.
	assert.Equal(t, "/sc-env/claude-home", recorded(t, f.claude, "config", 1))

	log := logs.String()
	for _, want := range []string{"dandelion routed a firing", "agent=eng-1", "account=acct-a", "model=claude-fable-5-1", "effort=max", "mode=high", "policy=read_only", "cached=false"} {
		assert.Contains(t, log, want)
	}
}

func TestRun_KiloDelegationRefreshesCachedAuthorization(t *testing.T) {
	f := isolateKilo(t)
	say(t, f.router, "deepseek/deepseek-v4.1-flash-1017 max acct-kilo")
	a, logs, _ := newAdapter(t, config.Cartridge{})
	for range 2 {
		require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadWrite, okKiloEnv(t))))
	}
	calls := f.kilo.ArgLists(t)
	require.Len(t, calls, 4)
	for i, want := range []string{"profile", "run", "profile", "run"} {
		assert.Equal(t, want, calls[i][0], "every launch checks a fresh profile before the provider process")
	}
	assert.Equal(t, []string{"profile", "--json"}, calls[0])
	assert.Equal(t, "unset", recorded(t, f.kilo, "profile-floor", 1), "the floor is read in Go, not exposed to the profile process")
	assert.Equal(t, "unset", recorded(t, f.kilo, "run-floor", 2), "the launch guard is not exposed to the provider")
	runArgs := calls[1]
	modelIndex := slices.Index(runArgs, "--model")
	require.GreaterOrEqual(t, modelIndex, 0)
	assert.Equal(t, "kilo/deepseek/deepseek-v4.1-flash-1017", runArgs[modelIndex+1], "the routed model is CLI-qualified for Kilo without changing the Dandelion route")
	variantIndex := slices.Index(runArgs, "--variant")
	require.GreaterOrEqual(t, variantIndex, 0)
	assert.Equal(t, "max", runArgs[variantIndex+1])
	assert.Contains(t, logs.String(), "model=deepseek/deepseek-v4.1-flash-1017")
	assert.NotContains(t, logs.String(), "model=kilo/deepseek/deepseek-v4.1-flash-1017")

	rCalls := routeCalls(t, f.router)
	require.Len(t, rCalls, 2, "a cached Kilo route is refreshed before the second launch")
	assert.Equal(t, []string{"route"}, rCalls[1], "the cached Kilo route triggers a fresh probe")
	assert.NotContains(t, logs.String(), "cached=true", "no launch is authorized by a cached Kilo route")
}

// TestRun_KiloBudgetExcludesEveryKiloDriverAccount verifies that a Kilo
// balance failure drops every kilo-driver account (not just an id named
// "kilo") and reroutes afresh.
func TestRun_KiloBudgetExcludesEveryKiloDriverAccount(t *testing.T) {
	f := isolateKilo(t)
	setAccounts(t, f.router, []Account{
		{ID: "kilo-primary", Driver: DriverKilo},
		{ID: "kilo-backup", Driver: DriverKilo},
		{ID: "acct-a", Driver: DriverClaude},
	})
	say(t, f.router, "kilo-model max kilo-primary")
	env := okEnv(t)
	env["SC_KILO_PROFILE_EXIT"] = "1"
	env["SC_KILO_NEXT_ROUTE"] = filepath.Join(f.router.Dir, "line")
	env["SC_KILO_NEXT_ROUTE_LINE"] = "rerouted-model acct-a"
	a, _, _ := newAdapter(t, config.Cartridge{})
	require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadWrite, env)))

	calls := f.kilo.ArgLists(t)
	require.Len(t, calls, 1, "the failed profile must be the only Kilo invocation")
	assert.Equal(t, []string{"profile", "--json"}, calls[0], "no provider process starts after ErrBudget")
	rCalls := routeCalls(t, f.router)
	require.Len(t, rCalls, 2)
	assert.Equal(t, []string{"route"}, rCalls[1], "the budget retry probes afresh")
	disabled := strings.Split(routeRecorded(t, f.router, "disable", 2), ",")
	assert.Contains(t, disabled, "kilo-primary")
	assert.Contains(t, disabled, "kilo-backup")
	assert.NotContains(t, disabled, "acct-a")

	claudeCalls := firings(t, f.claude)
	require.Len(t, claudeCalls, 1)
	modelIndex := slices.Index(claudeCalls[0], "--model")
	require.GreaterOrEqual(t, modelIndex, 0)
	assert.Equal(t, "rerouted-model", claudeCalls[0][modelIndex+1])
}

func TestRun_KiloBudgetWithoutAlternativeIsNoRoute(t *testing.T) {
	f := isolateKilo(t)
	setAccounts(t, f.router, []Account{
		{ID: "kilo-one", Driver: DriverKilo},
		{ID: "kilo-two", Driver: DriverKilo},
	})
	say(t, f.router, "kilo-model max kilo-one")
	env := okKiloEnv(t)
	env["SC_KILO_PROFILE_EXIT"] = "1"
	a, _, _ := newAdapter(t, config.Cartridge{})
	err := fire(t, a, spec(t, cartridge.ToolReadWrite, env))
	e := cerr(t, err)
	assert.Equal(t, cartridge.KindRateLimited, e.Kind)
	assert.Equal(t, NoRouteRetryAfter, e.RetryAfter)
	assert.Contains(t, e.Msg, "Kilo's balance check failed and no other account is routable")
	require.Len(t, f.kilo.ArgLists(t), 1, "only the profile ran")
	assert.Empty(t, firings(t, f.claude))
	assert.Len(t, routeCalls(t, f.router), 1, "no second route call when no non-kilo account exists")
}

func TestRun_KiloMissingBinaryRejectsRoute(t *testing.T) {
	f := isolate(t, false)
	say(t, f.router, "kilo-model acct-kilo")
	a, _, _ := newAdapter(t, config.Cartridge{})
	e := cerr(t, fire(t, a, spec(t, cartridge.ToolReadWrite, nil)))
	assert.Equal(t, cartridge.KindRateLimited, e.Kind)
	assert.Contains(t, e.Msg, "which needs kilo on PATH")
	assert.Empty(t, firings(t, f.claude))
}

func TestRun_EffortOnlyWhenValid(t *testing.T) {
	f := isolate(t, false)
	for _, line := range []string{"glm-5.3-flash acct-alt", "claude-opus-5-5 turbo acct-a"} {
		say(t, f.router, line)
		a, logs, _ := newAdapter(t, config.Cartridge{})
		require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadWrite, okEnv(t))), line)
		calls := firings(t, f.claude)
		assert.NotContains(t, calls[len(calls)-1], "--effort", line)
		if strings.Contains(line, "turbo") {
			assert.Contains(t, logs.String(), "does not accept")
		}
	}
}

func TestRun_DisabledProvidersPerPolicy(t *testing.T) {
	cases := []struct {
		name       string
		withCursor bool
		policy     cartridge.ToolPolicy
		want       string
	}{
		{"read_only", true, cartridge.ToolReadOnly, "acct-cur,acct-kilo"},
		{"read_exec", true, cartridge.ToolReadExec, "acct-cur,acct-kilo"},
		{"read_write", true, cartridge.ToolReadWrite, "acct-kilo"},
		{"read_write without cursor-agent", false, cartridge.ToolReadWrite, "acct-cur,acct-kilo"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := isolate(t, tc.withCursor)
			say(t, f.router, "claude-opus-5-5 high acct-a")
			a, _, _ := newAdapter(t, config.Cartridge{})
			require.NoError(t, fire(t, a, spec(t, tc.policy, okEnv(t))))
			assert.Equal(t, tc.want, routeRecorded(t, f.router, "disable", 1))
		})
	}
}

func TestRun_UserDisabledProvidersAreKept(t *testing.T) {
	f := isolate(t, true)
	t.Setenv(disableEnv, "acct-alt, acct-kilo,someday")
	say(t, f.router, "claude-opus-5-5 high acct-a")
	a, _, _ := newAdapter(t, config.Cartridge{})
	require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadWrite, okEnv(t))))
	assert.Equal(t, "acct-alt,acct-kilo,someday", routeRecorded(t, f.router, "disable", 1))
}

func TestRun_RouterEnvironment(t *testing.T) {
	f := isolate(t, false)
	t.Setenv("CLAUDECODE", "1")
	say(t, f.router, "claude-opus-5-5 high acct-a")
	a, _, _ := newAdapter(t, config.Cartridge{Env: map[string]string{"SC_ROUTER_KNOB": "on"}})
	require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadOnly, okEnv(t))))
	assert.Equal(t, "unset", recorded(t, f.router, "accounts-marker", 1), "a parent Claude Code session's marker must not reach accounts --json")
	assert.Equal(t, "on", recorded(t, f.router, "accounts-knob", 1), "the configured env reaches accounts --json")
	assert.Equal(t, "unset", routeRecorded(t, f.router, "marker", 1), "a parent Claude Code session's marker must not reach the router")
	assert.Equal(t, "on", routeRecorded(t, f.router, "knob", 1), "the configured env reaches the router")
}

// TestRun_ReadOnlyNeverReachesCursor is the defence in depth behind the
// native enforcement this adapter reports: even when the router ignores
// DANDELION_DISABLE and names a cursor account, a read_only or read_exec
// firing is refused as "no route" and cursor-agent is never started.
func TestRun_ReadOnlyNeverReachesCursor(t *testing.T) {
	f := isolate(t, true)
	say(t, f.router, "auto acct-cur")
	for _, policy := range []cartridge.ToolPolicy{cartridge.ToolReadOnly, cartridge.ToolReadExec} {
		a, _, _ := newAdapter(t, config.Cartridge{})
		err := fire(t, a, spec(t, policy, nil))
		e := cerr(t, err)
		assert.Equal(t, cartridge.KindRateLimited, e.Kind, policy)
		assert.Equal(t, NoRouteRetryAfter, e.RetryAfter)
		assert.Contains(t, e.Error(), `dandelion routed to "acct-cur" (auto acct-cur), which cannot hold `+string(policy))
	}
	assert.Empty(t, f.cursor.ArgLists(t), "cursor-agent was started for a read-only firing")
	// The refused route is not cached: the next firing asks again, afresh.
	a, _, _ := newAdapter(t, config.Cartridge{})
	_ = fire(t, a, spec(t, cartridge.ToolReadOnly, nil))
	_ = fire(t, a, spec(t, cartridge.ToolReadOnly, nil))
	calls := routeCalls(t, f.router)
	require.Len(t, calls, 4)
	assert.Equal(t, []string{"route"}, calls[3])
	assert.Empty(t, firings(t, f.claude))
}

func TestRun_CursorNeedsCursorAgent(t *testing.T) {
	f := isolate(t, false)
	say(t, f.router, "auto acct-cur")
	a, _, _ := newAdapter(t, config.Cartridge{})
	e := cerr(t, fire(t, a, spec(t, cartridge.ToolReadWrite, nil)))
	assert.Equal(t, cartridge.KindRateLimited, e.Kind)
	assert.Contains(t, e.Msg, "which needs cursor-agent on PATH")
}

func TestRun_CursorForWriteFirings(t *testing.T) {
	f := isolate(t, true)
	say(t, f.router, "auto acct-cur")
	a, logs, _ := newAdapter(t, config.Cartridge{})
	sp := spec(t, cartridge.ToolReadWrite, map[string]string{"SC_CURSOR_FIXTURE": fixture(t, "cursor", "tools-reply.jsonl")})
	require.NoError(t, fire(t, a, sp))
	calls := f.cursor.ArgLists(t)
	require.Len(t, calls, 1)
	i := slices.Index(calls[0], "--model")
	require.GreaterOrEqual(t, i, 0)
	assert.Equal(t, "auto", calls[0][i+1])
	assert.Contains(t, logs.String(), "account=acct-cur")
}

func TestRun_UnsupportedAccountsAreNoRoute(t *testing.T) {
	f := isolate(t, true)
	for _, line := range []string{"m brand-new-account"} {
		say(t, f.router, line)
		a, _, _ := newAdapter(t, config.Cartridge{})
		e := cerr(t, fire(t, a, spec(t, cartridge.ToolReadWrite, nil)))
		assert.Equal(t, cartridge.KindRateLimited, e.Kind, line)
		assert.Contains(t, e.Msg, "which is not one sc can drive", line)
		assert.Equal(t, Name, e.Cartridge)
	}
	assert.Empty(t, firings(t, f.claude))
	assert.Empty(t, f.cursor.ArgLists(t))
}

func TestRun_RouterErrors(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(t *testing.T, router *testutil.Shim)
		kind   cartridge.Kind
		retry  time.Duration
		substr string
	}{
		{"exit 1 none", func(t *testing.T, r *testutil.Shim) {
			fail(t, r, 1, "")
			writeFile(t, filepath.Join(r.Dir, "line"), "none\n")
		}, cartridge.KindRateLimited, NoRouteRetryAfter, "no account with quota left"},
		{"none on exit 0", func(t *testing.T, r *testutil.Shim) { say(t, r, "none") }, cartridge.KindRateLimited, NoRouteRetryAfter, "no account with quota left"},
		{"routes.json fault", func(t *testing.T, r *testutil.Shim) {
			fail(t, r, 2, "dandelion: routes file /x/routes.json: unknown key route.kilo\n")
		}, cartridge.KindNotInstalled, 0, "dandelion cannot route: dandelion: routes file /x/routes.json: unknown key route.kilo"},
		{"unparseable line", func(t *testing.T, r *testutil.Shim) { say(t, r, "garbage") }, cartridge.KindCrash, 0, `route line "garbage"`},
		{"two lines", func(t *testing.T, r *testutil.Shim) { say(t, r, "a acct-a\nb acct-a") }, cartridge.KindCrash, 0, "more than one line"},
		{"other exit", func(t *testing.T, r *testutil.Shim) { fail(t, r, 3, "boom") }, cartridge.KindCrash, 0, "dandelion route failed"},
		{"exit 1 without none is a crash", func(t *testing.T, r *testutil.Shim) {
			fail(t, r, 1, "TypeError: Cannot read properties of undefined (reading 'usage')\n    at probe (/x/src/probes/claude.ts:12:3)\n")
		}, cartridge.KindCrash, 0, "dandelion route failed: TypeError: Cannot read properties of undefined (reading 'usage')"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := isolate(t, false)
			tc.setup(t, f.router)
			a, _, _ := newAdapter(t, config.Cartridge{})
			e := cerr(t, fire(t, a, spec(t, cartridge.ToolReadOnly, nil)))
			assert.Equal(t, tc.kind, e.Kind)
			assert.Equal(t, tc.retry, e.RetryAfter)
			assert.Contains(t, e.Error(), tc.substr)
			assert.Equal(t, Name, e.Cartridge)
			assert.Empty(t, firings(t, f.claude))
			// A route failure is never cached: the next firing asks again,
			// while accounts --json stays cached from the first call.
			_ = fire(t, a, spec(t, cartridge.ToolReadOnly, nil))
			assert.Len(t, routeCalls(t, f.router), 2)
			assert.Len(t, accountCalls(t, f.router), 1)
		})
	}
	t.Run("routes.json fault is not retryable", func(t *testing.T) {
		assert.False(t, cartridge.KindNotInstalled.Retryable())
	})
}

func TestRun_RouterMissing(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin")
	a, _, _ := newAdapter(t, config.Cartridge{Command: "no-such-dandelion"})
	e := cerr(t, fire(t, a, spec(t, cartridge.ToolReadOnly, nil)))
	assert.Equal(t, cartridge.KindNotInstalled, e.Kind)
	assert.Contains(t, e.Error(), "no-such-dandelion not found on PATH")
}

func TestRun_CancelledWaitStopsTheRouter(t *testing.T) {
	f := isolate(t, false)
	say(t, f.router, "claude-opus-5-5 high acct-a")
	writeFile(t, filepath.Join(f.router.Dir, "sleep"), "30")
	a, _, _ := newAdapter(t, config.Cartridge{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		require.Eventually(t, func() bool {
			// Call #1 is accounts --json; call #2 is the first route call.
			_, err := os.Stat(filepath.Join(f.router.Dir, "pid.2"))
			return err == nil
		}, testutil.Patience(5*time.Second), 10*time.Millisecond)
		cancel()
	}()
	_, err := a.Run(ctx, spec(t, cartridge.ToolReadOnly, okEnv(t)))
	assert.Equal(t, cartridge.KindKilled, cerr(t, err).Kind)

	// The last waiter gave up, so the probe round is stopped rather than
	// left running after the run, and nothing is cached.
	pid, err := strconv.Atoi(routeRecorded(t, f.router, "pid", 1))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return syscall.Kill(pid, 0) != nil },
		testutil.Patience(5*time.Second), 20*time.Millisecond, "the router is still running")
	require.NoError(t, os.Remove(filepath.Join(f.router.Dir, "sleep")))
	require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadOnly, okEnv(t))))
	assert.Len(t, routeCalls(t, f.router), 2, "the next firing starts a new call")
	assert.Len(t, accountCalls(t, f.router), 1)
}

func TestRoute_WaiterGivingUpKeepsTheSharedCall(t *testing.T) {
	f := isolate(t, false)
	say(t, f.router, "claude-opus-5-5 high acct-a")
	writeFile(t, filepath.Join(f.router.Dir, "sleep"), "0.5")
	a, _, _ := newAdapter(t, config.Cartridge{})

	done := make(chan error, 1)
	go func() { done <- fire(t, a, spec(t, cartridge.ToolReadOnly, okEnv(t))) }()
	require.Eventually(t, func() bool { return len(routeCalls(t, f.router)) == 1 },
		testutil.Patience(5*time.Second), 10*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := a.Run(ctx, spec(t, cartridge.ToolReadOnly, okEnv(t)))
	assert.Equal(t, cartridge.KindKilled, cerr(t, err).Kind)
	require.NoError(t, <-done, "the other waiter still gets the route")
	assert.Len(t, routeCalls(t, f.router), 1)
	assert.Len(t, accountCalls(t, f.router), 1)
}

func TestRoute_CacheHitAndExpiry(t *testing.T) {
	f := isolate(t, true)
	say(t, f.router, "claude-opus-5-5 high acct-a")
	a, logs, clock := newAdapter(t, config.Cartridge{})

	require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadOnly, okEnv(t))))
	clock.Advance(CacheTTL - time.Second)
	require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadExec, okEnv(t))), "same allowed set as read_only")
	assert.Len(t, routeCalls(t, f.router), 1, "the second firing used the cached route")
	assert.Contains(t, logs.String(), "cached=true")

	// read_write may also use acct-cur: another account set, another route.
	require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadWrite, okEnv(t))))
	assert.Len(t, routeCalls(t, f.router), 2)

	clock.Advance(time.Second)
	require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadOnly, okEnv(t))))
	assert.Len(t, routeCalls(t, f.router), 3, "an expired route is asked for again")
	assert.Len(t, accountCalls(t, f.router), 1)
}

func TestRoute_Singleflight(t *testing.T) {
	f := isolate(t, false)
	say(t, f.router, "claude-opus-5-5 high acct-a")
	writeFile(t, filepath.Join(f.router.Dir, "sleep"), "0.5")
	a, _, _ := newAdapter(t, config.Cartridge{})

	const n = 6
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s, err := a.Run(context.Background(), spec(t, cartridge.ToolReadOnly, okEnv(t)))
			if err == nil {
				_, err = cartridge.Collect(s, nil)
			}
			errs[i] = err
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	assert.Len(t, accountCalls(t, f.router), 1, "concurrent firings share one accounts load")
	assert.Len(t, routeCalls(t, f.router), 1, "concurrent firings share one router call")
	assert.Len(t, firings(t, f.claude), n)
}

func TestRun_InnerFailures(t *testing.T) {
	cases := []struct {
		name    string
		stderr  string
		kind    cartridge.Kind
		retry   time.Duration
		msg     string
		benches bool
	}{
		{"credits become a short rate limit", "Credit balance is too low", cartridge.KindRateLimited, AccountRetryAfter,
			"account acct-alt (claude-opus-5-5) is out of credits; routing again", true},
		{"rate limit passes through", "API Error: Rate limit reached", cartridge.KindRateLimited, AccountRetryAfter,
			"account acct-alt (claude-opus-5-5) is rate limited; routing again", true},
		{"a logged-out account becomes a short rate limit", "Invalid API key · Please run /login", cartridge.KindRateLimited, AccountRetryAfter,
			"account acct-alt (claude-opus-5-5) is not logged in; routing again", true},
		{"crash keeps the route", "segfault", cartridge.KindCrash, 0, "account acct-alt (claude-opus-5-5)", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := isolate(t, false)
			say(t, f.router, "claude-opus-5-5 high acct-alt")
			a, _, _ := newAdapter(t, config.Cartridge{})
			s, err := a.Run(context.Background(), spec(t, cartridge.ToolReadOnly, map[string]string{"SC_CLAUDE_STDERR": tc.stderr, "SC_CLAUDE_EXIT": "1"}))
			require.NoError(t, err)
			evs, _, err := collect(t, s)
			e := cerr(t, err)
			assert.Equal(t, tc.kind, e.Kind)
			assert.Equal(t, tc.retry, e.RetryAfter)
			assert.Contains(t, e.Msg, tc.msg)
			assert.Equal(t, Name, e.Cartridge)
			assert.False(t, errors.Is(err, cartridge.ErrCreditsExhausted), "an account's credits must never retire the cartridge")
			last := evs[len(evs)-1]
			require.Equal(t, cartridge.EventError, last.Kind)
			assert.Equal(t, tc.kind, cartridge.KindOf(last.Err), "the terminal event agrees with Wait")

			// After an account failure the next firing asks the router
			// again, without --max-age so it probes afresh instead of
			// answering from a stale snapshot, and with the account
			// disabled so it cannot be named again.
			say(t, f.router, "claude-opus-5-5 high acct-a")
			require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadOnly, okEnv(t))))
			calls := routeCalls(t, f.router)
			if !tc.benches {
				assert.Len(t, calls, 1)
				return
			}
			require.Len(t, calls, 2)
			assert.Equal(t, []string{"route"}, calls[1])
			assert.Contains(t, strings.Split(routeRecorded(t, f.router, "disable", 2), ","), "acct-alt")
			require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadOnly, okEnv(t))))
			assert.Len(t, routeCalls(t, f.router), 2, "the fresh answer is cached again")
		})
	}
}

func TestRun_InnerNotInstalledDropsTheRoute(t *testing.T) {
	f := isolate(t, false)
	say(t, f.router, "claude-opus-5-5 high acct-a")
	a, _, _ := newAdapter(t, config.Cartridge{})
	require.NoError(t, os.Remove(f.claude.Path))
	_, err := a.Run(context.Background(), spec(t, cartridge.ToolReadOnly, okEnv(t)))
	e := cerr(t, err)
	assert.Equal(t, cartridge.KindNotInstalled, e.Kind)
	assert.Contains(t, e.Msg, "account acct-a (claude-opus-5-5): claude is not on PATH")
	assert.Equal(t, Name, e.Cartridge)
	_ = fire(t, a, spec(t, cartridge.ToolReadOnly, okEnv(t)))
	calls := routeCalls(t, f.router)
	require.Len(t, calls, 2, "a delegated CLI gone missing drops the cached route")
	assert.NotContains(t, strings.Split(routeRecorded(t, f.router, "disable", 2), ","), "acct-a", "a missing claude does not bench the account")
}

func TestRun_BenchedAccountIsNotRoutedUntilItsTime(t *testing.T) {
	f := isolate(t, false)
	say(t, f.router, "claude-opus-5-5 high acct-alt")
	a, _, clock := newAdapter(t, config.Cartridge{})
	err := fire(t, a, spec(t, cartridge.ToolReadOnly, map[string]string{"SC_CLAUDE_STDERR": "API Error: Rate limit reached", "SC_CLAUDE_EXIT": "1"}))
	require.Equal(t, cartridge.KindRateLimited, cerr(t, err).Kind)

	// The router's probe still sees headroom and names it again: refused.
	e := cerr(t, fire(t, a, spec(t, cartridge.ToolReadOnly, okEnv(t))))
	assert.Equal(t, cartridge.KindRateLimited, e.Kind)
	assert.Contains(t, e.Msg, `dandelion routed to "acct-alt" (claude-opus-5-5 high acct-alt), which failed recently and is benched`)
	assert.Empty(t, firings(t, f.claude)[1:], "the benched account was fired on")

	clock.Advance(BenchFor)
	require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadOnly, okEnv(t))))
	assert.NotContains(t, strings.Split(routeRecorded(t, f.router, "disable", len(routeCalls(t, f.router))), ","), "acct-alt")
}

func TestRun_EveryAccountBenched(t *testing.T) {
	f := isolate(t, false)
	a, _, _ := newAdapter(t, config.Cartridge{})
	accounts, err := a.Accounts(context.Background())
	require.NoError(t, err)
	for i, id := range a.allowed(accounts, cartridge.ToolReadOnly) {
		a.bench(id, time.Duration(30+i)*time.Second)
	}
	e := cerr(t, fire(t, a, spec(t, cartridge.ToolReadOnly, nil)))
	assert.Equal(t, cartridge.KindRateLimited, e.Kind)
	assert.Equal(t, 30*time.Second, e.RetryAfter, "until the first account is back")
	assert.Contains(t, e.Msg, "benched")
	assert.Empty(t, routeCalls(t, f.router), "no router call can help")
}

func TestRelabel_RateLimitRetryAfter(t *testing.T) {
	t.Parallel()
	a, _, _ := newAdapter(t, config.Cartridge{})
	for in, want := range map[time.Duration]time.Duration{
		0:                AccountRetryAfter,
		10 * time.Second: 10 * time.Second,
		3 * time.Hour:    AccountRetryAfter,
	} {
		err := cartridge.NewError(cartridge.KindRateLimited, "x", "slow down", nil)
		err.RetryAfter = in
		got := cerr(t, a.relabel(err, fired{Route{Model: "m", Account: "acct-a"}}))
		assert.Equal(t, want, got.RetryAfter, in)
	}
}

func TestRoute_InvalidationOvertakesAFlight(t *testing.T) {
	f := isolate(t, false)
	say(t, f.router, "claude-opus-5-5 high acct-a")
	writeFile(t, filepath.Join(f.router.Dir, "sleep"), "0.5")
	a, _, _ := newAdapter(t, config.Cartridge{})
	done := make(chan error, 1)
	go func() { done <- fire(t, a, spec(t, cartridge.ToolReadOnly, okEnv(t))) }()
	require.Eventually(t, func() bool { return len(routeCalls(t, f.router)) == 1 },
		testutil.Patience(5*time.Second), 10*time.Millisecond)
	// Another firing fails on the account while the call is running.
	a.invalidate(Route{Model: "claude-opus-5-5", Account: "acct-a"})
	require.NoError(t, <-done)
	require.NoError(t, os.Remove(filepath.Join(f.router.Dir, "sleep")))
	require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadOnly, okEnv(t))))
	calls := routeCalls(t, f.router)
	require.Len(t, calls, 2, "the overtaken answer was cached")
	assert.Equal(t, []string{"route"}, calls[1])
}

func TestRoute_FreshProbeSurvivesAFailedCall(t *testing.T) {
	f := isolate(t, false)
	a, _, clock := newAdapter(t, config.Cartridge{})
	a.invalidate(Route{Model: "m", Account: "acct-a"})
	fail(t, f.router, 3, "boom")
	require.Error(t, fire(t, a, spec(t, cartridge.ToolReadOnly, nil)))
	say(t, f.router, "claude-opus-5-5 high acct-a")
	require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadOnly, okEnv(t))))
	clock.Advance(CacheTTL)
	require.NoError(t, fire(t, a, spec(t, cartridge.ToolReadOnly, okEnv(t))))
	maxAge := []string{"route", "--max-age", "120"}
	assert.Equal(t, [][]string{{"route"}, {"route"}, maxAge}, routeCalls(t, f.router))
	assert.Len(t, accountCalls(t, f.router), 1)
}

func TestToolPolicyEnforcement(t *testing.T) {
	f := isolate(t, false)
	setAccounts(t, f.router, []Account{
		{ID: "acct-a", Driver: DriverClaude, Vision: true},
		{ID: "acct-b", Driver: DriverCodex},
		{ID: "acct-c", Driver: "nosuchcli"},
	})
	c, err := New(Name, config.Cartridge{Model: "high"})
	require.NoError(t, err)
	en, err := agents.EnforcementFor(c, cartridge.ToolReadOnly)
	require.NoError(t, err)
	assert.Equal(t, agents.EnforceNative, en.Mode)
	assert.Equal(t, Name, en.Cartridge)
	assert.Equal(t, claude.ToolFlags(cartridge.ToolReadOnly), en.Controls)
	assert.Contains(t, en.Detail, "routed to Claude Code accounts only")
	require.NoError(t, en.Check())

	en, err = agents.EnforcementFor(c, cartridge.ToolReadExec)
	require.NoError(t, err)
	assert.Equal(t, agents.EnforceNative, en.Mode)
	assert.Equal(t, Name, en.Cartridge)
	assert.Empty(t, en.Controls, "controls are route-specific across multiple native drivers")
	assert.Contains(t, en.Detail, "every routed driver enforces read_exec natively")
	assert.Contains(t, en.Detail, "Claude Code accounts")
	assert.Contains(t, en.Detail, "Codex accounts")
	require.NoError(t, en.Check())

	en, err = agents.EnforcementFor(c, cartridge.ToolReadWrite)
	require.NoError(t, err)
	assert.Equal(t, agents.EnforceNone, en.Mode)

	enf, ok := c.(agents.ToolPolicyEnforcer)
	require.True(t, ok)
	_, err = enf.ToolPolicyEnforcement("bogus")
	assert.Error(t, err)
	assert.Len(t, accountCalls(t, f.router), 1)
}

func TestDetect(t *testing.T) {
	f := isolate(t, false)
	setAccounts(t, f.router, []Account{
		{ID: "acct-a", Driver: DriverClaude, Vision: true},
		{ID: "acct-b", Driver: DriverCodex, Home: filepath.Join(t.TempDir(), "codex-b")},
		{ID: "acct-c", Driver: "nosuchcli"},
	})
	a, _, _ := newAdapter(t, config.Cartridge{Model: "high"})
	st, err := a.Detect(context.Background())
	require.NoError(t, err)
	assert.True(t, st.Ready())
	assert.Equal(t, f.router.Path, st.Path)
	assert.Equal(t, "2.1.309", st.Version)
	assert.Equal(t, cartridge.AuthOK, st.Auth)
	assert.Contains(t, st.Detail, "dandelion route --high over acct-a (claude)")
	assert.Contains(t, st.Detail, "acct-b (codex not on PATH)")
	assert.Contains(t, st.Detail, "acct-c")
	assert.Contains(t, st.Detail, "claude: logged in as user@example.com")
	assert.Equal(t, [][]string{{"accounts", "--json"}}, accountCalls(t, f.router))
	assert.Empty(t, routeCalls(t, f.router), "Detect must not run a probe round")
	assert.Equal(t, [][]string{{"--version"}, {"auth", "status", "--json"}}, f.claude.ArgLists(t))

	f.codex = testutil.FakeBin(t, "codex", codexShimScript)
	std, _, _ := newAdapter(t, config.Cartridge{})
	st, err = std.Detect(context.Background())
	require.NoError(t, err)
	assert.Contains(t, st.Detail, "dandelion route over acct-a (claude), acct-b (codex)")
	assert.Contains(t, st.Detail, "skipped: acct-c")
}

func TestDetect_Missing(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin")
	a, _, _ := newAdapter(t, config.Cartridge{})
	st, err := a.Detect(context.Background())
	assert.Equal(t, cartridge.KindNotInstalled, cerr(t, err).Kind)
	assert.False(t, st.Installed)
	assert.Equal(t, "dandelion not found on PATH", st.Detail)

	// The router alone is not enough: the product owner needs Claude Code.
	router := testutil.FakeBin(t, DefaultBinary, routerShimScript)
	setAccounts(t, router, []Account{{ID: "acct-a", Driver: DriverClaude}})
	b, _, _ := newAdapter(t, config.Cartridge{})
	_, err = b.Detect(context.Background())
	assert.Equal(t, cartridge.KindNotInstalled, cerr(t, err).Kind)
	assert.Contains(t, err.Error(), "cartridge dandelion")
}

func TestDisabled(t *testing.T) {
	t.Parallel()
	accounts := []Account{
		{ID: "acct-a", Driver: DriverClaude},
		{ID: "acct-b", Driver: DriverCodex},
		{ID: "acct-c", Driver: "nosuchcli"},
	}
	all := []string{"acct-a", "acct-b", "acct-c"}
	assert.Empty(t, Disabled(accounts, all, ""))
	assert.Equal(t, "acct-a,acct-b,acct-c", Disabled(accounts, nil, ""))
	assert.Equal(t, "acct-a,x", Disabled(accounts, all, " acct-a ,x,,acct-a"))
}
