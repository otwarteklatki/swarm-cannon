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
// serve a browse firing: the three Claude Code accounts that run Anthropic
// models, and nothing else. claude-deepseek and claude-ollama are Claude
// Code too and still serve every other policy, but they front model
// families that are not known to read images, so the router is told to skip
// them and a route that names one anyway starts nothing.
func TestStewardDandelionBrowseProviders(t *testing.T) {
	serving := []string{"claude", "claude-work", "claude-animus"}
	excluded := []string{"claude-deepseek", "claude-ollama"}
	available := func(Driver) bool { return true }

	// The table and the one function that reads it.
	assert.Equal(t, serving, allowedProviders(Providers, builtinDrivers, cartridge.ToolBrowse, available))
	for _, p := range Providers {
		want := slices.Contains(serving, p.ID)
		assert.Equal(t, want, p.Vision, "%s Vision", p.ID)
		assert.Equal(t, want, p.allows(cartridge.ToolBrowse), "%s browse", p.ID)
		assert.Equal(t, want, providerServes(builtinDrivers, p, cartridge.ToolBrowse), "%s browse", p.ID)
		if want {
			assert.Equal(t, DriverClaude, p.Driver, "%s is served by Claude Code", p.ID)
		}
	}
	for _, id := range excluded {
		p, ok := providerByID(id)
		require.True(t, ok, "%s is still a provider id; confirm the ids in providers.go", id)
		assert.Equal(t, DriverClaude, p.Driver, "%s is Claude Code in front of another model family", id)
		assert.False(t, p.allows(cartridge.ToolBrowse), id)
		// The exclusion is about images, not about the adapter: the same
		// accounts keep every other policy.
		for _, policy := range []cartridge.ToolPolicy{cartridge.ToolReadOnly, cartridge.ToolReadExec, cartridge.ToolReadWrite} {
			assert.True(t, p.allows(policy), "%s %s", id, policy)
		}
	}
	// Only the Claude Code driver declares browse at all.
	for driver, capabilities := range builtinDrivers {
		_, ok := capabilities.policyMode(cartridge.ToolBrowse)
		assert.Equal(t, driver == DriverClaude, ok, driver)
	}
	assert.Equal(t, "claude-deepseek,claude-ollama,agy,kimi,grok,codex,codex-animus,cursor,junie,hermes,kilo",
		Disabled(serving, ""), "everything else is disabled for the router")

	// A browse firing: the router is told to skip every other account, and
	// the account it names gets the browser through Claude Code's flags.
	f := isolate(t, true)
	t.Setenv("HOME", t.TempDir())
	say(t, f.router, "claude-opus-5-5 high claude-work")
	a, _, _ := newAdapter(t, config.Cartridge{Model: "high"})
	sp := stewardBrowseSpec(t, okEnv(t))
	require.NoError(t, fire(t, a, sp))
	assert.Equal(t, "claude-deepseek,claude-ollama,agy,kimi,grok,codex,codex-animus,cursor,junie,hermes,kilo",
		recorded(t, f.router, "disable", 1))
	fired := firings(t, f.claude)
	require.Len(t, fired, 1)
	args := fired[0]
	i := slices.Index(args, "--mcp-config")
	require.GreaterOrEqual(t, i, 0, "the delegated Claude Code got no browser: %v", args)
	assert.Equal(t, []string{"--mcp-config", filepath.Join(sp.Browser.ConfigDir, "browser-mcp.json"), "--strict-mcp-config"}, args[i:i+3])
	assert.Contains(t, strings.Join(args, " "), "mcp__browser__browser_take_screenshot")
	assert.Equal(t, "claude-opus-5-5", args[slices.Index(args, "--model")+1])
	assert.FileExists(t, filepath.Join(sp.Browser.ConfigDir, "browser-mcp.json"))

	// A route that names an excluded account anyway is no route: nothing
	// is started, and the answer is not cached.
	for _, id := range excluded {
		f.claude.Reset(t)
		say(t, f.router, "deepseek-v4 "+id)
		b, _, _ := newAdapter(t, config.Cartridge{})
		e := cerr(t, fire(t, b, stewardBrowseSpec(t, okEnv(t))))
		assert.Equal(t, cartridge.KindRateLimited, e.Kind, id)
		assert.Equal(t, NoRouteRetryAfter, e.RetryAfter, id)
		assert.Contains(t, e.Error(), `dandelion routed to "`+id+`" (deepseek-v4 `+id+`), which cannot hold browse`)
		assert.Empty(t, firings(t, f.claude), "%s was started for a browse firing", id)

		// The same account is still used for a read-only firing.
		require.NoError(t, fire(t, b, spec(t, cartridge.ToolReadOnly, okEnv(t))), id)
		assert.Len(t, firings(t, f.claude), 1, id)
	}

	// An account sc has no browser for at all is refused the same way.
	f.claude.Reset(t)
	say(t, f.router, "auto cursor")
	c, _, _ := newAdapter(t, config.Cartridge{})
	e := cerr(t, fire(t, c, stewardBrowseSpec(t, okEnv(t))))
	assert.Contains(t, e.Error(), `which cannot hold browse`)
	assert.Empty(t, firings(t, f.claude))
	assert.Empty(t, f.cursor.ArgLists(t), "cursor-agent was started for a browse firing")

	// The enforcement sc reports before firing: native, Claude Code's own
	// flags, and the accounts by name.
	en, err := agents.EnforcementFor(c, cartridge.ToolBrowse)
	require.NoError(t, err)
	assert.True(t, en.Native())
	assert.Equal(t, Name, en.Cartridge)
	assert.Contains(t, en.Detail, "claude, claude-work, claude-animus")
	for _, id := range excluded {
		assert.NotContains(t, en.Detail, id)
	}
	assert.Contains(t, strings.Join(en.Controls, " "), "mcp__browser__browser_navigate")

	// A router with no account whose models read images cannot serve
	// browse, and says so before anything is fired.
	blind, _, _ := newAdapter(t, config.Cartridge{})
	blind.providers = nil
	for _, id := range excluded {
		p, _ := providerByID(id)
		blind.providers = append(blind.providers, p)
	}
	_, err = agents.EnforcementFor(blind, cartridge.ToolBrowse)
	require.ErrorContains(t, err, "no routed driver can enforce browse")
	_, err = agents.EnforcementFor(blind, cartridge.ToolReadOnly)
	require.NoError(t, err)
	require.Error(t, fire(t, blind, stewardBrowseSpec(t, okEnv(t))))
	assert.Empty(t, firings(t, f.claude), "an account that cannot read images was started for a browse firing")
}
