package claude

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
)

// stewardAllowedBrowserRules is the browse allow-list beyond the read-only
// shell, written out: these thirteen permission rules and no others.
var stewardAllowedBrowserRules = []string{
	"mcp__browser__browser_navigate",
	"mcp__browser__browser_navigate_back",
	"mcp__browser__browser_click",
	"mcp__browser__browser_hover",
	"mcp__browser__browser_type",
	"mcp__browser__browser_press_key",
	"mcp__browser__browser_select_option",
	"mcp__browser__browser_resize",
	"mcp__browser__browser_wait_for",
	"mcp__browser__browser_handle_dialog",
	"mcp__browser__browser_snapshot",
	"mcp__browser__browser_take_screenshot",
	"mcp__browser__browser_close",
}

// stewardDeniedRules is the browse deny list, written out: the file-editing
// tools, the web tools, and every tool of the pinned server that is not on
// the allow-list.
var stewardDeniedRules = []string{
	"Edit", "Write", "MultiEdit", "NotebookEdit",
	"WebSearch", "WebFetch",
	"mcp__browser__browser_evaluate",
	"mcp__browser__browser_run_code_unsafe",
	"mcp__browser__browser_file_upload",
	"mcp__browser__browser_drop",
	"mcp__browser__browser_tabs",
	"mcp__browser__browser_drag",
	"mcp__browser__browser_fill_form",
	"mcp__browser__browser_find",
	"mcp__browser__browser_emulate_media",
	"mcp__browser__browser_console_messages",
	"mcp__browser__browser_network_requests",
	"mcp__browser__browser_network_request",
}

// stewardBrowseSpec is a valid browse firing whose files live under dir.
func stewardBrowseSpec(dir string, env map[string]string) cartridge.RunSpec {
	return cartridge.RunSpec{
		Prompt:       "Walk the flows.",
		SystemPrompt: "You are a test.",
		Workdir:      filepath.Join(dir, "wt"),
		Model:        "opus",
		ToolPolicy:   cartridge.ToolBrowse,
		Env:          env,
		Browser: &cartridge.Browser{
			Command:       config.DefaultBrowserCommand(),
			Origin:        "http://127.0.0.1:43117",
			ScreenshotDir: filepath.Join(dir, "audit", "shots"),
			Viewports:     []string{"1280x800", "390x844"},
			ConfigDir:     filepath.Join(dir, "audit"),
		},
	}
}

// stewardServerTools reads the tool list of the pinned browser server.
func stewardServerTools(t testing.TB) []string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "..", "..", "testdata", "browser", "tools.txt"))
	require.NoError(t, err)
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	return strings.Fields(string(data))
}

// TestStewardBrowsePolicyClaudeFlags pins what a browse firing is given on
// Claude Code: the exact flags, the exact allow-list (the read-only shell
// plus thirteen browser tools; no file-editing tool, no web tool, nothing that
// runs script or uploads a file), the deny list, and the MCP config file Run
// writes for the one server the session may use.
func TestStewardBrowsePolicyClaudeFlags(t *testing.T) {
	flags := ToolFlags(cartridge.ToolBrowse)
	require.Equal(t, []string{
		"--permission-mode", "dontAsk",
		"--allowedTools", strings.Join(ReadOnlyShell, ",") + "," + strings.Join(stewardAllowedBrowserRules, ","),
		"--disallowedTools", strings.Join(stewardDeniedRules, ","),
	}, flags)

	allowed := strings.Split(flags[3], ",")
	assert.Equal(t, ReadOnlyShell, allowed[:len(ReadOnlyShell)], "browse allows everything read_only allows")
	assert.Equal(t, stewardAllowedBrowserRules, allowed[len(ReadOnlyShell):])
	assert.Len(t, stewardAllowedBrowserRules, 13)
	for _, rule := range allowed {
		for _, tool := range append(append([]string{"Bash"}, editTools...), WebTools...) {
			assert.NotEqual(t, tool, rule, "the browse allow-list must not hold %s", tool)
		}
		for _, word := range []string{"evaluate", "run_code", "script", "upload", "drop", "install"} {
			assert.NotContains(t, rule, word, "the browse allow-list must not hold a tool that can %s", word)
		}
		if !strings.HasPrefix(rule, "Bash(") {
			assert.True(t, strings.HasPrefix(rule, "mcp__"+BrowserServerName+"__browser_"), rule)
		}
	}
	denied := strings.Split(flags[5], ",")
	assert.Subset(t, denied, editTools)
	assert.Subset(t, denied, WebTools)
	assert.Subset(t, denied, []string{"mcp__browser__browser_evaluate", "mcp__browser__browser_run_code_unsafe", "mcp__browser__browser_file_upload"})
	for _, rule := range allowed {
		assert.NotContains(t, denied, rule)
	}

	// Allowed and withheld together are exactly what the pinned server
	// offers: a tool it has that sc never classified would fail here.
	classified := append(append([]string(nil), BrowserTools...), BrowserWithheldTools...)
	offered := stewardServerTools(t)
	sort.Strings(classified)
	sort.Strings(offered)
	assert.Equal(t, offered, classified, "testdata/browser/tools.txt and BrowserTools+BrowserWithheldTools disagree")
	assert.Equal(t, stewardAllowedBrowserRules, BrowserToolRules(BrowserTools))

	dir := t.TempDir()
	fixture := claudeFixture(t, "text-reply.jsonl")
	spec := stewardBrowseSpec(dir, map[string]string{"SC_CLAUDE_FIXTURE": fixture})
	require.NoError(t, os.MkdirAll(spec.Workdir, 0o755))
	cfgPath := filepath.Join(dir, "audit", "browser-mcp.json")
	assert.Equal(t, cfgPath, BrowserConfigPath(*spec.Browser))

	a := claudeNewAdapter(t, config.Cartridge{Args: []string{"--effort", "high"}})
	want := []string{
		"-p", "--output-format", "stream-json", "--verbose",
		"--model", "opus",
		"--append-system-prompt", "You are a test.",
		"--permission-mode", "dontAsk",
		"--allowedTools", flags[3],
		"--disallowedTools", flags[5],
		"--mcp-config", cfgPath, "--strict-mcp-config",
		"--effort", "high",
	}
	assert.Equal(t, want, a.Args(spec))

	// Web tools never join a browse firing, even for a spec that asks.
	web := spec
	web.Web = true
	assert.Equal(t, want, a.Args(web))
	require.ErrorContains(t, web.Validate(), "never has web search or fetch tools")

	// Run writes the config before it starts the CLI, and starts the CLI
	// with exactly those arguments.
	shim := claudeShim(t)
	sess, err := a.Run(context.Background(), spec)
	require.NoError(t, err)
	_, err = cartridge.Collect(sess, nil)
	require.NoError(t, err)
	calls := shim.ArgLists(t)
	require.Len(t, calls, 1)
	assert.Equal(t, want, calls[0])

	data, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	var cfg struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	require.NoError(t, json.Unmarshal(data, &cfg))
	require.Len(t, cfg.MCPServers, 1, "one server and no other")
	server, ok := cfg.MCPServers["browser"]
	require.True(t, ok)
	shots := filepath.Join(dir, "audit", "shots")
	assert.Equal(t, "sh", server.Command)
	assert.Equal(t, []string{
		"-c", `cd "$1" && shift && exec "$@"`, "sc-browser", shots,
		"npx", "-y", "@playwright/mcp@0.0.84",
		"--headless",
		"--isolated",
		"--browser", "chromium",
		"--ignore-roots",
		"--no-webmcp",
		"--block-service-workers",
		"--snapshot-mode", "none",
		"--output-dir", shots,
		"--viewport-size", "1280x800",
		"--allowed-origins", "http://127.0.0.1:43117",
		"--proxy-server", "http://127.0.0.1:9",
		"--proxy-bypass", "<-loopback>,127.0.0.1:43117",
	}, server.Args)
	info, err := os.Stat(cfgPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	assert.DirExists(t, shots)
	left, err := os.ReadDir(filepath.Join(dir, "audit"))
	require.NoError(t, err)
	var names []string
	for _, e := range left {
		names = append(names, e.Name())
	}
	assert.Equal(t, []string{"browser-mcp.json", "shots"}, names, "no temporary file is left beside the config")
	inWorktree, err := os.ReadDir(spec.Workdir)
	require.NoError(t, err)
	assert.Empty(t, inWorktree, "nothing is written into the agent's worktree")

	// The enforcement the supervisor logs is these same flags.
	en, err := a.ToolPolicyEnforcement(cartridge.ToolBrowse)
	require.NoError(t, err)
	assert.True(t, en.Native())
	assert.Equal(t, flags, en.Controls)
	assert.NotEmpty(t, en.Detail)

	// A browser that cannot be configured is a firing that does not start.
	shim.Reset(t)
	blocked := stewardBrowseSpec(dir, map[string]string{"SC_CLAUDE_FIXTURE": fixture})
	blocked.Workdir = spec.Workdir
	blocked.Browser.ConfigDir = filepath.Join(cfgPath, "not-a-directory")
	_, err = a.Run(context.Background(), blocked)
	require.Error(t, err)
	assert.Equal(t, cartridge.KindCrash, cartridge.KindOf(err))
	assert.Contains(t, err.Error(), "could not write the browser MCP config")
	assert.Empty(t, shim.ArgLists(t), "the CLI must not start without its browser config")

	missing := spec
	missing.Browser = nil
	_, err = a.Run(context.Background(), missing)
	require.ErrorContains(t, err, "has no browser settings")
	assert.Empty(t, shim.ArgLists(t))

	// No other policy gets the server or its tools.
	for _, p := range cartridge.ToolPolicies() {
		if p == cartridge.ToolBrowse {
			continue
		}
		other := a.Args(cartridge.RunSpec{Prompt: "x", Workdir: "/w", ToolPolicy: p})
		assert.False(t, slices.Contains(other, "--mcp-config"), p)
		assert.False(t, slices.Contains(other, "--strict-mcp-config"), p)
		assert.NotContains(t, strings.Join(other, " "), "mcp__", p)
	}
}
