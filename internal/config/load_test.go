package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/domain"
)

// configTestEnv points XDG_CONFIG_HOME, XDG_STATE_HOME and HOME at fresh
// temp dirs so nothing touches the real home, and returns a fake repo root
// (a directory with a .git entry) plus the two config paths.
func configTestEnv(t *testing.T) (repoRoot, globalPath, repoPath string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "cfg"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	repoRoot = filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.MkdirAll(filepath.Join(repoRoot, ".git"), 0o755))
	return repoRoot, GlobalPath(), RepoConfigPath(repoRoot)
}

// configWrite writes raw TOML at path, creating directories.
func configWrite(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

const configGlobalTOML = `
schema_version = 1
active_cartridge = "claude"
ammo = 8
safety = false
vibes = ["global-vibes.md"]
rules = ["/abs/rules.md"]
exclude = ["secrets/*.key"]
check_command = "make check"
idle_replan_interval = "5m"
signals_command = "sentry-cli issues list"
signals_interval = "15m"
gate_poll_interval = "30s"
pr_poll_interval = "45s"
graph_poll_interval = "3s"
max_diff_bytes = 4096
re_review_threshold = 0.5
max_beads_per_plan = 6
po_planners = 2
nice = 12
research = false
auto_merge = false
auto_merge_checks = ["test", " "]
auto_merge_spacing = "15m"
conventional_pr_titles = true

[limits]
max_review_rounds = 4
max_pushback_rounds = 1
max_conflict_rounds = 2
agent_timeout = "20m"
max_agent_timeout = "12h"
check_timeout = "40m"
signals_timeout = "2m"
max_tokens = 1000
max_cost_usd = 2.5
max_plan_rejections = 3
max_plan_failures = 7

[steward]
enabled = false
serve_command = "make serve"
ready_path = "/healthz"
serve_timeout = "3m"
flows = ["global-flows.md"]
principles = ["/abs/principles.md"]
ui_paths = ["web/**"]
viewports = ["1440x900"]
audit_every = 5
audit_min_interval = "1h"
max_beads_per_audit = 2
audit_timeout = "30m"
plan_review = false
max_plan_revisions = 2
visual_review = false
visual_timeout = "10m"
max_servers = 1
browser_command = ["playwright-mcp"]

[cartridges.claude]
model = "fable"
command = "/opt/claude"
args = ["--verbose"]
env = { FOO = "bar" }

[roles.tester]
cartridge = "claude"

[roles.po]
model = "claude-opus-5-5"
`

const configRepoTOML = `
ammo = 12
safety = true
vibes = ["repo-vibes.md", "global-vibes.md"]
rules = ["docs/rules.md"]
exclude = ["private/**", "secrets/*.key"]
check_command = "go test ./..."
idle_replan_interval = "1h"
signals_command = "./scripts/signals.sh"
signals_interval = "45m"
gate_poll_interval = "2m"
pr_poll_interval = "3m"
graph_poll_interval = "5s"
max_diff_bytes = 8192
re_review_threshold = 0.25
max_beads_per_plan = 4
po_planners = 3
nice = 5
auto_merge = true
auto_merge_checks = ["build", "test"]
auto_merge_spacing = "20m"
conventional_pr_titles = false

[limits]
max_review_rounds = 6
max_pushback_rounds = 3
max_conflict_rounds = 4
agent_timeout = "45m"
max_agent_timeout = "18h"
check_timeout = "90m"
signals_timeout = "3m"
max_tokens = 2000
max_cost_usd = 9
max_plan_rejections = 4
max_plan_failures = 9

[steward]
enabled = true
serve_command = "mix phx.server"
ready_path = "/"
serve_timeout = "5m"
flows = ["docs/flows.md"]
principles = ["docs/ux.md"]
ui_paths = ["lib/app_web/**", "assets/**", " "]
viewports = ["1280x800", "390x844", "1280x800"]
audit_every = 0
audit_min_interval = "4h"
max_beads_per_audit = 4
audit_timeout = "1h"
plan_review = true
max_plan_revisions = 0
visual_review = true
visual_timeout = "25m"
max_servers = 3
browser_command = ["npx", "-y", "@playwright/mcp@0.0.84"]

[roles.engineer]
cartridge = "claude"
`

func TestLoadDefaultsWhenNoFiles(t *testing.T) {
	repoRoot, globalPath, repoPath := configTestEnv(t)
	eff, err := Load(repoRoot)
	require.NoError(t, err)
	assert.Equal(t, Defaults(), eff.Config)
	assert.Equal(t, globalPath, eff.GlobalPath)
	assert.Equal(t, repoPath, eff.RepoPath)
	assert.Equal(t, repoRoot, eff.RepoRoot)
	assert.False(t, eff.GlobalExists)
	assert.False(t, eff.RepoExists)
	assert.Empty(t, eff.Warnings)
	for _, key := range scalarKeys {
		assert.Equal(t, SourceDefault, eff.Sources[key], key)
	}
	assert.Equal(t, SourceDefault, eff.Sources[KeyCartridges])
}

func TestLoadNoRepo(t *testing.T) {
	_, globalPath, _ := configTestEnv(t)
	configWrite(t, globalPath, "ammo = 5\n")
	eff, err := Load("")
	require.NoError(t, err)
	assert.Equal(t, 5, eff.Ammo)
	assert.Empty(t, eff.RepoRoot)
	assert.Empty(t, eff.RepoPath)
	assert.True(t, eff.GlobalExists)
}

func TestLoadFindsRepoRootFromSubdir(t *testing.T) {
	repoRoot, _, repoPath := configTestEnv(t)
	configWrite(t, repoPath, "ammo = 7\n")
	sub := filepath.Join(repoRoot, "a", "b")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	eff, err := Load(sub)
	require.NoError(t, err)
	assert.Equal(t, repoRoot, eff.RepoRoot)
	assert.Equal(t, 7, eff.Ammo)
	assert.Equal(t, SourceRepo, eff.Sources[KeyAmmo])
}

func TestLoadNonRepoPathUsedAsRoot(t *testing.T) {
	configTestEnv(t)
	dir := t.TempDir()
	if _, inRepo := FindRepoRoot(dir); inRepo {
		t.Skip("temp dir is inside a git repository")
	}
	configWrite(t, RepoConfigPath(dir), "ammo = 9\n")
	eff, err := Load(dir)
	require.NoError(t, err)
	assert.Equal(t, dir, eff.RepoRoot, "a path outside any repo is used as the root itself")
	assert.Equal(t, 9, eff.Ammo)
	assert.Equal(t, SourceRepo, eff.Sources[KeyAmmo])
}

func TestLoadGlobalOnly(t *testing.T) {
	repoRoot, globalPath, _ := configTestEnv(t)
	configWrite(t, globalPath, configGlobalTOML)
	eff, err := Load(repoRoot)
	require.NoError(t, err)

	assert.Equal(t, "claude", eff.ActiveCartridge)
	assert.Equal(t, Cartridge{Model: "fable", Command: "/opt/claude", Args: []string{"--verbose"}, Env: map[string]string{"FOO": "bar"}}, eff.Cartridges["claude"])
	assert.Equal(t, 8, eff.Ammo)
	assert.False(t, eff.Safety)
	assert.Equal(t, []string{filepath.Join(filepath.Dir(globalPath), "global-vibes.md")}, eff.Vibes)
	assert.Equal(t, []string{"/abs/rules.md"}, eff.Rules)
	assert.Equal(t, "make check", eff.CheckCommand)
	assert.Equal(t, 5*time.Minute, eff.IdleReplanInterval.Duration())
	assert.Equal(t, "sentry-cli issues list", eff.SignalsCommand)
	assert.Equal(t, 15*time.Minute, eff.SignalsInterval.Duration())
	assert.Equal(t, 30*time.Second, eff.GatePollInterval.Duration())
	assert.Equal(t, 45*time.Second, eff.PRPollInterval.Duration())
	assert.Equal(t, 3*time.Second, eff.GraphPollInterval.Duration())
	assert.Equal(t, 4096, eff.MaxDiffBytes)
	assert.InEpsilon(t, 0.5, eff.ReReviewThreshold, 1e-9)
	assert.Equal(t, 6, eff.MaxBeadsPerPlan)
	assert.Equal(t, 2, eff.POPlanners)
	assert.Equal(t, Limits{MaxReviewRounds: 4, MaxPushbackRounds: 1, MaxConflictRounds: 2, AgentTimeout: NewDuration(20 * time.Minute),
		MaxAgentTimeout: NewDuration(12 * time.Hour), CheckTimeout: NewDuration(40 * time.Minute), SignalsTimeout: NewDuration(2 * time.Minute), MaxTokens: 1000, MaxCostUSD: 2.5, MaxPlanRejections: 3, MaxPlanFailures: 7}, eff.Limits)
	assert.Equal(t, map[domain.Role]string{domain.RoleTester: "claude"}, eff.Roles)
	assert.Equal(t, Steward{
		Enabled: false, ServeCommand: "make serve", ReadyPath: "/healthz", ServeTimeout: NewDuration(3 * time.Minute),
		Flows:      []string{filepath.Join(filepath.Dir(globalPath), "global-flows.md")},
		Principles: []string{"/abs/principles.md"}, UIPaths: []string{"web/**"}, Viewports: []string{"1440x900"},
		AuditEvery: 5, AuditMinInterval: NewDuration(time.Hour), MaxBeadsPerAudit: 2, AuditTimeout: NewDuration(30 * time.Minute),
		PlanReview: false, MaxPlanRevisions: 2, VisualReview: false, VisualTimeout: NewDuration(10 * time.Minute),
		MaxServers: 1, BrowserCommand: []string{"playwright-mcp"},
	}, eff.Steward)

	for _, key := range scalarKeys {
		assert.Equal(t, SourceGlobal, eff.Sources[key], key)
	}
	assert.Equal(t, SourceGlobal, eff.Sources[KeyCartridges])
	assert.Equal(t, SourceGlobal, eff.Sources[KeyCartridges+".claude"])
	assert.Equal(t, SourceGlobal, eff.Sources[KeyRoles+".tester"])
	assert.True(t, eff.GlobalExists)
	assert.False(t, eff.RepoExists)
}

func TestLoadRepoOverridesGlobalForEveryKey(t *testing.T) {
	repoRoot, globalPath, repoPath := configTestEnv(t)
	configWrite(t, globalPath, configGlobalTOML)
	configWrite(t, repoPath, configRepoTOML)
	eff, err := Load(repoRoot)
	require.NoError(t, err)

	assert.Equal(t, 12, eff.Ammo)
	assert.True(t, eff.Safety)
	assert.Equal(t, "go test ./...", eff.CheckCommand)
	assert.Equal(t, time.Hour, eff.IdleReplanInterval.Duration())
	assert.Equal(t, "./scripts/signals.sh", eff.SignalsCommand, "the repo's signals command wins")
	assert.Equal(t, 45*time.Minute, eff.SignalsInterval.Duration())
	assert.Equal(t, 2*time.Minute, eff.GatePollInterval.Duration(), "the repo's gate poll interval wins")
	assert.Equal(t, 3*time.Minute, eff.PRPollInterval.Duration(), "the repo's pull request poll interval wins")
	assert.Equal(t, 5*time.Second, eff.GraphPollInterval.Duration(), "the repo's graph poll interval wins")
	assert.Equal(t, 8192, eff.MaxDiffBytes, "the repo's diff cap wins")
	assert.InEpsilon(t, 0.25, eff.ReReviewThreshold, 1e-9, "the repo's re-review threshold wins")
	assert.Equal(t, 3, eff.POPlanners)
	assert.Equal(t, SourceRepo, eff.Sources[KeyPOPlanners])
	assert.Equal(t, Limits{MaxReviewRounds: 6, MaxPushbackRounds: 3, MaxConflictRounds: 4, AgentTimeout: NewDuration(45 * time.Minute),
		MaxAgentTimeout: NewDuration(18 * time.Hour), CheckTimeout: NewDuration(90 * time.Minute), SignalsTimeout: NewDuration(3 * time.Minute), MaxTokens: 2000, MaxCostUSD: 9, MaxPlanRejections: 4, MaxPlanFailures: 9}, eff.Limits)
	// Lists union across layers, global first, deduplicated by absolute path.
	globalDir, repoDir := filepath.Dir(globalPath), filepath.Dir(repoPath)
	assert.Equal(t, []string{
		filepath.Join(globalDir, "global-vibes.md"),
		filepath.Join(repoDir, "repo-vibes.md"),
		filepath.Join(repoDir, "global-vibes.md"),
	}, eff.Vibes)
	assert.Equal(t, []string{"/abs/rules.md", filepath.Join(repoDir, "docs", "rules.md")}, eff.Rules)
	// exclude patterns are globs, so they union across layers as written,
	// deduplicated rather than resolved against the config file's directory.
	assert.Equal(t, []string{"secrets/*.key", "private/**"}, eff.Exclude)
	// The steward's lists are replaced by the higher layer, never unioned:
	// a repository's flows, globs, viewports and browser command are the
	// whole answer. Paths resolve against the repo file, globs stay as
	// written, and blanks and repeats are dropped.
	assert.Equal(t, Steward{
		Enabled: true, ServeCommand: "mix phx.server", ReadyPath: "/", ServeTimeout: NewDuration(5 * time.Minute),
		Flows:      []string{filepath.Join(repoDir, "docs", "flows.md")},
		Principles: []string{filepath.Join(repoDir, "docs", "ux.md")},
		UIPaths:    []string{"lib/app_web/**", "assets/**"}, Viewports: []string{"1280x800", "390x844"},
		AuditEvery: 0, AuditMinInterval: NewDuration(4 * time.Hour), MaxBeadsPerAudit: 4, AuditTimeout: NewDuration(time.Hour),
		PlanReview: true, MaxPlanRevisions: 0, VisualReview: true, VisualTimeout: NewDuration(25 * time.Minute),
		MaxServers: 3, BrowserCommand: []string{"npx", "-y", "@playwright/mcp@0.0.84"},
	}, eff.Steward)
	for _, key := range stewardKeys {
		assert.Equal(t, SourceRepo, eff.Sources[key], key)
	}
	// Cartridges stay global.
	assert.Equal(t, "claude", eff.ActiveCartridge)
	assert.Equal(t, "fable", eff.Cartridges["claude"].Model)
	// Roles merge per role.
	assert.Equal(t, map[domain.Role]string{domain.RoleTester: "claude", domain.RoleEngineer: "claude"}, eff.Roles)

	want := map[string]Source{
		KeyActiveCartridge: SourceGlobal, KeyCartridges: SourceGlobal,
		KeyAmmo: SourceRepo, KeySafety: SourceRepo, KeyVibes: SourceMerged, KeyRules: SourceMerged, KeyExclude: SourceMerged,
		KeyCheckCommand: SourceRepo, KeyIdleReplanInterval: SourceRepo, KeyGatePollInterval: SourceRepo,
		KeySignalsCommand: SourceRepo, KeySignalsInterval: SourceRepo, KeySignalsTimeout: SourceRepo,
		KeyPRPollInterval: SourceRepo, KeyGraphPollInterval: SourceRepo, KeyMaxDiffBytes: SourceRepo,
		KeyReReviewThreshold: SourceRepo,
		KeyMaxReviewRounds:   SourceRepo, KeyMaxPushbackRounds: SourceRepo, KeyMaxConflictRounds: SourceRepo,
		KeyAgentTimeout: SourceRepo,
		KeyMaxTokens:    SourceRepo, KeyMaxCostUSD: SourceRepo,
		KeyRoles + ".tester": SourceGlobal, KeyRoles + ".engineer": SourceRepo,
		KeyAutoMerge: SourceRepo, KeyAutoMergeChecks: SourceMerged, KeyAutoMergeSpacing: SourceRepo,
		KeyConventionalTitles: SourceRepo,
	}
	for key, src := range want {
		assert.Equal(t, src, eff.Sources[key], key)
	}
	assert.True(t, eff.RepoExists)

	// D-31: the repo turns auto-merge on over a global "off"; the required
	// checks union global-then-repo, blanks dropped, so a repository can
	// ask for more checks but never for fewer than the global file does.
	assert.True(t, eff.AutoMerge)
	assert.Equal(t, []string{"test", "build"}, eff.AutoMergeChecks)
	assert.Equal(t, 20*time.Minute, eff.AutoMergeSpacing.Duration())
	assert.False(t, eff.ConventionalPRTitles, "the repo's conventional_pr_titles wins")
	snap := eff.Snapshot()
	assert.True(t, snap.AutoMerge)
	assert.Equal(t, []string{"test", "build"}, snap.AutoMergeChecks)
	assert.Equal(t, 20*time.Minute, snap.AutoMergeSpacing)
}

// TestAutoMergeDefaultsAndSnapshot pins D-31's defaults: off, no named
// checks, ten minutes between merges, plain titles; a run that does not
// auto-merge freezes neither checks nor spacing into its snapshot.
func TestAutoMergeDefaultsAndSnapshot(t *testing.T) {
	d := Defaults()
	assert.False(t, d.AutoMerge)
	assert.Empty(t, d.AutoMergeChecks)
	assert.Equal(t, 10*time.Minute, d.AutoMergeSpacing.Duration())
	assert.False(t, d.ConventionalPRTitles)
	snap := d.Snapshot()
	assert.False(t, snap.AutoMerge)
	assert.Nil(t, snap.AutoMergeChecks)
	assert.Zero(t, snap.AutoMergeSpacing)

	d.AutoMerge, d.ConventionalPRTitles = true, true
	snap = d.Snapshot()
	assert.True(t, snap.AutoMerge)
	assert.True(t, snap.ConventionalPRTitles)
	assert.Equal(t, DefaultAutoMergeSpacing, snap.AutoMergeSpacing)
}

func TestLoadRepoOnlyKeepsDefaultsForUnsetKeys(t *testing.T) {
	repoRoot, _, repoPath := configTestEnv(t)
	configWrite(t, repoPath, "safety = false\n[limits]\nmax_tokens = 5\n")
	eff, err := Load(repoRoot)
	require.NoError(t, err)
	assert.False(t, eff.Safety)
	assert.Equal(t, SourceRepo, eff.Sources[KeySafety])
	assert.Equal(t, SourceRepo, eff.Sources[KeyMaxTokens])
	assert.Equal(t, DefaultAmmo, eff.Ammo)
	assert.Equal(t, SourceDefault, eff.Sources[KeyAmmo])
	assert.Equal(t, SourceDefault, eff.Sources[KeyMaxReviewRounds])
	assert.Equal(t, DefaultMaxReviewRounds, eff.Limits.MaxReviewRounds)
}

func TestLoadRepoCartridgesAreIgnoredWithWarning(t *testing.T) {
	repoRoot, globalPath, repoPath := configTestEnv(t)
	configWrite(t, globalPath, "active_cartridge = \"claude\"\n[cartridges.claude]\nmodel = \"fable\"\n")
	configWrite(t, repoPath, "active_cartridge = \"claude\"\n[cartridges.claude]\nmodel = \"other\"\n")
	eff, err := Load(repoRoot)
	require.NoError(t, err)
	assert.Equal(t, "fable", eff.Cartridges["claude"].Model)
	assert.Equal(t, SourceGlobal, eff.Sources[KeyActiveCartridge])
	require.Len(t, eff.Warnings, 1)
	assert.Contains(t, eff.Warnings[0], repoPath)
	assert.Contains(t, eff.Warnings[0], "global config")
}

func TestLoadApplyFlags(t *testing.T) {
	repoRoot, globalPath, _ := configTestEnv(t)
	configWrite(t, globalPath, configGlobalTOML)
	eff, err := Load(repoRoot)
	require.NoError(t, err)

	ammo, safety, cart := 4, true, "claude"
	require.NoError(t, eff.Apply(Overrides{Ammo: &ammo, Safety: &safety, Cartridge: &cart}))
	assert.Equal(t, 4, eff.Ammo)
	assert.True(t, eff.Safety)
	assert.Equal(t, "claude", eff.ActiveCartridge)
	assert.Equal(t, SourceFlag, eff.Sources[KeyAmmo])
	assert.Equal(t, SourceFlag, eff.Sources[KeySafety])
	assert.Equal(t, SourceFlag, eff.Sources[KeyActiveCartridge])
	assert.Equal(t, SourceGlobal, eff.Sources[KeyCheckCommand], "untouched keys keep their source")

	require.NoError(t, eff.Apply(Overrides{}), "empty overrides are a no-op")
	assert.Equal(t, 4, eff.Ammo)

	low := 2
	assert.ErrorIs(t, eff.Apply(Overrides{Ammo: &low}), ErrAmmoTooLow)
	animus := "codex-animus"
	assert.EqualError(t, eff.Apply(Overrides{Cartridge: &animus}), `cartridge "codex-animus" is not supported yet (only "claude", "cursor", "dandelion", "agy", "codex", "kimi", "grok", "junie", "hermes", "kilo" for now)`)

	fresh, err := load(filepath.Join(t.TempDir(), "none.toml"), "")
	require.NoError(t, err)
	assert.EqualError(t, fresh.Apply(Overrides{Cartridge: &cart}), `cartridge "claude" is not configured; add it with: sc cartridge --add claude`)

	// D-31: --auto-merge is an override like --safety, and the pair is
	// judged after both flags are applied, whichever of them came from
	// the command line.
	on, off := true, false
	am, err := load(filepath.Join(t.TempDir(), "none.toml"), "")
	require.NoError(t, err)
	assert.ErrorIs(t, am.Apply(Overrides{AutoMerge: &on}), ErrAutoMergeNeedsChecks, "--auto-merge with no auto_merge_checks")
	am.AutoMergeChecks = []string{"test"}
	require.NoError(t, am.Apply(Overrides{AutoMerge: &on}))
	assert.True(t, am.AutoMerge)
	assert.Equal(t, SourceFlag, am.Sources[KeyAutoMerge])
	assert.ErrorIs(t, am.Apply(Overrides{Safety: &off}), ErrAutoMergeNeedsSafety, "--safety off under an auto_merge that is on")
	noSafety, err := load(filepath.Join(t.TempDir(), "none.toml"), "")
	require.NoError(t, err)
	noSafety.AutoMergeChecks = []string{"test"}
	assert.ErrorIs(t, noSafety.Apply(Overrides{Safety: &off, AutoMerge: &on}), ErrAutoMergeNeedsSafety)
	require.NoError(t, noSafety.Apply(Overrides{Safety: &off, AutoMerge: &off}), "--auto-merge=false lets --safety off through")
}

func TestLoadMalformedTOMLReportsLine(t *testing.T) {
	repoRoot, globalPath, repoPath := configTestEnv(t)
	configWrite(t, globalPath, "ammo = 10\n\nsafety = tru\n")
	_, err := Load(repoRoot)
	var pe *ParseError
	require.ErrorAs(t, err, &pe)
	assert.Equal(t, globalPath, pe.Path)
	assert.Equal(t, 3, pe.Line)
	assert.Equal(t, 10, pe.Column)
	assert.Equal(t, globalPath+`:3:10: expected keyword "true"`, err.Error())

	configWrite(t, globalPath, "ammo = 10\n")
	configWrite(t, repoPath, "[limits]\nmax_review_rounds = \"five\"\n")
	_, err = Load(repoRoot)
	require.ErrorAs(t, err, &pe)
	assert.Equal(t, repoPath, pe.Path)
	assert.Equal(t, 2, pe.Line)
	assert.Contains(t, pe.Msg, "limits.max_review_rounds")
	assert.Contains(t, pe.Msg, "cannot decode TOML string")
}

func TestLoadUnknownKeyIsAnError(t *testing.T) {
	repoRoot, globalPath, _ := configTestEnv(t)
	configWrite(t, globalPath, "ammo = 10\namo = 12\n")
	_, err := Load(repoRoot)
	var pe *ParseError
	require.ErrorAs(t, err, &pe)
	assert.Equal(t, 2, pe.Line)
	assert.Equal(t, `unknown key "amo"`, pe.Msg)

	configWrite(t, globalPath, "[limits]\nfoo = 1\nbar = 2\n")
	_, err = Load(repoRoot)
	require.ErrorAs(t, err, &pe)
	assert.Equal(t, `unknown key "limits.foo" (and 1 more)`, pe.Msg)
}

func TestLoadDurationMustBeString(t *testing.T) {
	repoRoot, globalPath, _ := configTestEnv(t)
	configWrite(t, globalPath, "ammo = 10\nidle_replan_interval = 10\n")
	_, err := Load(repoRoot)
	var pe *ParseError
	require.ErrorAs(t, err, &pe)
	assert.Contains(t, pe.Msg, `invalid duration "10"`, "a bare integer is not read as nanoseconds")
	// P1-13: go-toml hands Duration.UnmarshalText the raw text of a
	// non-string value from a place with no position, so the loader looks
	// the key up itself and the message still names line and column.
	assert.Equal(t, globalPath+`:2:24: idle_replan_interval: invalid duration "10" (use a Go duration such as "10m" or "1h30m")`, err.Error())

	configWrite(t, globalPath, "idle_replan_interval = \"soon\"\n")
	_, err = Load(repoRoot)
	require.ErrorAs(t, err, &pe)
	assert.Contains(t, pe.Msg, `invalid duration "soon"`)
	assert.Equal(t, globalPath+`:1:24: idle_replan_interval: invalid duration "soon" (use a Go duration such as "10m" or "1h30m")`, err.Error())
}

// TestLoadMalformedDurationReportsPosition covers P1-13 for every duration
// key and every TOML type that is not a string: the error names the file,
// the line, the column and the key.
func TestLoadMalformedDurationReportsPosition(t *testing.T) {
	// One case per duration key in the schema; durationKeysOfFile below
	// fails the test if a key is added to File and forgotten here.
	keys := []string{
		KeyIdleReplanInterval, KeyGatePollInterval, KeyPRPollInterval, KeyGraphPollInterval, KeyAgentTimeout, KeyMaxAgentTimeout, KeyCheckTimeout, KeyAutoMergeSpacing,
		KeySignalsInterval, KeySignalsTimeout,
		KeyStewardServeTimeout, KeyStewardAuditMinInterval, KeyStewardAuditTimeout, KeyStewardVisualTimeout,
	}
	assert.ElementsMatch(t, keys, durationKeysOfFile(reflect.TypeOf(File{}), ""), "every duration key needs a case here")

	// A TOML array never reaches Duration.UnmarshalText, so go-toml
	// reports it itself, with a position; the scalar kinds are the ones
	// P1-13 had to look up.
	values := []struct{ kind, value, want string }{
		{"integer", "10", `invalid duration "10"`},
		{"float", "1.5", `invalid duration "1.5"`},
		{"boolean", "true", `invalid duration "true"`},
		{"array", "[1, 2]", "cannot decode TOML array"},
	}
	for _, key := range keys {
		for _, v := range values {
			t.Run(key+"/"+v.kind, func(t *testing.T) {
				repoRoot, globalPath, _ := configTestEnv(t)
				name := key
				doc, line := "", 1
				if table, leaf, ok := strings.Cut(key, "."); ok {
					name = leaf
					doc, line = "["+table+"]\n", 2
				}
				col := len(name) + len(" = ") + 1
				configWrite(t, globalPath, doc+name+" = "+v.value+"\n")

				_, err := Load(repoRoot)
				var pe *ParseError
				require.ErrorAs(t, err, &pe, "got %v", err)
				assert.Equal(t, globalPath, pe.Path)
				assert.Equal(t, line, pe.Line)
				assert.Equal(t, col, pe.Column)
				assert.Contains(t, pe.Msg, key+": "+v.want)
				assert.Contains(t, err.Error(), fmt.Sprintf("%s:%d:%d: ", globalPath, line, col))
			})
		}
	}
}

// durationKeysOfFile returns the config keys of every *Duration field in t,
// recursing into nested tables (so limits.agent_timeout is reported with
// its table). It is the test's own walk of the schema, independent of the
// loader's durationProbe, so the two disagreeing is a test failure.
func durationKeysOfFile(t reflect.Type, prefix string) []string {
	var keys []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("toml"), ",")
		if name == "" || f.PkgPath != "" {
			continue
		}
		switch {
		case f.Type.Kind() == reflect.Pointer && f.Type.Elem() == reflect.TypeOf(Duration{}):
			keys = append(keys, prefix+name)
		case f.Type.Kind() == reflect.Struct:
			keys = append(keys, durationKeysOfFile(f.Type, prefix+name+".")...)
		}
	}
	return keys
}

// TestLoadNonDurationErrorsKeepTheirOwnMessage guards the P1-13 lookup
// against claiming an unrelated failure is a bad duration.
func TestLoadNonDurationErrorsKeepTheirOwnMessage(t *testing.T) {
	repoRoot, globalPath, _ := configTestEnv(t)
	configWrite(t, globalPath, "idle_replan_interval = \"10m\"\nlimits = 5\n")
	_, err := Load(repoRoot)
	var pe *ParseError
	require.ErrorAs(t, err, &pe)
	assert.Contains(t, pe.Msg, "limits: cannot decode TOML integer")
	assert.NotContains(t, pe.Msg, "invalid duration")
	assert.Equal(t, 2, pe.Line)
}

func TestLoadValidation(t *testing.T) {
	tests := []struct {
		name, global, repo, wantKey, wantMsg string
	}{
		{"ammo too low global", "ammo = 2\n", "", KeyAmmo, ErrAmmoTooLow.Error()},
		{"ammo too low repo", "ammo = 10\n", "ammo = 1\n", KeyAmmo, ErrAmmoTooLow.Error()},
		{"unknown cartridge name", "[cartridges.codex-animus]\n", "", "cartridges.codex-animus", `cartridge "codex-animus" is not supported yet (only "claude", "cursor", "dandelion", "agy", "codex", "kimi", "grok", "junie", "hermes", "kilo" for now)`},
		{"bad dandelion mode", "[cartridges.dandelion]\nmodel = \"opus\"\n", "", "cartridges.dandelion", `cartridge "dandelion" takes model "high" or "standard", not "opus"`},
		{"active not configured", "active_cartridge = \"claude\"\n", "", KeyActiveCartridge, `cartridge "claude" is not configured; add it with: sc cartridge --add claude`},
		{"active unknown", "active_cartridge = \"animus\"\n", "", KeyActiveCartridge, `cartridge "animus" is not supported yet (only "claude", "cursor", "dandelion", "agy", "codex", "kimi", "grok", "junie", "hermes", "kilo" for now)`},
		{"bad role", "[roles.janitor]\ncartridge = \"claude\"\n", "", "roles.janitor", `role "janitor"`},
		{"bad role cartridge", "", "[roles.tester]\ncartridge = \"codex-animus\"\n", "roles.tester.cartridge", `cartridge "codex-animus" is not supported yet (only "claude", "cursor", "dandelion", "agy", "codex", "kimi", "grok", "junie", "hermes", "kilo" for now)`},
		{"zero interval", "idle_replan_interval = \"0s\"\n", "", KeyIdleReplanInterval, "must be a positive duration"},
		{"zero gate poll interval", "gate_poll_interval = \"0s\"\n", "", KeyGatePollInterval, "must be a positive duration"},
		{"zero pr poll interval", "pr_poll_interval = \"0s\"\n", "", KeyPRPollInterval, "must be a positive duration"},
		{"zero graph poll interval", "graph_poll_interval = \"0s\"\n", "", KeyGraphPollInterval, "must be a positive duration"},
		{"zero diff cap", "max_diff_bytes = 0\n", "", KeyMaxDiffBytes, "must be at least 1024 (1 KiB)"},
		{"tiny diff cap", "", "max_diff_bytes = 512\n", KeyMaxDiffBytes, "must be at least 1024 (1 KiB)"},
		{"zero re-review threshold", "re_review_threshold = 0.0\n", "", KeyReReviewThreshold, "must be greater than 0 and at most 1"},
		{"re-review threshold above one", "", "re_review_threshold = 1.5\n", KeyReReviewThreshold, "must be greater than 0 and at most 1"},
		{"zero conflict rounds", "[limits]\nmax_conflict_rounds = 0\n", "", KeyMaxConflictRounds, "must be at least 1"},
		{"negative conflict rounds", "", "[limits]\nmax_conflict_rounds = -2\n", KeyMaxConflictRounds, "must be at least 1"},
		{"zero beads per plan", "max_beads_per_plan = 0\n", "", KeyMaxBeadsPerPlan, "must be at least 1"},
		{"negative beads per plan", "", "max_beads_per_plan = -3\n", KeyMaxBeadsPerPlan, "must be at least 1"},
		{"zero PO planners", "po_planners = 0\n", "", KeyPOPlanners, "must be at least 1"},
		{"negative PO planners", "", "po_planners = -2\n", KeyPOPlanners, "must be at least 1"},
		{"negative nice", "nice = -1\n", "", KeyNice, "must be between 0"},
		{"nice above 19", "", "nice = 20\n", KeyNice, "must be between 0"},
		{"zero rounds", "", "[limits]\nmax_review_rounds = 0\n", KeyMaxReviewRounds, "must be at least 1"},
		{"negative pushback", "", "[limits]\nmax_pushback_rounds = -1\n", KeyMaxPushbackRounds, "must be at least 1"},
		// Zero is refused rather than accepted and then read as "unset" by
		// the feedback loop, which is the default two exchanges (P9-01).
		{"zero pushback", "[limits]\nmax_pushback_rounds = 0\n", "", KeyMaxPushbackRounds, "must be at least 1"},
		{"zero timeout", "[limits]\nagent_timeout = \"0s\"\n", "", KeyAgentTimeout, "must be a positive duration"},
		{"zero check timeout", "[limits]\ncheck_timeout = \"0s\"\n", "", KeyCheckTimeout, "must be a positive duration"},
		{"zero signals interval", "signals_interval = \"0s\"\n", "", KeySignalsInterval, "must be a positive duration"},
		{"negative signals timeout", "", "[limits]\nsignals_timeout = \"-1m\"\n", KeySignalsTimeout, "must be a positive duration"},
		{"negative tokens", "[limits]\nmax_tokens = -5\n", "", KeyMaxTokens, "must not be negative"},
		{"negative cost", "", "[limits]\nmax_cost_usd = -0.5\n", KeyMaxCostUSD, "must not be negative"},
		{"no plan rejections", "[limits]\nmax_plan_rejections = 0\n", "", KeyMaxPlanRejections, "must be at least 1"},
		{"negative plan failures", "", "[limits]\nmax_plan_failures = -1\n", KeyMaxPlanFailures, "must be at least 1"},
		// D-31: a run only merges its own pull requests, and safety off has
		// none, so the pair is refused wherever either half comes from.
		{"auto merge with safety off", "safety = false\nauto_merge = true\n", "", KeyAutoMerge, "needs safety = true"},
		{"auto merge with the repo turning safety off", "auto_merge = true\n", "safety = false\n", KeyAutoMerge, "needs safety = true"},
		// D-31: with no required check, a quick check that finishes before
		// the tests have registered would read as all green.
		{"auto merge with no required check", "auto_merge = true\n", "", KeyAutoMerge, "needs at least one auto_merge_checks name"},
		{"only a blank required check", "auto_merge = true\n", "auto_merge_checks = [\" \"]\n", KeyAutoMerge, "needs at least one auto_merge_checks name"},
		{"zero auto merge spacing", "auto_merge_spacing = \"0s\"\n", "", KeyAutoMergeSpacing, "must be a positive duration"},
		{"negative auto merge spacing", "", "auto_merge_spacing = \"-1m\"\n", KeyAutoMergeSpacing, "must be a positive duration"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repoRoot, globalPath, repoPath := configTestEnv(t)
			if tc.global != "" {
				configWrite(t, globalPath, tc.global)
			}
			if tc.repo != "" {
				configWrite(t, repoPath, tc.repo)
			}
			_, err := Load(repoRoot)
			var ve *ValidationError
			require.ErrorAs(t, err, &ve, "got %v", err)
			assert.Equal(t, tc.wantKey, ve.Key)
			assert.Contains(t, ve.Msg, tc.wantMsg)
			assert.Contains(t, err.Error(), ve.Path)
			if tc.repo != "" && tc.global == "" {
				assert.Equal(t, repoPath, ve.Path)
			}
		})
	}
}

func TestLoadRolesWithoutCartridgeAreIgnored(t *testing.T) {
	repoRoot, globalPath, _ := configTestEnv(t)
	configWrite(t, globalPath, "[roles.tester]\n")
	eff, err := Load(repoRoot)
	require.NoError(t, err)
	assert.Empty(t, eff.Roles)
}

func TestLoadSchemaVersion(t *testing.T) {
	repoRoot, globalPath, _ := configTestEnv(t)

	configWrite(t, globalPath, "schema_version = 99\n")
	_, err := Load(repoRoot)
	var pe *ParseError
	require.ErrorAs(t, err, &pe)
	assert.Contains(t, pe.Msg, "schema_version 99 was written by a newer sc")

	configWrite(t, globalPath, "schema_version = \"one\"\n")
	_, err = Load(repoRoot)
	require.ErrorAs(t, err, &pe)
	assert.Contains(t, pe.Msg, "schema_version must be an integer")

	configWrite(t, globalPath, "schema_version = 0\n")
	_, err = Load(repoRoot)
	require.ErrorAs(t, err, &pe)
	assert.Contains(t, pe.Msg, "positive integer")

	configWrite(t, globalPath, "ammo = 4\n")
	f, exists, err := ReadFile(globalPath)
	require.NoError(t, err)
	assert.True(t, exists)
	assert.Equal(t, SchemaVersion, f.SchemaVersion, "missing schema_version means version 1")
}

func TestLoadMigrationHook(t *testing.T) {
	repoRoot, globalPath, _ := configTestEnv(t)
	// Pretend the current schema is 2 and version 2 renamed `bullets` to `ammo`.
	prevVersion, prevMigrations := schemaVersion, migrations
	t.Cleanup(func() { schemaVersion, migrations = prevVersion, prevMigrations })
	schemaVersion = 2
	migrations = []migration{{To: 2, Apply: func(doc map[string]any) error {
		if v, ok := doc["bullets"]; ok {
			doc["ammo"] = v
			delete(doc, "bullets")
		}
		return nil
	}}}

	configWrite(t, globalPath, "schema_version = 1\nbullets = 6\n")
	eff, err := Load(repoRoot)
	require.NoError(t, err)
	assert.Equal(t, 6, eff.Ammo)
	assert.Equal(t, SourceGlobal, eff.Sources[KeyAmmo])
	f, _, err := ReadFile(globalPath)
	require.NoError(t, err)
	assert.Equal(t, 2, f.SchemaVersion, "migrated in memory to the current version")

	// A file with no version is version 1 and is migrated too.
	configWrite(t, globalPath, "bullets = 7\n")
	eff, err = Load(repoRoot)
	require.NoError(t, err)
	assert.Equal(t, 7, eff.Ammo)

	// The hook does not touch the file on disk; Save does.
	data, err := os.ReadFile(globalPath)
	require.NoError(t, err)
	assert.Equal(t, "bullets = 7\n", string(data))

	// A version with no migration path fails loudly.
	migrations = nil
	configWrite(t, globalPath, "schema_version = 1\nammo = 6\n")
	_, err = Load(repoRoot)
	var pe *ParseError
	require.ErrorAs(t, err, &pe)
	assert.Contains(t, pe.Msg, "no migration to version 2")

	// A failing step reports which step failed.
	migrations = []migration{{To: 2, Apply: func(map[string]any) error { return errors.New("boom") }}}
	_, err = Load(repoRoot)
	require.ErrorAs(t, err, &pe)
	assert.Equal(t, "migrate config from schema 1 to 2: boom", pe.Msg)
}

func TestLoadUnreadableFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read anything")
	}
	repoRoot, globalPath, _ := configTestEnv(t)
	configWrite(t, globalPath, "ammo = 10\n")
	require.NoError(t, os.Chmod(globalPath, 0o000))
	_, err := Load(repoRoot)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read config")
}

func TestEntries(t *testing.T) {
	repoRoot, globalPath, repoPath := configTestEnv(t)
	configWrite(t, globalPath, configGlobalTOML)
	configWrite(t, repoPath, "ammo = 12\n")
	eff, err := Load(repoRoot)
	require.NoError(t, err)

	entries := eff.Entries()
	byKey := map[string]Entry{}
	var order []string
	for _, e := range entries {
		byKey[e.Key] = e
		order = append(order, e.Key)
	}
	assert.Equal(t, Entry{Key: KeyAmmo, Value: "12", Source: SourceRepo}, byKey[KeyAmmo])
	assert.Equal(t, Entry{Key: KeySafety, Value: "false", Source: SourceGlobal}, byKey[KeySafety])
	assert.Equal(t, Entry{Key: KeyActiveCartridge, Value: "claude", Source: SourceGlobal}, byKey[KeyActiveCartridge])
	assert.Equal(t, Entry{Key: "cartridges.claude.model", Value: "fable", Source: SourceGlobal}, byKey["cartridges.claude.model"])
	assert.Equal(t, "/opt/claude", byKey["cartridges.claude.command"].Value)
	assert.Equal(t, "[--verbose]", byKey["cartridges.claude.args"].Value)
	assert.Equal(t, "[FOO=bar]", byKey["cartridges.claude.env"].Value)
	assert.Equal(t, "5m", byKey[KeyIdleReplanInterval].Value)
	assert.Equal(t, "30s", byKey[KeyGatePollInterval].Value)
	assert.Equal(t, "45s", byKey[KeyPRPollInterval].Value)
	assert.Equal(t, "3s", byKey[KeyGraphPollInterval].Value)
	assert.Equal(t, Entry{Key: KeyMaxDiffBytes, Value: "4096", Source: SourceGlobal}, byKey[KeyMaxDiffBytes])
	assert.Equal(t, Entry{Key: KeyReReviewThreshold, Value: "0.5", Source: SourceGlobal}, byKey[KeyReReviewThreshold])
	assert.Equal(t, Entry{Key: KeyMaxConflictRounds, Value: "2", Source: SourceGlobal}, byKey[KeyMaxConflictRounds])
	assert.Equal(t, Entry{Key: KeyMaxBeadsPerPlan, Value: "6", Source: SourceGlobal}, byKey[KeyMaxBeadsPerPlan])
	assert.Equal(t, Entry{Key: KeyPOPlanners, Value: "2", Source: SourceGlobal}, byKey[KeyPOPlanners])
	assert.Equal(t, "20m", byKey[KeyAgentTimeout].Value)
	assert.Equal(t, "2.5", byKey[KeyMaxCostUSD].Value)
	assert.Equal(t, "1000", byKey[KeyMaxTokens].Value)
	assert.Equal(t, Entry{Key: KeyMaxPlanRejections, Value: "3", Source: SourceGlobal}, byKey[KeyMaxPlanRejections])
	assert.Equal(t, Entry{Key: KeyMaxPlanFailures, Value: "7", Source: SourceGlobal}, byKey[KeyMaxPlanFailures])
	assert.Equal(t, Entry{Key: "roles.tester.cartridge", Value: "claude", Source: SourceGlobal}, byKey["roles.tester.cartridge"])
	assert.Equal(t, Entry{Key: "roles.po.cartridge", Value: "", Source: SourceDefault}, byKey["roles.po.cartridge"])
	assert.Equal(t, "[/abs/rules.md]", byKey[KeyRules].Value)
	assert.Equal(t, KeyActiveCartridge, order[0])
	assert.Equal(t, "roles.steward.model", order[len(order)-1])
	assert.Equal(t, Entry{Key: "roles.po.model", Value: "claude-opus-5-5", Source: SourceGlobal}, byKey["roles.po.model"])
	assert.Equal(t, Entry{Key: "roles.tester.model", Value: "", Source: SourceDefault}, byKey["roles.tester.model"])
	assert.Equal(t, Entry{Key: KeyResearch, Value: "false", Source: SourceGlobal}, byKey[KeyResearch])

	defaults, err := load(filepath.Join(t.TempDir(), "none.toml"), "")
	require.NoError(t, err)
	for _, e := range defaults.Entries() {
		assert.Equal(t, SourceDefault, e.Source, e.Key)
	}
	assert.Equal(t, "[]", defaults.Entries()[3].Value, "empty lists render as []")
}

func TestResolvePath(t *testing.T) {
	t.Setenv("HOME", "/home/tester")
	assert.Equal(t, "/base/x.md", ResolvePath("/base", "x.md"))
	assert.Equal(t, "/base/sub/x.md", ResolvePath("/base", "sub/x.md"))
	assert.Equal(t, "/abs/x.md", ResolvePath("/base", "/abs/x.md"))
	assert.Equal(t, "/home/tester/x.md", ResolvePath("/base", "~/x.md"))
	assert.Equal(t, "/home/tester", ResolvePath("/base", "~"))
}

// roles.<role>.model is read per role and needs no second cartridge.
func TestLoadRoleModel(t *testing.T) {
	repoRoot, globalPath, _ := configTestEnv(t)
	configWrite(t, globalPath, configGlobalTOML)
	eff, err := Load(repoRoot)
	require.NoError(t, err)
	assert.Equal(t, map[domain.Role]string{domain.RolePO: "claude-opus-5-5"}, eff.RoleModels)
	assert.Equal(t, SourceGlobal, eff.Sources[KeyRoles+".po.model"])
	assert.False(t, eff.Research, "the global file turns research off")
	assert.True(t, Defaults().Research, "research is on by default")
}
