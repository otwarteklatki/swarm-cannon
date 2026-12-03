package cli

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/testutil"
)

// TestStewardBrowseRefusedByOtherAdapters builds every shipped adapter the
// way a run does and asks each for a browse firing. Only Claude Code, and
// dandelion through its Claude Code accounts, may serve one. Every other
// adapter refuses before anything fires, with the one sentinel, both when sc
// asks how it would hold the policy and when it is told to run regardless,
// and none of them starts its CLI.
func TestStewardBrowseRefusedByOtherAdapters(t *testing.T) {
	serving := []string{"claude", "dandelion"}

	// Every adapter is pointed at this stand-in instead of its own CLI, so
	// one that started a process would leave a record here. Dandelion loads
	// its configured account list from `accounts --json` to know which
	// accounts can serve browse, so it gets its own stand-in that answers only
	// `accounts --json` and fails on any other invocation (such as `route`).
	cli := testutil.FakeBin(t, "sc-steward-stand-in", "exit 0")
	dandelionCLI := testutil.FakeBin(t, "sc-steward-dandelion", `if [ "$1" = "accounts" ] && [ "$2" = "--json" ]; then
  printf '%s\n' '[{"id":"acct-a","driver":"claude","vision":true},{"id":"acct-b","driver":"codex"}]'
  exit 0
fi
echo "unexpected dandelion invocation: $*" >&2
exit 9`)

	dir := t.TempDir()
	spec := cartridge.RunSpec{
		Prompt:     "Walk the flows.",
		Workdir:    dir,
		ToolPolicy: cartridge.ToolBrowse,
		Browser: &cartridge.Browser{
			Command:       config.DefaultBrowserCommand(),
			Origin:        "http://127.0.0.1:43117",
			ScreenshotDir: filepath.Join(dir, "ux", "shots"),
			Viewports:     []string{"1280x800"},
			ConfigDir:     filepath.Join(dir, "ux"),
		},
	}
	require.NoError(t, spec.Validate())

	// The shipped set is config.KnownCartridges; nothing registered in the
	// binary may sit outside it unnoticed (the mock is the test adapter).
	for _, name := range cartridge.Default.Names() {
		if name != "mock" {
			assert.Contains(t, config.KnownCartridges, name, "a registered adapter this test does not cover")
		}
	}

	var refused []string
	for _, name := range config.KnownCartridges {
		require.True(t, cartridge.Default.Has(name), "%s is not registered", name)
		cfg := config.Cartridge{Command: cli.Path}
		if name == "dandelion" {
			cfg.Command = dandelionCLI.Path
			cfg.Model = "high"
		}
		c, err := cartridge.Default.New(name, cfg)
		require.NoError(t, err, name)

		en, err := agents.EnforcementFor(c, cartridge.ToolBrowse)
		if slices.Contains(serving, name) {
			require.NoError(t, err, name)
			assert.True(t, en.Native(), "%s holds browse with its own controls", name)
			assert.NoError(t, en.Check(), name)
			continue
		}
		refused = append(refused, name)

		require.Error(t, err, "%s must refuse browse", name)
		assert.True(t, errors.Is(err, cartridge.ErrBrowseUnsupported), "%s: %v", name, err)
		assert.Contains(t, err.Error(), `agents: cartridge "`+name+`" refused tool policy browse: `, name)
		assert.Contains(t, err.Error(), "browse is unavailable: sc can give a browser only to Claude Code", name)
		assert.Empty(t, en.Mode, "%s: a refusal is not a degrade to a copied worktree", name)

		// The same answer for the task-level question the supervisor asks.
		_, err = agents.EnforcementForFiring(c, "", "audit")
		assert.True(t, errors.Is(err, cartridge.ErrBrowseUnsupported), "%s: %v", name, err)

		// And for a caller that fires without asking.
		sess, err := c.Run(context.Background(), spec)
		require.Error(t, err, "%s ran a browse firing", name)
		assert.Nil(t, sess, name)
		assert.True(t, errors.Is(err, cartridge.ErrBrowseUnsupported), "%s: %v", name, err)

		// The refusal is about the browser and nothing else: the adapter
		// still holds the policy it always held.
		_, err = agents.EnforcementFor(c, cartridge.ToolReadWrite)
		assert.NoError(t, err, name)
	}

	assert.Equal(t, []string{"cursor", "agy", "codex", "kimi", "grok", "junie", "hermes", "kilo"}, refused,
		"every shipped adapter but Claude Code and dandelion refuses browse")
	assert.Empty(t, cli.ArgLists(t), "an adapter started its CLI for a browse firing")
	assert.Equal(t, [][]string{{"accounts", "--json"}}, dandelionCLI.ArgLists(t),
		"dandelion only loaded its accounts list and never started a route probe")
	assert.NoDirExists(t, filepath.Join(dir, "ux"), "an adapter that refuses writes nothing")
}
