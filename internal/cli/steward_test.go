package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/testutil"
)

// stewardDoctorTable is the smallest [steward] table that turns the steward
// on: a serve command, one flows file and one path that counts as
// user-facing. Like a rules file, a flows file is named relative to the
// config file's own directory, so one in the repository's docs/ is
// "../docs/flows.md".
const stewardDoctorTable = `[steward]
enabled = true
serve_command = "bin/serve"
flows = ["../docs/flows.md"]
ui_paths = ["web/*"]
`

// stewardInstallCommand is the command the Chromium row must print for the
// pinned browser server, word for word: it is what a person pastes.
const stewardInstallCommand = "npx -y @playwright/mcp@0.0.84 install-browser chrome-for-testing"

// stewardDryRunFixture is what the pinned server's installer printed for
// `install-browser chrome-for-testing --dry-run` (testdata/browser/README.md).
// Its install locations are under stewardDryRunCache.
const (
	stewardDryRunFixture = "../../testdata/browser/install-dry-run.txt"
	stewardDryRunCache   = "/home/user/.cache/ms-playwright"
	stewardChromiumDir   = "chromium-1252"
	stewardChromiumBuild = "Chrome for Testing 157.0.8103.15 (playwright chromium v1252)"
)

// stewardNpx is a fake npx whose only skill is the installer's dry run. It
// answers with the recorded output, pointed at a browser cache the test
// owns, so no test reaches the network or the machine's own cache.
type stewardNpx struct {
	*testutil.Shim
	// Cache is the browser cache the installer names.
	Cache string
}

// stewardNpxShim puts the fake npx first on PATH. The Chromium it names is
// installed (the directory and Playwright's completion marker exist) until
// a test removes it.
func stewardNpxShim(t *testing.T) *stewardNpx {
	t.Helper()
	shim := testutil.FakeBin(t, "npx", `case "$*" in
  *"install-browser chrome-for-testing --dry-run")
    if [ -f "$SC_FAKEBIN_DIR/dry-run.fail" ]; then
      echo "npm error code ENOTFOUND: could not reach the registry" >&2
      exit 1
    fi
    cat "$SC_FAKEBIN_DIR/dry-run.txt"
    exit 0 ;;
esac
echo "fake npx: unexpected arguments: $*" >&2
exit 2`)
	n := &stewardNpx{Shim: shim, Cache: t.TempDir()}
	recorded, err := os.ReadFile(stewardDryRunFixture)
	require.NoError(t, err)
	require.Contains(t, string(recorded), stewardChromiumBuild+"\n  Install location:    "+stewardDryRunCache+"/"+stewardChromiumDir+"\n",
		"the fixture is the installer's own output")
	n.answer(t, strings.ReplaceAll(string(recorded), stewardDryRunCache, n.Cache))
	require.NoError(t, os.MkdirAll(n.chromium(), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(n.chromium(), doctorStewardInstalledMarker), nil, 0o600))
	return n
}

// chromium is the directory the installer says the server's Chromium
// belongs in.
func (n *stewardNpx) chromium() string { return filepath.Join(n.Cache, stewardChromiumDir) }

// answer replaces what the dry run prints.
func (n *stewardNpx) answer(t *testing.T, out string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(n.Dir, "dry-run.txt"), []byte(out), 0o600))
}

// fail makes the dry run exit 1, as npx does when it cannot fetch the
// package.
func (n *stewardNpx) fail(t *testing.T) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(n.Dir, "dry-run.fail"), nil, 0o600))
}

// stewardDoctorRepo is an isolated machine with a Claude cartridge and a
// repository whose config file is table. docs/flows.md exists.
func stewardDoctorRepo(t *testing.T, table string) string {
	t.Helper()
	doctorEnv(t)
	doctorAddCartridge(t, "claude", "fable")
	repo := doctorRepoDir(t, true, true)
	configWriteFile(t, filepath.Join(repo, "docs", "flows.md"), "# Flows\n\n1. Open the home page.\n")
	configWriteFile(t, config.RepoConfigPath(repo), table)
	return repo
}

// stewardRows maps the steward rows by name and returns their names in the
// order sc doctor prints them.
func stewardRows(t *testing.T, checks []DoctorCheck) (map[string]DoctorCheck, []string) {
	t.Helper()
	rows := map[string]DoctorCheck{}
	var names []string
	for _, c := range checks {
		require.True(t, strings.HasPrefix(c.Name, "steward:"), "%s is not a steward row", c.Name)
		rows[c.Name] = c
		names = append(names, c.Name)
	}
	return rows, names
}

// stewardDryRunArgs is the one call the Chromium row makes.
var stewardDryRunArgs = [][]string{{"-y", "@playwright/mcp@0.0.84", "install-browser", "chrome-for-testing", "--dry-run"}}

// TestStewardDoctorRows pins what sc doctor says about the UX steward: no
// rows while it is off, and while it is on one row each for the serve
// command, the flows files, the principles files when there are any, the
// browser server's launcher, the Chromium that server runs, and the
// cartridge the steward fires on. Each failing row names its fix; the
// Chromium row names the exact command that installs the build.
func TestStewardDoctorRows(t *testing.T) {
	ctx := context.Background()

	t.Run("no rows while the steward is off, and nothing is probed", func(t *testing.T) {
		// Everything but the switch is set, and a flows file is missing: a
		// steward that is off is not in use, so none of it is doctor's
		// business.
		repo := stewardDoctorRepo(t, strings.Replace(stewardDoctorTable, "enabled = true", "enabled = false", 1)+
			`principles = ["../docs/missing.md"]`+"\n")
		npx := stewardNpxShim(t)

		require.Empty(t, doctorSteward(ctx, repo))
		for _, c := range RunDoctor(ctx, repo).Checks {
			require.False(t, strings.HasPrefix(c.Name, "steward:"), "%s appeared with the steward off", c.Name)
		}
		require.Empty(t, npx.ArgLists(t), "the browser server is not asked about a browser nobody will use")
	})

	t.Run("every row passes", func(t *testing.T) {
		repo := stewardDoctorRepo(t, stewardDoctorTable)
		npx := stewardNpxShim(t)

		rows, names := stewardRows(t, doctorSteward(ctx, repo))
		require.Equal(t, []string{"steward:serve", "steward:flows", "steward:browser", "steward:chromium", "steward:cartridge"}, names,
			"no principles row without principles files")
		for _, name := range names {
			assert.Equal(t, DoctorPass, rows[name].Status, "%s: %s", name, rows[name].Detail)
			assert.Empty(t, rows[name].Hint, name)
		}
		assert.Equal(t, "bin/serve (ready when / answers 2xx, within 10m)", rows["steward:serve"].Detail)
		assert.Equal(t, "1 readable: "+filepath.Join(repo, "docs", "flows.md"), rows["steward:flows"].Detail)
		assert.Equal(t, stewardInstallCommand[:len("npx -y @playwright/mcp@0.0.84")]+" ("+npx.Path+")", rows["steward:browser"].Detail)
		assert.Equal(t, stewardChromiumBuild+" in "+npx.chromium(), rows["steward:chromium"].Detail)
		assert.Equal(t, "claude can be given a browser (native)", rows["steward:cartridge"].Detail)
		require.Equal(t, stewardDryRunArgs, npx.ArgLists(t), "one dry run, which installs nothing")
	})

	t.Run("the rows as sc doctor prints them", func(t *testing.T) {
		repo := stewardDoctorRepo(t, stewardDoctorTable+`principles = ["../docs/principles.md"]`+"\n")
		configWriteFile(t, filepath.Join(repo, "docs", "principles.md"), "Never hide the price.\n")
		git := doctorGitShim(t, "2.55.0", "")
		bd := testutil.FakeBD(t, testutil.BDSamplesDir(t))
		gh := doctorGHShim(t, true)
		claude := doctorClaudeShim(t)
		npx := stewardNpxShim(t)

		stdout, stderr, code := doctorRun(t, "--repo", repo)
		require.Equal(t, 0, code, stdout+stderr)
		require.Empty(t, stderr)
		out := strings.ReplaceAll(stdout, npx.Cache, "/cache/ms-playwright")
		rootGolden(t, "doctor-steward", doctorNormalise(out, repo, git, bd, gh, claude, npx.Shim))
	})

	t.Run("a flows or principles file that cannot be read", func(t *testing.T) {
		repo := stewardDoctorRepo(t, strings.Replace(stewardDoctorTable,
			`flows = ["../docs/flows.md"]`, `flows = ["../docs/flows.md", "../docs/sign-in.md", "../docs/gone.md"]`, 1)+
			`principles = ["../docs/principles.md"]`+"\n")
		// One flows file is missing and one is not text; the principles
		// file is over the limit.
		configWriteFile(t, filepath.Join(repo, "docs", "sign-in.md"), "sign in\x00")
		configWriteFile(t, filepath.Join(repo, "docs", "principles.md"), strings.Repeat("a", config.MaxPromptFileSize+1))
		stewardNpxShim(t)

		rows, names := stewardRows(t, doctorSteward(ctx, repo))
		require.Equal(t, []string{"steward:serve", "steward:flows", "steward:principles", "steward:browser", "steward:chromium", "steward:cartridge"}, names)

		flows := rows["steward:flows"]
		assert.Equal(t, DoctorFail, flows.Status)
		assert.Equal(t, "2 of 3 cannot be given to the steward: "+filepath.Join(repo, "docs", "sign-in.md")+": contains NUL bytes; not a text file", flows.Detail,
			"the count, and the first problem with the file it is about")
		assert.Equal(t, doctorHintStewardFile, flows.Hint)

		principles := rows["steward:principles"]
		assert.Equal(t, DoctorFail, principles.Status)
		assert.Contains(t, principles.Detail, "1 of 1 cannot be given to the steward: "+filepath.Join(repo, "docs", "principles.md"))
		assert.Contains(t, principles.Detail, "exceeds the 64 KiB limit")
		assert.Equal(t, doctorHintStewardFile, principles.Hint)

		// The other rows are not hidden by these two.
		assert.Equal(t, DoctorPass, rows["steward:chromium"].Status)
		assert.Equal(t, DoctorPass, rows["steward:cartridge"].Status)
	})

	t.Run("the browser server's launcher is not on PATH", func(t *testing.T) {
		// No npx at all: doctorEnv's PATH holds only the coreutils.
		repo := stewardDoctorRepo(t, stewardDoctorTable)

		rows, names := stewardRows(t, doctorSteward(ctx, repo))
		require.Equal(t, []string{"steward:serve", "steward:flows", "steward:browser", "steward:cartridge"}, names,
			"a server that cannot be started cannot be asked for its Chromium, so that row is left out")
		browser := rows["steward:browser"]
		assert.Equal(t, DoctorFail, browser.Status)
		assert.Equal(t, `"npx" not found on PATH`, browser.Detail)
		assert.Equal(t, doctorHintStewardBrowser, browser.Hint)
		assert.Contains(t, browser.Hint, "steward.browser_command")
	})

	t.Run("only the first word of browser_command is looked up", func(t *testing.T) {
		repo := stewardDoctorRepo(t, stewardDoctorTable+`browser_command = ["sc-no-such-browser-server", "--flag"]`+"\n")
		stewardNpxShim(t)

		rows, _ := stewardRows(t, doctorSteward(ctx, repo))
		assert.Equal(t, DoctorFail, rows["steward:browser"].Status)
		assert.Equal(t, `"sc-no-such-browser-server" not found on PATH`, rows["steward:browser"].Detail)
	})

	t.Run("the server's Chromium is not installed", func(t *testing.T) {
		repo := stewardDoctorRepo(t, stewardDoctorTable)
		npx := stewardNpxShim(t)
		require.NoError(t, os.RemoveAll(npx.chromium()))

		rows, names := stewardRows(t, doctorSteward(ctx, repo))
		require.Equal(t, []string{"steward:serve", "steward:flows", "steward:browser", "steward:chromium", "steward:cartridge"}, names)
		chromium := rows["steward:chromium"]
		assert.Equal(t, DoctorFail, chromium.Status)
		assert.Equal(t, "the browser server's Chromium is not installed: "+stewardChromiumBuild+" belongs in "+npx.chromium(), chromium.Detail)
		assert.Equal(t, "install it with: "+stewardInstallCommand, chromium.Hint,
			"the exact command, ready to paste")
		require.Equal(t, stewardDryRunArgs, npx.ArgLists(t), "doctor asks; it never installs")
		assert.NoDirExists(t, npx.chromium())

		// A download that was cut short left the directory and no marker:
		// that build is not usable either.
		require.NoError(t, os.MkdirAll(filepath.Join(npx.chromium(), "chrome-linux64"), 0o755))
		rows, _ = stewardRows(t, doctorSteward(ctx, repo))
		assert.Equal(t, DoctorFail, rows["steward:chromium"].Status)
		assert.Equal(t, "install it with: "+stewardInstallCommand, rows["steward:chromium"].Hint)

		// And the whole command: the row is in the text, the exit is 1.
		stdout, _, code := doctorRun(t, "--repo", repo)
		assert.Equal(t, 1, code)
		assert.Contains(t, stdout, "FAIL  steward:chromium")
		assert.Contains(t, stdout, "hint: install it with: "+stewardInstallCommand+"\n")

		stdout, _, code = doctorRun(t, "--repo", repo, "--json")
		assert.Equal(t, 1, code)
		var report DoctorReport
		require.NoError(t, json.Unmarshal([]byte(stdout), &report))
		require.NotNil(t, report.Check("steward:chromium"))
		assert.Equal(t, DoctorFail, report.Check("steward:chromium").Status)
		assert.False(t, report.OK)
	})

	t.Run("the install command follows browser_command", func(t *testing.T) {
		repo := stewardDoctorRepo(t, stewardDoctorTable+`browser_command = ["npx", "-y", "@playwright/mcp@0.0.83"]`+"\n")
		npx := stewardNpxShim(t)
		require.NoError(t, os.RemoveAll(npx.chromium()))

		rows, _ := stewardRows(t, doctorSteward(ctx, repo))
		assert.Equal(t, "install it with: npx -y @playwright/mcp@0.0.83 install-browser chrome-for-testing", rows["steward:chromium"].Hint)
		require.Equal(t, [][]string{{"-y", "@playwright/mcp@0.0.83", "install-browser", "chrome-for-testing", "--dry-run"}}, npx.ArgLists(t))
	})

	t.Run("the server cannot say which Chromium it needs", func(t *testing.T) {
		repo := stewardDoctorRepo(t, stewardDoctorTable)
		npx := stewardNpxShim(t)

		// The installer answered with something else entirely.
		npx.answer(t, "Usage: playwright-mcp [options]\n")
		rows, _ := stewardRows(t, doctorSteward(ctx, repo))
		chromium := rows["steward:chromium"]
		assert.Equal(t, DoctorWarn, chromium.Status, "not knowing is a warning: the build may well be there")
		assert.Equal(t, "could not ask the browser server which Chromium it needs: its answer named no Chromium", chromium.Detail)
		assert.Contains(t, chromium.Hint, "this installs it: "+stewardInstallCommand)

		// Only the headless shell is named: that is not the build the
		// server launches, so it does not count as an answer.
		npx.answer(t, "Chrome Headless Shell 157.0.8103.15 (playwright chromium-headless-shell v1252)\n  Install location:    "+npx.chromium()+"\n")
		rows, _ = stewardRows(t, doctorSteward(ctx, repo))
		assert.Equal(t, DoctorWarn, rows["steward:chromium"].Status)

		// npx could not fetch the package.
		npx.fail(t)
		rows, _ = stewardRows(t, doctorSteward(ctx, repo))
		chromium = rows["steward:chromium"]
		assert.Equal(t, DoctorWarn, chromium.Status)
		assert.Contains(t, chromium.Detail, "could not ask the browser server which Chromium it needs: ")
		assert.Contains(t, chromium.Hint, stewardInstallCommand)
	})

	t.Run("a browser named with --executable-path", func(t *testing.T) {
		chrome := filepath.Join(t.TempDir(), "chrome")
		table := stewardDoctorTable + `browser_command = ["npx", "-y", "@playwright/mcp@0.0.84", "--executable-path", "` + chrome + `"]` + "\n"
		repo := stewardDoctorRepo(t, table)
		npx := stewardNpxShim(t)
		// The server's own build is absent, and it does not matter.
		require.NoError(t, os.RemoveAll(npx.chromium()))

		rows, _ := stewardRows(t, doctorSteward(ctx, repo))
		chromium := rows["steward:chromium"]
		assert.Equal(t, DoctorFail, chromium.Status)
		assert.Equal(t, "steward.browser_command names a browser that is not there: "+chrome, chromium.Detail)
		assert.Contains(t, chromium.Hint, "--executable-path")

		require.NoError(t, os.WriteFile(chrome, []byte("#!/bin/sh\n"), 0o700))
		rows, _ = stewardRows(t, doctorSteward(ctx, repo))
		chromium = rows["steward:chromium"]
		assert.Equal(t, DoctorPass, chromium.Status)
		assert.Equal(t, chrome+" (named by --executable-path in steward.browser_command)", chromium.Detail)
		require.Empty(t, npx.ArgLists(t), "the installer is not asked about a build the server will not use")
	})

	t.Run("the steward's cartridge cannot be given a browser", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			setup func(t *testing.T) string
		}{
			{"its own override", func(t *testing.T) string {
				repo := stewardDoctorRepo(t, stewardDoctorTable+"\n[roles.steward]\ncartridge = \"cursor\"\n")
				doctorAddCartridge(t, "cursor", "")
				return repo
			}},
			{"the active cartridge, with no override", func(t *testing.T) string {
				doctorEnv(t)
				doctorAddCartridge(t, "cursor", "")
				repo := doctorRepoDir(t, true, true)
				configWriteFile(t, filepath.Join(repo, "docs", "flows.md"), "# Flows\n")
				configWriteFile(t, config.RepoConfigPath(repo), stewardDoctorTable)
				return repo
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				repo := tc.setup(t)
				stewardNpxShim(t)

				rows, _ := stewardRows(t, doctorSteward(ctx, repo))
				row := rows["steward:cartridge"]
				assert.Equal(t, DoctorFail, row.Status)
				assert.Equal(t, "cursor cannot be given a browser, and the steward looks at the app through one", row.Detail)
				assert.Equal(t, stewardFix, row.Hint, "the same fix the refused run prints")
			})
		}
	})

	t.Run("a steward table that does not load is the config row's to report", func(t *testing.T) {
		// Turned on with no serve command: the configuration is refused
		// when it is loaded, so there is no steward to describe.
		repo := stewardDoctorRepo(t, "[steward]\nenabled = true\nflows = [\"../docs/flows.md\"]\nui_paths = [\"web/*\"]\n")
		npx := stewardNpxShim(t)

		require.Empty(t, doctorSteward(ctx, repo))
		report := RunDoctor(ctx, repo)
		row := report.Check("config")
		require.NotNil(t, row, "the configuration's own row says what is missing")
		assert.Equal(t, DoctorFail, row.Status)
		assert.Contains(t, row.Detail, config.RepoConfigPath(repo))
		assert.Contains(t, row.Detail, "steward.serve_command: "+config.ErrStewardNeedsServeCommand.Error())
		assert.False(t, report.OK)
		require.Empty(t, npx.ArgLists(t))
	})
}

// TestStewardRunRefusedWithoutABrowser is the refusal at the start of a
// run: with the steward on, a run whose steward could never look at the app
// does not start. The message names the cartridge and the fix, and nothing
// is built, locked or written first.
func TestStewardRunRefusedWithoutABrowser(t *testing.T) {
	load := func(t *testing.T, repo string) *config.Effective {
		t.Helper()
		eff, err := config.Load(repo)
		require.NoError(t, err)
		return eff
	}

	t.Run("off: nothing is checked", func(t *testing.T) {
		// A cartridge with no browser and a flows file that is gone: with
		// the steward off, neither stops a run.
		doctorEnv(t)
		doctorAddCartridge(t, "cursor", "")
		repo := doctorRepoDir(t, true, true)
		configWriteFile(t, config.RepoConfigPath(repo),
			strings.Replace(stewardDoctorTable, "enabled = true", "enabled = false", 1))
		require.NoError(t, stewardPreflight(load(t, repo)))
		require.NoError(t, stewardPreflight(nil))
	})

	t.Run("on Claude Code with readable files: the run may start", func(t *testing.T) {
		repo := stewardDoctorRepo(t, stewardDoctorTable)
		require.NoError(t, stewardPreflight(load(t, repo)))
	})

	t.Run("a cartridge that cannot browse is named, with the fix", func(t *testing.T) {
		repo := stewardDoctorRepo(t, stewardDoctorTable+"\n[roles.steward]\ncartridge = \"cursor\"\n")
		doctorAddCartridge(t, "cursor", "")

		err := stewardPreflight(load(t, repo))
		var refused *StewardCartridgeError
		require.ErrorAs(t, err, &refused)
		assert.Equal(t, "cursor", refused.Cartridge)
		require.ErrorIs(t, err, cartridge.ErrBrowseUnsupported, "the adapter's own refusal is kept")
		assert.Equal(t, `the UX steward is enabled, but its cartridge "cursor" cannot be given a browser: `+stewardFix, err.Error())
		for _, part := range []string{`[roles.steward] cartridge = "claude"`, `"dandelion"`, "steward.enabled = false"} {
			assert.Contains(t, err.Error(), part)
		}
		assert.Equal(t, "steward", startupClassOf(err).name)
	})

	t.Run("a flows file that is gone is named", func(t *testing.T) {
		repo := stewardDoctorRepo(t, stewardDoctorTable)
		require.NoError(t, os.Remove(filepath.Join(repo, "docs", "flows.md")))

		err := stewardPreflight(load(t, repo))
		var file *config.StewardFileError
		require.ErrorAs(t, err, &file)
		assert.Equal(t, config.KeyStewardFlows, file.Key)
		assert.Equal(t, filepath.Join(repo, "docs", "flows.md"), file.File)
		assert.Contains(t, err.Error(), "steward.flows: "+filepath.Join(repo, "docs", "flows.md"))
		require.ErrorIs(t, err, os.ErrNotExist)

		class := startupClassOf(err)
		assert.Equal(t, "steward", class.name)
		step, ok := class.step(err)
		require.True(t, ok)
		assert.Equal(t, doctorHintStewardFile, step.Fix, "a file problem is fixed in the file list, not by changing cartridge")
	})

	t.Run("sc refuses to start, and builds nothing", func(t *testing.T) {
		env := runFireSetup(t, false)
		stewardNpxShim(t)
		// The steward is put on Cursor, which sc cannot hand a browser;
		// everything else stays on the mock.
		doctorAddCartridge(t, "cursor", "")
		env.Repo.WriteFile(t, "docs/flows.md", "# Flows\n")
		configWriteFile(t, config.RepoConfigPath(env.Repo.Dir), stewardDoctorTable+"\n[roles.steward]\ncartridge = \"cursor\"\n")
		env.Repo.Commit(t, "turn the UX steward on")

		stdout, stderr, code := runFireExec(t, env.Repo.Dir, "-m", runFireBrief,
			"--headless", "--cartridge", "mock")
		require.Equal(t, 1, code, "stdout:\n%s\nstderr:\n%s", stdout, stderr)
		assert.Empty(t, stdout)
		assert.Contains(t, stderr, "sc could not start a run in "+env.Repo.Dir+
			`: the UX steward is enabled, but its cartridge "cursor" cannot be given a browser: `+stewardFix)
		assert.Contains(t, stderr, "Fix it in this order:")
		assert.Contains(t, stderr, "steward:cartridge: cursor cannot be given a browser, and the steward looks at the app through one")
		assert.Contains(t, stderr, "Then check everything at once with: sc doctor")
		assert.NoDirExists(t, filepath.Join(config.StateDir(env.Repo.Dir), "runs"),
			"a refused run leaves no run directory behind")

		// The same repository with the steward on a cartridge that can
		// browse starts a run like any other. Nothing fires the steward
		// yet, so the run is the one it was before the steward existed.
		configWriteFile(t, config.RepoConfigPath(env.Repo.Dir), stewardDoctorTable)
		env.Repo.Commit(t, "put the steward on the active cartridge")
		stdout, stderr, code = runFireExec(t, env.Repo.Dir, "-m", runFireBrief,
			"--headless", "--cartridge", "mock")
		require.Equal(t, 0, code, "stdout:\n%s\nstderr:\n%s", stdout, stderr)
		assert.NotContains(t, stdout, "steward", "no steward agent is fired in this phase")
		assert.DirExists(t, filepath.Join(config.StateDir(env.Repo.Dir), "runs"))
	})
}
