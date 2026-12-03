package dandelion

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
)

// stewardBrowseSpec is a browse firing with its browser files under a
// temporary directory.
func stewardBrowseSpec(t *testing.T, env map[string]string) cartridge.RunSpec {
	t.Helper()
	dir := t.TempDir()
	s := spec(t, cartridge.ToolBrowse, env)
	s.Labels = cartridge.Labels{cartridge.LabelAgent: "steward-audit-1"}
	s.Browser = &cartridge.Browser{
		Command:       config.DefaultBrowserCommand(),
		Origin:        "http://127.0.0.1:43117",
		ScreenshotDir: filepath.Join(dir, "shots"),
		Viewports:     []string{"1280x800"},
		ConfigDir:     dir,
	}
	return s
}

// TestStewardDandelionBrowseProviders pins which dandelion accounts may
// serve a browse firing: only claude-driver accounts with Vision=true.
// Claude accounts without Vision keep every other policy, but are disabled
// for browse and refused if routed anyway. Non-claude drivers never serve
// browse even if marked vision=true.
func TestStewardDandelionBrowseProviders(t *testing.T) {
	accounts := []Account{
		{ID: "acct-a", Driver: DriverClaude, Vision: true},
		{ID: "acct-a2", Driver: DriverClaude, Vision: true, Home: filepath.Join(t.TempDir(), "claude-a2")},
		{ID: "acct-nv", Driver: DriverClaude},
		{ID: "acct-codex-v", Driver: DriverCodex, Vision: true},
		{ID: "acct-cur", Driver: DriverCursor},
		{ID: "acct-bad", Driver: "nosuchcli", Vision: true},
	}
	serving := []string{"acct-a", "acct-a2"}
	available := func(Driver) bool { return true }

	assert.Equal(t, serving, allowedAccounts(accounts, builtinDrivers, cartridge.ToolBrowse, available))
	for _, acct := range accounts {
		want := slices.Contains(serving, acct.ID)
		assert.Equal(t, want, accountServes(builtinDrivers, acct, cartridge.ToolBrowse), "%s browse", acct.ID)
	}
	// A non-vision claude account keeps every other policy.
	nv, ok := accountByID(accounts, "acct-nv")
	require.True(t, ok)
	for _, policy := range []cartridge.ToolPolicy{cartridge.ToolReadOnly, cartridge.ToolReadExec, cartridge.ToolReadWrite} {
		assert.True(t, accountServes(builtinDrivers, nv, policy), "acct-nv %s", policy)
	}
	// Only the Claude Code driver declares browse at all.
	for driver, capabilities := range builtinDrivers {
		_, ok := capabilities.policyMode(cartridge.ToolBrowse)
		assert.Equal(t, driver == DriverClaude, ok, driver)
	}
	assert.Equal(t, "acct-nv,acct-codex-v,acct-cur,acct-bad",
		Disabled(accounts, serving, ""), "everything else is disabled for the router")

	// A browse firing: the router is told to skip every non-vision / non-claude
	// account, and the account it names gets the browser through Claude Code's flags.
	f := isolate(t, true)
	setAccounts(t, f.router, accounts)
	say(t, f.router, "claude-opus-5-5 high acct-a2")
	a, _, _ := newAdapter(t, config.Cartridge{Model: "high"})
	sp := stewardBrowseSpec(t, okEnv(t))
	require.NoError(t, fire(t, a, sp))
	assert.Equal(t, "acct-nv,acct-codex-v,acct-cur,acct-bad",
		routeRecorded(t, f.router, "disable", 1))
	fired := firings(t, f.claude)
	require.Len(t, fired, 1)
	args := fired[0]
	i := slices.Index(args, "--mcp-config")
	require.GreaterOrEqual(t, i, 0, "the delegated Claude Code got no browser: %v", args)
	assert.Equal(t, []string{"--mcp-config", filepath.Join(sp.Browser.ConfigDir, "browser-mcp.json"), "--strict-mcp-config"}, args[i:i+3])
	assert.Contains(t, strings.Join(args, " "), "mcp__browser__browser_take_screenshot")
	assert.Equal(t, "claude-opus-5-5", args[slices.Index(args, "--model")+1])
	assert.FileExists(t, filepath.Join(sp.Browser.ConfigDir, "browser-mcp.json"))

	// A route that names a non-vision claude account anyway is no route:
	// nothing is started, and the answer is not cached.
	f.claude.Reset(t)
	say(t, f.router, "some-model acct-nv")
	b, _, _ := newAdapter(t, config.Cartridge{})
	e := cerr(t, fire(t, b, stewardBrowseSpec(t, okEnv(t))))
	assert.Equal(t, cartridge.KindRateLimited, e.Kind)
	assert.Equal(t, NoRouteRetryAfter, e.RetryAfter)
	assert.Contains(t, e.Error(), `dandelion routed to "acct-nv" (some-model acct-nv), which cannot hold browse`)
	assert.Empty(t, firings(t, f.claude), "acct-nv was started for a browse firing")

	// The same account is still used for a read-only firing.
	require.NoError(t, fire(t, b, spec(t, cartridge.ToolReadOnly, okEnv(t))))
	assert.Len(t, firings(t, f.claude), 1)

	// An account sc has no browser for at all is refused the same way.
	f.claude.Reset(t)
	say(t, f.router, "auto acct-cur")
	c, _, _ := newAdapter(t, config.Cartridge{})
	e = cerr(t, fire(t, c, stewardBrowseSpec(t, okEnv(t))))
	assert.Contains(t, e.Error(), `which cannot hold browse`)
	assert.Empty(t, firings(t, f.claude))
	assert.Empty(t, f.cursor.ArgLists(t), "cursor-agent was started for a browse firing")

	// The enforcement sc reports before firing: native, Claude Code's own
	// flags, and the vision-marked claude accounts by name.
	en, err := agents.EnforcementFor(c, cartridge.ToolBrowse)
	require.NoError(t, err)
	assert.True(t, en.Native())
	assert.Equal(t, Name, en.Cartridge)
	assert.Contains(t, en.Detail, "acct-a, acct-a2")
	assert.NotContains(t, en.Detail, "acct-nv")
	assert.NotContains(t, en.Detail, "acct-codex-v")
	assert.Contains(t, strings.Join(en.Controls, " "), "mcp__browser__browser_navigate")

	// A router with no account whose models read images cannot serve
	// browse, and says so before anything is fired.
	blind, _, _ := newAdapter(t, config.Cartridge{})
	seedAccounts(blind, Account{ID: "acct-nv", Driver: DriverClaude})
	_, err = agents.EnforcementFor(blind, cartridge.ToolBrowse)
	require.ErrorContains(t, err, "no routed driver can enforce browse")
	_, err = agents.EnforcementFor(blind, cartridge.ToolReadOnly)
	require.NoError(t, err)
	require.Error(t, fire(t, blind, stewardBrowseSpec(t, okEnv(t))))
	assert.Empty(t, firings(t, f.claude), "an account that cannot read images was started for a browse firing")
}
