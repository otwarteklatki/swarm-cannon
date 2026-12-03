package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/beads"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/proc"
)

// Minimum tool versions sc doctor enforces (Appendix A for bd).
var (
	// DoctorMinGit is the oldest git that supports every command sc uses.
	DoctorMinGit = proc.V(2, 30, 0)
	// DoctorMinBD is the oldest beads release whose CLI contract sc was
	// verified against (D-21, Appendix A). It is beads.MinVersion, which
	// beads.Detect enforces; doctor only reports the outcome (P3-16).
	DoctorMinBD = beads.MinVersion
)

// doctorTimeout bounds every probe sc doctor runs; gh auth status talks to
// the network, so it is longer than proc's default.
const doctorTimeout = 20 * time.Second

// Install hints printed under failing rows. The bd hints come from
// internal/beads (beads.InstallHint, beads.PingHint) via CheckError.Hint.
const (
	doctorHintGit       = "install git 2.30 or newer (https://git-scm.com/downloads)"
	doctorHintGHMissing = "install the GitHub CLI (https://cli.github.com); " +
		"needed for safety-on gates and external PR review"
	doctorHintGHAuth   = "run: gh auth login; needed for safety-on gates and external PR review"
	doctorHintNoCart   = "add one with: sc cartridge --add claude --model <model>"
	doctorHintNoActive = "pick one with: sc cartridge --use NAME"
	doctorHintRepo     = "pass --repo PATH or run sc from inside a git repository"
	doctorHintDirty    = "commit or stash first; agents build on whatever is in the tree"
	// doctorDoltEmbedded is the detail of the passing dolt row (P1-15):
	// embedded mode links the Dolt engine into bd, so the standalone dolt
	// CLI on the machine is irrelevant to sc.
	doctorDoltEmbedded    = "embedded: bd runs Dolt in-process, so the standalone dolt CLI is not needed"
	doctorHintDoltServer  = "server mode is untested (P3-17); it is the only mode that needs the standalone dolt CLI, which beads pins at 2.2.0"
	doctorHintDoltUnknown = "run bd context --json in the repository to see which backend beads resolved"
)

// Hints of the steward rows, which appear only while steward.enabled is
// true. The cartridge row's hint is stewardFix, the same words the run's
// own refusal carries.
const (
	doctorHintStewardFile    = "fix the path under [steward] in the repo config or remove it; the file must be UTF-8 text of at most 64 KiB"
	doctorHintStewardBrowser = "install Node.js, which brings npx, or set steward.browser_command to the command that starts the browser server"
)

// doctorStewardProbeTimeout bounds asking the browser server which Chromium
// it needs. The first run of a pinned npx package downloads it, so this is
// longer than the other probes.
const doctorStewardProbeTimeout = 90 * time.Second

// doctorStewardInstall are the arguments, after steward.browser_command,
// that install the Chromium the browser server needs into Playwright's
// cache; with --dry-run they only say where it would go.
var doctorStewardInstall = []string{"install-browser", "chrome-for-testing"}

// doctorHintBeads names the exact init command EnsureInitialised runs (D-13).
var doctorHintBeads = "sc will run " + beads.InitCommandLine() + " on the first run (D-13)"

// DoctorStatus is the outcome of one sc doctor check.
type DoctorStatus string

// DoctorStatus values. Only DoctorFail makes sc doctor exit 1.
const (
	DoctorPass DoctorStatus = "pass"
	DoctorWarn DoctorStatus = "warn"
	DoctorFail DoctorStatus = "fail"
)

// DoctorCheck is one row of the sc doctor report.
type DoctorCheck struct {
	// Name identifies the check: "git", "bd", "dolt", "beads", "gh",
	// "config", "cartridge", "cartridge:<name>", "steward:<what>", "repo",
	// ".gitignore", or ".beads".
	Name string `json:"name"`
	// Status is pass, warn, or fail.
	Status DoctorStatus `json:"status"`
	// Detail is a one-line description of what was found.
	Detail string `json:"detail"`
	// Hint says how to fix a warn or fail row; empty on pass.
	Hint string `json:"hint,omitempty"`
}

// DoctorReport is the --json shape of sc doctor and the value RunDoctor
// returns.
type DoctorReport struct {
	// Repo is the absolute --repo path the checks ran against.
	Repo string `json:"repo"`
	// Checks are the rows in display order.
	Checks []DoctorCheck `json:"checks"`
	// Passed, Warnings, and Failed count rows by status.
	Passed   int `json:"passed"`
	Warnings int `json:"warnings"`
	Failed   int `json:"failed"`
	// OK is true when no row failed.
	OK bool `json:"ok"`
}

// Check returns the row with this name, or nil when the report has none:
// a row is skipped when the question does not apply (the .gitignore row
// outside a git repository, the beads row without bd).
func (r *DoctorReport) Check(name string) *DoctorCheck {
	for i := range r.Checks {
		if r.Checks[i].Name == name {
			return &r.Checks[i]
		}
	}
	return nil
}

func (r *DoctorReport) add(checks ...DoctorCheck) {
	for _, c := range checks {
		r.Checks = append(r.Checks, c)
		switch c.Status {
		case DoctorPass:
			r.Passed++
		case DoctorWarn:
			r.Warnings++
		case DoctorFail:
			r.Failed++
		}
	}
	r.OK = r.Failed == 0
}

func init() { register(newDoctorCommand) }

const doctorLong = `Check that everything a run needs is installed and configured:

  git        present and at least 2.30
  bd         present and at least 1.2.2 (the beads CLI with embedded Dolt)
  dolt       the beads project uses the embedded backend (warning in server
             mode, which sc has not been tested against; the standalone dolt
             CLI is irrelevant in embedded mode)
  beads      bd ping answers when the repo already has a .beads/ directory
  gh         present and authenticated (warning only; needed for safety-on
             gates and external PR review)
  cartridge  every configured cartridge CLI is on PATH (failure when the
             active one is missing)
  steward    only while steward.enabled is true: the serve command is set,
             the flows and principles files can be read, the browser server
             and the Chromium it needs are installed, and the steward's
             cartridge can be given a browser
  repo       --repo is a git repository with a clean working tree (warning)
  .gitignore ignores .env, so an agent cannot commit a credential (warning)
  .beads     present (warning: it is initialised on the first run)

Rows are pass, warn, or fail. The exit status is 1 when any row fails.`

func newDoctorCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check that git, bd, dolt, gh, the cartridge CLIs and the repository are ready",
		Long:  doctorLong,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts, err := GlobalOpts(cmd)
			if err != nil {
				return err
			}
			report := RunDoctor(cmd.Context(), opts.Repo)
			if opts.JSON {
				err = writeJSON(cmd.OutOrStdout(), report)
			} else {
				err = writeDoctorReport(cmd.OutOrStdout(), report)
			}
			if err != nil {
				return err
			}
			if !report.OK {
				return &ExitError{Code: 1}
			}
			return nil
		},
	}
}

// RunDoctor performs every sc doctor check against repo (an absolute
// directory) and returns the report. It never returns an error: problems
// become warn or fail rows. Tools are looked up on PATH and run through
// internal/proc, so tests can substitute shims.
func RunDoctor(ctx context.Context, repo string) *DoctorReport {
	if ctx == nil {
		ctx = context.Background()
	}
	report := &DoctorReport{Repo: repo, OK: true}

	root, inRepo := config.FindRepoRoot(repo)
	if !inRepo {
		root = repo
	}
	beadsDir := filepath.Join(root, ".beads")
	beadsInfo, err := os.Stat(beadsDir)
	hasBeads := err == nil && beadsInfo.IsDir()

	gitCheck, gitOK := doctorGit(ctx)
	report.add(gitCheck)

	bdCheck, bdOK := doctorBD(ctx)
	report.add(bdCheck)
	if bdOK && hasBeads {
		report.add(doctorDolt(ctx, root, beadsDir))
		report.add(doctorPing(ctx, root))
	}

	report.add(doctorGH(ctx))
	report.add(doctorCartridges(ctx, repo)...)
	report.add(doctorSteward(ctx, repo)...)
	report.add(doctorRepo(ctx, repo, root, inRepo, gitOK))
	if inRepo {
		report.add(doctorGitignore(root))
	}
	report.add(doctorBeadsDir(beadsDir, hasBeads))
	return report
}

// doctorInherit are the parent variables every probe may see: enough for
// tools to find their own configuration, nothing else.
var doctorInherit = []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"}

// doctorGit checks git is present and at least DoctorMinGit. ok reports
// whether git can be used for the repo check.
func doctorGit(ctx context.Context) (DoctorCheck, bool) {
	c := DoctorCheck{Name: "git"}
	tool, err := proc.Probe(ctx, proc.Spec{Command: "git", Args: []string{"--version"}, InheritEnv: doctorInherit, Timeout: doctorTimeout})
	switch {
	case proc.IsNotFound(err):
		c.Status, c.Detail, c.Hint = DoctorFail, "not found on PATH", doctorHintGit
		return c, false
	case err != nil:
		c.Status, c.Detail, c.Hint = DoctorFail, "git --version failed: "+doctorErr(err), doctorHintGit
		return c, false
	case !tool.HasVersion:
		c.Status, c.Detail, c.Hint = DoctorWarn, fmt.Sprintf("version unknown: %q (%s)", tool.Output, tool.Path), doctorHintGit
		return c, true
	case !tool.Version.AtLeast(DoctorMinGit):
		c.Status = DoctorFail
		c.Detail = fmt.Sprintf("%s is older than %s (%s)", tool.Version, DoctorMinGit, tool.Path)
		c.Hint = doctorHintGit
		return c, true
	}
	c.Status, c.Detail = DoctorPass, fmt.Sprintf("%s (%s)", tool.Version, tool.Path)
	return c, true
}

// doctorBD checks bd is present and `bd version --json` reports at least
// beads.MinVersion, through beads.Detect (P3-16). ok reports whether bd can
// be used for the ping check.
func doctorBD(ctx context.Context) (DoctorCheck, bool) {
	c := DoctorCheck{Name: "bd"}
	info, err := beads.Detect(ctx)
	if err != nil {
		c.Status, c.Detail, c.Hint = DoctorFail, err.Error(), doctorBDHint(err, beads.InstallHint)
		return c, false
	}
	c.Status, c.Detail = DoctorPass, info.String()
	return c, true
}

// doctorDolt reports which Dolt backend the repository's beads project uses
// (P1-15), next to the bd version row. It asks bd first
// (beads.ReadContext), because that is what a run trusts (beads.CheckDolt),
// and falls back to .beads/metadata.json (beads.ReadProjectMetadata) when
// bd cannot answer. Embedded mode passes: the engine is linked into bd, so
// the standalone dolt CLI on the machine has nothing to do with sc. Server
// mode is a warning rather than a failure — sc continues there, it has just
// never been tested (P3-17). It runs only when bd is usable and the
// repository already has a .beads/ directory, like the ping row.
func doctorDolt(ctx context.Context, root, beadsDir string) DoctorCheck {
	c := DoctorCheck{Name: "dolt"}
	bc, err := beads.ReadContext(ctx, root)
	if err == nil {
		if bc.Embedded() {
			c.Status, c.Detail = DoctorPass, doctorDoltEmbedded
			return c
		}
		c.Status, c.Detail, c.Hint = DoctorWarn, beads.ServerModeWarning(bc), doctorHintDoltServer
		return c
	}
	meta, metaErr := beads.ReadProjectMetadata(beadsDir)
	switch {
	case metaErr != nil:
		c.Status = DoctorWarn
		c.Detail = "backend unknown: bd context failed: " + doctorErr(err)
		c.Hint = doctorHintDoltUnknown
	case meta.Embedded():
		c.Status = DoctorPass
		c.Detail = doctorDoltEmbedded + " (from " + beads.ProjectMetadataFile + "; bd context failed)"
	default:
		c.Status = DoctorWarn
		c.Detail = fmt.Sprintf("%s reports dolt_mode %q; sc has only been tested against embedded mode and continues anyway",
			beads.ProjectMetadataFile, meta.DoltMode)
		c.Hint = doctorHintDoltServer
	}
	return c
}

// doctorPing confirms the embedded database answers `bd ping --json` in
// root, which already has a .beads/ directory, through beads.Ping.
func doctorPing(ctx context.Context, root string) DoctorCheck {
	c := DoctorCheck{Name: "beads"}
	ping, err := beads.Ping(ctx, root)
	if err != nil {
		c.Status, c.Detail, c.Hint = DoctorFail, err.Error(), doctorBDHint(err, beads.PingHint)
		return c
	}
	c.Status, c.Detail = DoctorPass, fmt.Sprintf("embedded database answered bd ping in %d ms", ping.TotalMS)
	return c
}

// doctorBDHint returns the remedy a beads.CheckError carries, else fallback.
func doctorBDHint(err error, fallback string) string {
	var ce *beads.CheckError
	if errors.As(err, &ce) {
		return ce.Hint()
	}
	return fallback
}

var doctorGHLoggedIn = regexp.MustCompile(`Logged in to (\S+) account (\S+)`)

// doctorGH checks gh is present and authenticated. Both problems are
// warnings: gh is only needed for safety-on gates and external PR review.
func doctorGH(ctx context.Context) DoctorCheck {
	c := DoctorCheck{Name: "gh"}
	tool, err := proc.Probe(ctx, proc.Spec{Command: "gh", Args: []string{"--version"}, InheritEnv: doctorInherit, Timeout: doctorTimeout})
	if proc.IsNotFound(err) {
		c.Status, c.Detail, c.Hint = DoctorWarn, "not found on PATH", doctorHintGHMissing
		return c
	}
	if err != nil {
		c.Status, c.Detail, c.Hint = DoctorWarn, "gh --version failed: "+doctorErr(err), doctorHintGHMissing
		return c
	}
	version := tool.Path
	if tool.HasVersion {
		version = tool.Version.String() + " (" + tool.Path + ")"
	}
	res, err := proc.Run(ctx, proc.Spec{
		Command:    "gh",
		Args:       []string{"auth", "status"},
		InheritEnv: append(append([]string(nil), doctorInherit...), "GH_TOKEN", "GITHUB_TOKEN", "GH_HOST", "GH_CONFIG_DIR", "GH_ENTERPRISE_TOKEN"),
		Env:        map[string]string{"GH_PROMPT_DISABLED": "1", "NO_COLOR": "1"},
		Timeout:    doctorTimeout,
	})
	if err != nil {
		c.Status, c.Detail, c.Hint = DoctorWarn, version+", not authenticated: "+doctorFirstLine(res.Stdout, res.Stderr, err), doctorHintGHAuth
		return c
	}
	c.Status, c.Detail = DoctorPass, version+", authenticated"
	if m := doctorGHLoggedIn.FindStringSubmatch(res.Stdout + "\n" + res.Stderr); m != nil {
		c.Detail = fmt.Sprintf("%s, authenticated as %s on %s", version, m[2], m[1])
	}
	return c
}

// doctorCartridges loads the effective config for repo and checks that
// every configured cartridge CLI is on PATH. A missing active cartridge
// fails; a missing inactive one warns; no cartridge at all warns.
func doctorCartridges(ctx context.Context, repo string) []DoctorCheck {
	eff, err := config.Load(repo)
	if err != nil {
		return []DoctorCheck{{Name: "config", Status: DoctorFail, Detail: err.Error(), Hint: "fix the file, or see sc config show"}}
	}
	if len(eff.Cartridges) == 0 {
		return []DoctorCheck{{Name: "cartridge", Status: DoctorWarn, Detail: "no cartridge configured", Hint: doctorHintNoCart}}
	}
	var checks []DoctorCheck
	if eff.ActiveCartridge == "" {
		checks = append(checks, DoctorCheck{Name: "cartridge", Status: DoctorWarn, Detail: "no active cartridge", Hint: doctorHintNoActive})
	}
	names := make([]string, 0, len(eff.Cartridges))
	for n := range eff.Cartridges {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		checks = append(checks, doctorCartridge(ctx, name, eff.Cartridges[name], name == eff.ActiveCartridge))
	}
	return checks
}

// doctorCartridge checks one cartridge's CLI is on PATH and, best effort,
// reports its version.
func doctorCartridge(ctx context.Context, name string, cart config.Cartridge, active bool) DoctorCheck {
	c := DoctorCheck{Name: "cartridge:" + name}
	bin := cart.Binary(name)
	label := "inactive"
	if active {
		label = "active"
	}
	path, err := proc.LookPath(bin)
	if err != nil {
		c.Status = DoctorWarn
		if active {
			c.Status = DoctorFail
		}
		c.Detail = fmt.Sprintf("%s: %q not found on PATH", label, bin)
		c.Hint = fmt.Sprintf("install the %s CLI, or set [cartridges.%s] command in the global config", name, name)
		return c
	}
	c.Status = DoctorPass
	c.Detail = fmt.Sprintf("%s: %s", label, path)
	tool, err := proc.Probe(ctx, proc.Spec{Command: bin, Args: []string{"--version"}, InheritEnv: doctorInherit, Timeout: doctorTimeout})
	if err == nil && tool.HasVersion {
		c.Detail = fmt.Sprintf("%s: %s (%s)", label, tool.Version, path)
	}
	return c
}

// doctorSteward checks what an enabled UX steward needs before it can look
// at anything: a command to start the app, flows and principles files it
// can be given, the browser server's launcher and the Chromium that server
// runs, and a cartridge that can be handed a browser. With the steward off
// there are no rows at all: nothing about it is in use. A configuration
// that does not load is the config row's to report.
func doctorSteward(ctx context.Context, repo string) []DoctorCheck {
	eff, err := config.Load(repo)
	if err != nil || !eff.Steward.Enabled {
		return nil
	}
	st := eff.Steward
	checks := []DoctorCheck{doctorStewardServe(st)}
	checks = append(checks, doctorStewardFiles(st)...)
	browser, found := doctorStewardBrowser(st)
	checks = append(checks, browser)
	if found {
		checks = append(checks, doctorStewardChromium(ctx, eff))
	}
	return append(checks, doctorStewardCartridge(eff))
}

// doctorStewardServe reports the command that starts the app, and how sc
// will know the app is up. An enabled steward with no serve command never
// reaches this row: that configuration does not load, and the config row
// says which key is missing.
func doctorStewardServe(st config.Steward) DoctorCheck {
	return DoctorCheck{
		Name: "steward:serve", Status: DoctorPass,
		Detail: fmt.Sprintf("%s (ready when %s answers 2xx, within %s)",
			strings.TrimSpace(st.ServeCommand), st.ReadyPath, st.ServeTimeout),
	}
}

// doctorStewardFiles reports whether every flows file, and every principles
// file when there are any, can be given to the steward.
func doctorStewardFiles(st config.Steward) []DoctorCheck {
	problems := st.CheckFiles()
	row := func(name, key string, files []string) DoctorCheck {
		c := DoctorCheck{Name: name}
		var bad []*config.StewardFileError
		for _, p := range problems {
			if p.Key == key {
				bad = append(bad, p)
			}
		}
		if len(bad) > 0 {
			c.Status, c.Hint = DoctorFail, doctorHintStewardFile
			c.Detail = fmt.Sprintf("%d of %d cannot be given to the steward: %s", len(bad), len(files), bad[0].Err)
			return c
		}
		c.Status = DoctorPass
		c.Detail = fmt.Sprintf("%d readable: %s", len(files), strings.Join(files, ", "))
		return c
	}
	checks := []DoctorCheck{row("steward:flows", config.KeyStewardFlows, st.Flows)}
	if len(st.Principles) > 0 {
		checks = append(checks, row("steward:principles", config.KeyStewardPrinciples, st.Principles))
	}
	return checks
}

// doctorStewardBrowser checks that the first word of steward.browser_command
// is on PATH. found reports whether it is, so the Chromium row can ask it.
func doctorStewardBrowser(st config.Steward) (c DoctorCheck, found bool) {
	c = DoctorCheck{Name: "steward:browser"}
	bin := st.BrowserCommand[0]
	path, err := proc.LookPath(bin)
	if err != nil {
		c.Status, c.Hint = DoctorFail, doctorHintStewardBrowser
		c.Detail = fmt.Sprintf("%q not found on PATH", bin)
		return c, false
	}
	c.Status = DoctorPass
	c.Detail = fmt.Sprintf("%s (%s)", strings.Join(st.BrowserCommand, " "), path)
	return c, true
}

// doctorStewardChromiumLine matches what the browser server's installer
// prints with --dry-run for the Chromium it runs, and where it keeps it:
//
//	Chrome for Testing 157.0.8103.15 (playwright chromium v1252)
//	  Install location:    /home/user/.cache/ms-playwright/chromium-1252
var doctorStewardChromiumLine = regexp.MustCompile(`(?m)^(\S.*\(playwright chromium v[0-9]+\))[ \t]*\r?\n[ \t]+Install location:[ \t]*(\S.*?)[ \t]*\r?$`)

// doctorStewardInstalledMarker is the file Playwright writes into a
// browser's directory once its download is complete.
const doctorStewardInstalledMarker = "INSTALLATION_COMPLETE"

// doctorStewardChromium checks that the Chromium the browser server runs is
// installed. It asks the server itself, through its installer's dry run,
// which build that is and where it keeps it, so the answer follows
// steward.browser_command rather than a table in sc; a command that names
// its own browser with --executable-path is checked for that file instead.
// The failing row carries the exact command that installs the build.
func doctorStewardChromium(ctx context.Context, eff *config.Effective) DoctorCheck {
	c := DoctorCheck{Name: "steward:chromium"}
	command := eff.Steward.BrowserCommand
	install := strings.Join(append(append([]string(nil), command...), doctorStewardInstall...), " ")
	for i, arg := range command {
		if arg != "--executable-path" || i+1 >= len(command) {
			continue
		}
		exe := command[i+1]
		if info, err := os.Stat(exe); err != nil || info.IsDir() {
			c.Status = DoctorFail
			c.Detail = "steward.browser_command names a browser that is not there: " + exe
			c.Hint = "point --executable-path at a Chromium or Chrome binary, or drop it so the browser server uses its own build"
			return c
		}
		c.Status, c.Detail = DoctorPass, exe+" (named by --executable-path in steward.browser_command)"
		return c
	}

	// The server looks in the cache its environment names; under a run that
	// is the steward's cartridge's environment, so the probe is given the
	// same one.
	var env map[string]string
	if name, ok := eff.CartridgeFor(domain.RoleSteward); ok {
		env = eff.Cartridges[name].Env
	}
	args := append(append(append([]string(nil), command[1:]...), doctorStewardInstall...), "--dry-run")
	res, err := proc.Run(ctx, proc.Spec{
		Command: command[0], Args: args, Env: env,
		InheritEnv: cartridge.DefaultInheritEnv(), Timeout: doctorStewardProbeTimeout,
	})
	m := doctorStewardChromiumLine.FindStringSubmatch(res.Stdout + "\n" + res.Stderr)
	if err != nil || m == nil {
		why := "its answer named no Chromium"
		if err != nil {
			why = doctorErr(err)
		}
		c.Status = DoctorWarn
		c.Detail = "could not ask the browser server which Chromium it needs: " + why
		c.Hint = "the steward's browser will say so on its first use if the build is missing; this installs it: " + install
		return c
	}
	build, dir := m[1], m[2]
	if _, err := os.Stat(filepath.Join(dir, doctorStewardInstalledMarker)); err != nil {
		c.Status = DoctorFail
		c.Detail = fmt.Sprintf("the browser server's Chromium is not installed: %s belongs in %s", build, dir)
		c.Hint = "install it with: " + install
		return c
	}
	c.Status, c.Detail = DoctorPass, fmt.Sprintf("%s in %s", build, dir)
	return c
}

// doctorStewardCartridge checks that the cartridge the steward fires on can
// be given a browser: the same question a run asks before it starts.
func doctorStewardCartridge(eff *config.Effective) DoctorCheck {
	c := DoctorCheck{Name: "steward:cartridge"}
	name, en, err := stewardBrowse(eff)
	var refused *StewardCartridgeError
	switch {
	case errors.As(err, &refused):
		c.Status, c.Hint = DoctorFail, stewardFix
		c.Detail = fmt.Sprintf("%s cannot be given a browser, and the steward looks at the app through one", name)
	case err != nil:
		c.Status, c.Hint = DoctorFail, stewardFix
		c.Detail = "the steward has no cartridge to fire on: " + err.Error()
	default:
		c.Status = DoctorPass
		c.Detail = fmt.Sprintf("%s can be given a browser (%s)", name, en.Mode)
	}
	return c
}

// doctorRepo checks that repo is inside a git repository with a clean
// working tree. Both problems are warnings so doctor stays useful for
// checking tools from any directory.
func doctorRepo(ctx context.Context, repo, root string, inRepo, gitOK bool) DoctorCheck {
	c := DoctorCheck{Name: "repo"}
	if !inRepo {
		c.Status, c.Detail, c.Hint = DoctorWarn, "not a git repository: "+repo, doctorHintRepo
		return c
	}
	if !gitOK {
		c.Status, c.Detail = DoctorWarn, root+" (clean-tree check skipped: git is not usable)"
		return c
	}
	res, err := proc.Run(ctx, proc.Spec{
		Command:    "git",
		Args:       []string{"-C", root, "status", "--porcelain"},
		InheritEnv: doctorInherit,
		Env:        map[string]string{"GIT_TERMINAL_PROMPT": "0", "GIT_OPTIONAL_LOCKS": "0"},
		Timeout:    doctorTimeout,
	})
	if err != nil {
		c.Status, c.Detail = DoctorWarn, "git status failed in "+root+": "+doctorErr(err)
		return c
	}
	changes := 0
	for _, line := range strings.Split(res.Stdout, "\n") {
		if strings.TrimSpace(line) != "" {
			changes++
		}
	}
	if changes > 0 {
		c.Status, c.Hint = DoctorWarn, doctorHintDirty
		c.Detail = fmt.Sprintf("%d uncommitted change%s in %s", changes, doctorPlural(changes), root)
		return c
	}
	c.Status, c.Detail = DoctorPass, "clean working tree at "+root
	return c
}

// doctorBeadsDir reports whether the repo already has a .beads/ directory.
func doctorBeadsDir(beadsDir string, exists bool) DoctorCheck {
	c := DoctorCheck{Name: ".beads"}
	if exists {
		c.Status, c.Detail = DoctorPass, beadsDir+" present"
		return c
	}
	c.Status, c.Detail, c.Hint = DoctorWarn, "not initialised: "+beadsDir+" is missing", doctorHintBeads
	return c
}

// doctorGitignore warns when the repository's .gitignore does not ignore
// its dotenv files (P9-05). Excluding them from prompts is only half the
// job: an agent that commits a .env has leaked the credential whatever the
// prompt said, and nothing sc does can un-commit it. The row is skipped
// entirely outside a git repository, where there is nothing to ignore.
func doctorGitignore(root string) DoctorCheck {
	c := DoctorCheck{Name: ".gitignore"}
	covered, err := agents.GitignoreCoversEnv(root)
	switch {
	case err != nil:
		c.Status, c.Detail, c.Hint = DoctorWarn, "could not be read: "+doctorErr(err), agents.GitignoreHint
	case covered:
		c.Status, c.Detail = DoctorPass, "ignores .env"
	default:
		c.Status, c.Detail, c.Hint = DoctorWarn, "does not ignore .env", agents.GitignoreHint
	}
	return c
}

// doctorErr renders a probe failure on one line: the last stderr line when
// the process ran, else the error itself.
func doctorErr(err error) string {
	var exit *proc.ExitError
	if errors.As(err, &exit) {
		switch {
		case errors.Is(err, proc.ErrTimeout):
			return "timed out"
		case exit.Result.ExitCode >= 0:
			if tail := doctorFirstLine(exit.Result.Stderr, exit.Result.Stdout, nil); tail != "" {
				return fmt.Sprintf("exit status %d: %s", exit.Result.ExitCode, tail)
			}
			return fmt.Sprintf("exit status %d", exit.Result.ExitCode)
		}
	}
	return err.Error()
}

// doctorFirstLine returns the first non-empty line of a, else of b, else
// the error text, else "".
func doctorFirstLine(a, b string, err error) string {
	for _, s := range []string{a, b} {
		for _, line := range strings.Split(s, "\n") {
			if line = strings.TrimSpace(line); line != "" {
				return line
			}
		}
	}
	if err != nil {
		return err.Error()
	}
	return ""
}

func doctorPlural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// doctorLabels are the status column texts; FAIL is upper-case so it stands
// out without colour.
var doctorLabels = map[DoctorStatus]string{DoctorPass: "pass", DoctorWarn: "warn", DoctorFail: "FAIL"}

// doctorNameWidth is the minimum width of the name column, so rows line up
// the same way whether or not a "cartridge:<name>" row is present.
const doctorNameWidth = 16

// writeDoctorReport prints the report as aligned text rows followed by a
// summary line.
func writeDoctorReport(w io.Writer, r *DoctorReport) error {
	width := doctorNameWidth
	for _, c := range r.Checks {
		if len(c.Name) > width {
			width = len(c.Name)
		}
	}
	for _, c := range r.Checks {
		if _, err := fmt.Fprintf(w, "%-4s  %-*s  %s\n", doctorLabels[c.Status], width, c.Name, c.Detail); err != nil {
			return err
		}
		if c.Hint != "" {
			if _, err := fmt.Fprintf(w, "      %-*s  hint: %s\n", width, "", c.Hint); err != nil {
				return err
			}
		}
	}
	_, err := fmt.Fprintf(w, "\n%d passed, %d warning%s, %d failed\n", r.Passed, r.Warnings, doctorPlural(r.Warnings), r.Failed)
	return err
}
