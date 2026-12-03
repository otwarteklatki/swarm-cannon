package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/agents/prompt"
	"github.com/otwarteklatki/swarm-cannon/internal/beads"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/events"
	"github.com/otwarteklatki/swarm-cannon/internal/gitx"
	"github.com/otwarteklatki/swarm-cannon/internal/orchestrator"
)

func init() { register(newAuditCommand) }

const auditLong = `Run one audit by the UX steward and report what it found, without acting on
any of it.

sc makes a throwaway copy of the default branch (the remote's tip, after a
fetch, when the repository has a remote), starts the app from it with
steward.serve_command, and fires the steward at the running app with a
browser. The steward walks the journeys in the steward.flows files at every
steward.viewports size, and sc checks its report the way a run does: every
screenshot it names must exist, every viewport must have one, and its beads
must pass the checks a product owner's plan gets. The app is stopped and
the copy removed afterwards, whatever happened.

Nothing is filed: the beads the steward proposes are printed, not created.
The report and the screenshots are kept under the repository's state
directory, in audits/<timestamp>/ (audit.json, audit.md and shots/).

PATH may be the repository root or any directory inside it; without it the
--repo directory (the current one by default) is used. The steward does not
have to be enabled: steward.serve_command and at least one steward.flows
file are enough. The steward's cartridge is the [roles.steward] one, else
the active one, and it must be one sc can hand a browser to.

The exit status is 0 when an audit was produced and 1 otherwise.`

const auditExamples = `sc audit
sc audit ./my-project
sc audit --json`

// newAuditCommand builds `sc audit [PATH]`.
func newAuditCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "audit [PATH]",
		Short:   "Run one UX audit of the running app and report it, filing nothing",
		Long:    auditLong,
		Example: indent(auditExamples, "  "),
		Args:    cobra.MaximumNArgs(1),
		RunE:    runAudit,
	}
}

// AuditReport is what `sc audit` prints; it is the --json shape.
type AuditReport struct {
	// Repo is the repository that was audited.
	Repo string `json:"repo"`
	// Dir is where the report and the screenshots were written.
	Dir string `json:"dir"`
	// Cartridge is the cartridge the steward was fired on.
	Cartridge string `json:"cartridge"`
	// Audit is the report itself, as audit.json holds it.
	Audit orchestrator.AuditRecord `json:"audit"`
}

// ErrAuditNotConfigured is `sc audit` in a repository that has not said how
// its app is started or which journeys to walk.
var ErrAuditNotConfigured = errors.New("sc audit needs steward.serve_command and at least one steward.flows file")

// auditStamp names one on-demand audit's directory.
var auditStamp = func() string { return time.Now().UTC().Format("20060102-150405") }

// runAudit is the RunE of `sc audit`.
func runAudit(cmd *cobra.Command, args []string) error {
	opts, err := GlobalOpts(cmd)
	if err != nil {
		return err
	}
	path := opts.Repo
	if len(args) == 1 {
		path = args[0]
	}
	root, err := runRepoRoot(path)
	if err != nil {
		return err
	}
	eff, err := config.Load(root)
	if err != nil {
		return err
	}
	st := eff.Steward
	if strings.TrimSpace(st.ServeCommand) == "" || len(st.Flows) == 0 {
		return fmt.Errorf("%w; set them under [steward] in %s", ErrAuditNotConfigured, config.RepoConfigPath(root))
	}
	if problems := st.CheckFiles(); len(problems) > 0 {
		return problems[0]
	}
	name, cart, err := stewardCartridge(eff)
	if err != nil {
		return err
	}
	if _, _, err := stewardBrowse(eff); err != nil {
		return err
	}
	filter, err := agents.NewSecretFilter(eff.Exclude...)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	stderr := cmd.ErrOrStderr()
	logger := slog.New(slog.DiscardHandler)
	if opts.Verbose {
		logger = slog.Default()
	}

	repo, err := gitx.Open(ctx, root)
	if err != nil {
		return err
	}
	rules, err := prompt.LoadDocs(eff.Rules)
	if err != nil {
		return fmt.Errorf("rules: %w", err)
	}
	vibes, err := prompt.LoadDocs(eff.Vibes)
	if err != nil {
		return fmt.Errorf("vibes: %w", err)
	}
	flows, err := prompt.LoadDocs(st.Flows)
	if err != nil {
		return fmt.Errorf("steward.flows: %w", err)
	}
	principles, err := prompt.LoadDocs(st.Principles)
	if err != nil {
		return fmt.Errorf("steward.principles: %w", err)
	}

	stamp := auditStamp()
	dir := filepath.Join(config.StateDir(root), orchestrator.AuditsDirName, stamp)
	model := eff.RoleModels[domain.RoleSteward]
	if model == "" {
		model = eff.Cartridges[name].Model
	}
	req := agents.AuditRequest{
		Run:     domain.RunID("audit-" + stamp),
		AgentID: "steward-audit",
		Rules:   rules, Vibes: vibes, Flows: flows, Principles: principles,
		Viewports:      append([]string(nil), st.Viewports...),
		MaxBeads:       st.MaxBeadsPerAudit,
		BrowserCommand: append([]string(nil), st.BrowserCommand...),
		Model:          model,
		Timeout:        st.AuditTimeout.Duration(),
		Filter:         filter,
	}
	// The steward is given the placement rules in force, read here and only
	// read: sc audit never replaces them.
	rulesPath := orchestrator.PlacementRulesPath(config.StateDir(root))
	if placed, err := orchestrator.LoadPlacementRules(rulesPath, filter); err != nil {
		if _, werr := fmt.Fprintf(stderr, "warning: could not use the UX placement rules; the audit goes without them: %v\n", err); werr != nil {
			return werr
		}
	} else {
		req.PlacementRules = placed.Rules
	}
	if shim, ok, err := auditShim(ctx, dir, root); err != nil {
		return err
	} else if ok {
		req.UseShim(shim)
	}

	apps := orchestrator.NewAppServer(orchestrator.ServeOptions{
		Command: st.ServeCommand, ReadyPath: st.ReadyPath, Timeout: st.ServeTimeout.Duration(),
		MaxServers: 1, Filter: filter, Logger: logger,
	})
	defer apps.StopAll()
	if _, err := fmt.Fprintf(stderr, "auditing %s: starting the app, then firing the steward on %s (up to %s)\n",
		root, name, st.AuditTimeout); err != nil {
		return err
	}
	out, err := orchestrator.RunAudit(ctx, orchestrator.AuditJob{
		Request: req, Dir: dir, Copier: orchestrator.GitAuditCopier(repo), Serving: apps,
		Fire: func(ctx context.Context, req agents.AuditRequest) (domain.UXAudit, agents.Transcript, error) {
			spec, _, err := agents.AuditRunSpec(req)
			if err != nil && !errors.Is(err, agents.ErrPromptOverBudget) {
				return domain.UXAudit{}, agents.Transcript{}, err
			}
			return agents.RunAgent[domain.UXAudit](ctx, agents.AgentRun{
				Cartridge: cart, Spec: spec, Message: domain.MessageUXAudit, Check: agents.AuditCheck(req),
				Agent: domain.Agent{ID: req.AgentID, Role: domain.RoleSteward}, Task: events.TaskAudit,
				Run: req.Run, RunDir: dir,
			})
		},
		Scan: func(dir string) (prompt.RepoContext, error) {
			return filter.Scan(dir, prompt.ScanOptions{CheckCommand: eff.CheckCommand})
		},
		Timeout: st.AuditTimeout.Duration(),
		Logger:  logger,
		OnCleanupError: func(dir string, err error) {
			_, _ = fmt.Fprintf(stderr, "warning: could not remove the UX audit's copy of the default branch at %s: %v\n", dir, err)
		},
	})
	if err != nil {
		return auditFailure(stderr, err)
	}

	audit := out.Audit
	if masked, ok := filter.Message(audit).(domain.UXAudit); ok {
		audit = masked
	}
	rec := orchestrator.AuditRecord{
		At: time.Now().UTC(), Commit: out.Commit, Branch: out.Tip.Branch,
		Viewports: req.Viewports, Outcome: events.UXAuditClean, Report: audit,
	}
	if err := orchestrator.WriteAuditFiles(dir, rec); err != nil {
		return fmt.Errorf("writing the audit's report into %s: %w", dir, err)
	}
	report := AuditReport{Repo: root, Dir: dir, Cartridge: name, Audit: rec}
	if opts.JSON {
		return writeJSON(cmd.OutOrStdout(), report)
	}
	return writeAuditReport(cmd.OutOrStdout(), report)
}

// auditShim installs the read-only bd shim the steward's shell is given
// (D-21): its read-only allow-list lets it run `bd`, and the shim is what
// makes every write refuse. ok is false on a machine with no bd at all,
// where there is nothing to guard.
func auditShim(ctx context.Context, dir, root string) (beads.Shim, bool, error) {
	if _, err := exec.LookPath("bd"); err != nil {
		return beads.Shim{}, false, nil
	}
	opts := runShimOptions
	if _, err := os.Stat(filepath.Join(root, ".beads")); err != nil {
		// No bead database in this repository yet, so there is nothing for
		// the shim's self-check to run against.
		opts.SkipVerify = true
	}
	shim, err := orchestrator.InstallPlanShim(ctx, filepath.Join(dir, beads.ShimDirName), root, opts)
	if err != nil {
		return beads.Shim{}, false, fmt.Errorf("installing the read-only bd shim for the audit: %w", err)
	}
	return shim, true, nil
}

// auditFailure reports an audit that produced nothing: the end of what the
// serve command printed when the app never came up, then the reason as the
// command's error.
func auditFailure(w io.Writer, err error) error {
	var se *orchestrator.ServeError
	if errors.As(err, &se) {
		demoOutput(w, se.Output)
		return fmt.Errorf("no audit was produced: the app did not come up: %s", se.Reason)
	}
	return fmt.Errorf("no audit was produced: %w", err)
}

// writeAuditReport prints the audit: the screens with their assessments,
// the findings and the titles of the proposed beads.
func writeAuditReport(w io.Writer, r AuditReport) error {
	a := r.Audit.Report
	var b strings.Builder
	what := r.Audit.Branch
	if what == "" {
		what = "the default branch"
	}
	fmt.Fprintf(&b, "UX audit of %s at %s\n\n%s\n", what, demoShortSHA(r.Audit.Commit), strings.TrimSpace(a.Summary))

	b.WriteString("\nScreens\n")
	for _, s := range a.Screens {
		fmt.Fprintf(&b, "  %-10s  %s (%s): %s\n", s.Assessment, s.Title, s.URL, auditCount(s.VisibleActions, "visible action"))
	}
	b.WriteString("\nFindings\n")
	if len(a.Findings) == 0 {
		b.WriteString("  none\n")
	}
	for _, f := range a.Findings {
		fmt.Fprintf(&b, "  %s  %s  %s  on %s: %s\n", f.ID, f.Severity, f.Principle, f.Screen, strings.TrimSpace(f.Evidence))
	}
	b.WriteString("\nProposed beads (printed, not filed)\n")
	if len(a.Beads) == 0 {
		b.WriteString("  none: nothing is overloaded\n")
	}
	for i, pb := range a.Beads {
		fmt.Fprintf(&b, "  %d. %s (answers %s)\n", i+1, pb.Title, strings.Join(pb.Findings, ", "))
	}
	fmt.Fprintf(&b, "\nreport       %s\nscreenshots  %s\n",
		filepath.Join(r.Dir, orchestrator.AuditMarkdownName), filepath.Join(r.Dir, orchestrator.AuditShotsDirName))
	_, err := io.WriteString(w, b.String())
	return err
}

// auditCount renders "1 visible action" / "14 visible actions".
func auditCount(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}
