package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/agents/prompt"
	"github.com/otwarteklatki/swarm-cannon/internal/beads"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/events"
	"github.com/otwarteklatki/swarm-cannon/internal/gitx"
)

// This file is the UX steward's audit as the run carries it out. An audit
// is one firing with a lot around it: sc makes a throwaway copy of the
// default branch, serves the app from it, fires the steward at the served
// app with a browser, checks the report it comes back with, files the
// beads it proposes, and stops the app and removes the copy whatever
// happened. [RunAudit] is that one audit; [Auditor] is the loop that
// decides when a run makes one and what becomes of it.

// SourceSteward names the UX steward in events.Warning.Source.
const SourceSteward = "steward"

// Where an audit keeps its things.
const (
	// UXDirName is the steward's directory under a run directory and under
	// the repository's state directory.
	UXDirName = "ux"
	// AuditsDirName holds one directory per audit: <run-dir>/ux/audits/<n>
	// for a run's audits, <repo state dir>/audits/<timestamp> for one made
	// with `sc audit`.
	AuditsDirName = "audits"
	// AuditWorktreeDirName is the throwaway copy of the default branch
	// inside an audit's directory. It is gone once the audit is over.
	AuditWorktreeDirName = "wt"
	// AuditShotsDirName is where the browser saves the audit's screenshots.
	AuditShotsDirName = "shots"
	// AuditJSONName and AuditMarkdownName are the report sc writes beside
	// the screenshots: the whole of it for a program, and a page a person
	// can read.
	AuditJSONName     = "audit.json"
	AuditMarkdownName = "audit.md"
	// AuditStateFileName is the steward's durable state, in the ux
	// directory of the repository's state directory, so it outlives runs.
	AuditStateFileName = "state.json"
)

const (
	// DefaultMaxAuditBackoff caps the wait after failed audits.
	DefaultMaxAuditBackoff = 24 * time.Hour
	// auditCleanupTimeout bounds removing an audit's copy on the way out.
	auditCleanupTimeout = 30 * time.Second
	// auditBeadsEvery is the least time between two listings of the run's
	// beads made only to decide whether an audit is due.
	auditBeadsEvery = 30 * time.Second
	// auditPreviousLimit bounds the summary of one audit that the next one
	// is given.
	auditPreviousLimit = 2000
	// auditStateSchema is the version of the state file's layout.
	auditStateSchema = 1
)

// Audit errors.
var (
	// ErrNotAnAuditDemand is returned by [Auditor.Fire] for a demand of any
	// other kind.
	ErrNotAnAuditDemand = errors.New("orchestrator: audit: not an audit demand")
	// ErrAuditIncomplete means an audit was asked for without one of the
	// parts it cannot do without.
	ErrAuditIncomplete = errors.New("orchestrator: audit: not everything an audit needs was supplied")
	// ErrAuditTimeout means the steward did not finish within
	// `steward.audit_timeout`.
	ErrAuditTimeout = errors.New("the audit did not finish in time (steward.audit_timeout)")
)

// StewardFiled reports whether the UX steward filed b: it carries the
// steward's origin label.
func StewardFiled(b domain.Bead) bool {
	want := beads.RoleLabel(domain.RoleSteward)
	for _, l := range b.Labels {
		if l == want {
			return true
		}
	}
	return false
}

// AuditCopier makes the throwaway copy of the default branch an audit is
// served from, and removes it. [GitAuditCopier] is the production one.
type AuditCopier interface {
	// Tip fetches and resolves the commit to audit: the remote's tip of the
	// default branch, or the local tip in a repository with no remote.
	Tip(ctx context.Context) (gitx.DefaultTip, error)
	// Add makes a detached worktree of sha at path.
	Add(ctx context.Context, path, sha string) error
	// Remove removes it, whatever is in it. A copy that is already gone is
	// not an error.
	Remove(ctx context.Context, path string) error
}

// GitAuditCopier is the [AuditCopier] of a repository.
func GitAuditCopier(repo *gitx.Repo) AuditCopier { return gitAuditCopier{repo} }

type gitAuditCopier struct{ repo *gitx.Repo }

func (c gitAuditCopier) Tip(ctx context.Context) (gitx.DefaultTip, error) {
	return c.repo.DefaultBranchTip(ctx, true)
}

func (c gitAuditCopier) Add(ctx context.Context, path, sha string) error {
	return c.repo.AddDetachedWorktree(ctx, path, sha)
}

func (c gitAuditCopier) Remove(ctx context.Context, path string) error {
	return c.repo.RemoveDetachedWorktree(ctx, path)
}

// AuditStage says how far an audit got before it failed.
type AuditStage string

// The stages of an audit, in order.
const (
	// AuditStageCopy is making the copy of the default branch.
	AuditStageCopy AuditStage = "copy"
	// AuditStageServe is starting the app from it.
	AuditStageServe AuditStage = "serve"
	// AuditStageFire is the steward's own session, checks included.
	AuditStageFire AuditStage = "fire"
)

// AuditError is an audit that produced no accepted report, and the stage it
// failed at.
type AuditError struct {
	Stage AuditStage
	Err   error
}

// Error says what the audit could not do, then why.
func (e *AuditError) Error() string {
	what := "the steward's session failed"
	switch e.Stage {
	case AuditStageCopy:
		what = "could not make a copy of the default branch to audit"
	case AuditStageServe:
		what = "could not start the app to audit"
	}
	return what + ": " + e.Err.Error()
}

// Unwrap exposes the cause.
func (e *AuditError) Unwrap() error { return e.Err }

// AuditFire runs the steward's session for one audit and returns the report
// it was left with once every check passed.
type AuditFire func(ctx context.Context, req agents.AuditRequest) (domain.UXAudit, agents.Transcript, error)

// AuditJob is one audit: what to copy, serve and fire.
type AuditJob struct {
	// Request is the firing's request without the parts only the audit
	// itself knows: RunAudit fills in the copy, its commit, the scan of it,
	// the base URL, the screenshot directory and the start time.
	Request agents.AuditRequest
	// Dir is the audit's own directory. The copy and the screenshots go
	// under it. Required, absolute.
	Dir string
	// Copier makes the copy, Serving serves the app from it, Fire runs the
	// steward. All required.
	Copier  AuditCopier
	Serving AppServing
	Fire    AuditFire
	// Scan describes the copy for the prompt; nil scans nothing.
	Scan func(dir string) (prompt.RepoContext, error)
	// Timeout bounds the steward's session (`steward.audit_timeout`); zero
	// leaves it to the context.
	Timeout time.Duration
	// Logger receives one line per step; nil means slog.Default().
	Logger *slog.Logger
	// OnCleanupError hears about a copy that could not be removed.
	OnCleanupError func(dir string, err error)
}

// AuditOutput is what an audit that reached its session left behind.
type AuditOutput struct {
	// Audit is the accepted report, with its commit set to the one sc
	// checked out. Zero when the audit failed.
	Audit domain.UXAudit
	// Request is the request the steward was fired with.
	Request agents.AuditRequest
	// Commit is the commit that was audited, and Tip how it was resolved.
	Commit string
	Tip    gitx.DefaultTip
	// ShotsDir is where the screenshots are.
	ShotsDir string
	// Transcript is the session's, for its usage.
	Transcript agents.Transcript
}

// RunAudit carries out one audit and returns its accepted report. It makes
// the copy, serves it, fires the steward and, on every way out, stops the
// app and removes the copy: with a report, with a rejected one, when the
// session fails, when the app never comes up and when ctx ends. A failure
// is an [*AuditError] naming the stage.
func RunAudit(ctx context.Context, job AuditJob) (out AuditOutput, err error) {
	if job.Copier == nil || job.Serving == nil || job.Fire == nil || !filepath.IsAbs(job.Dir) {
		return out, ErrAuditIncomplete
	}
	log := job.Logger
	if log == nil {
		log = slog.Default()
	}
	wt := filepath.Join(job.Dir, AuditWorktreeDirName)
	out.ShotsDir = filepath.Join(job.Dir, AuditShotsDirName)
	out.Request = job.Request
	if err := os.MkdirAll(out.ShotsDir, runDirPerm); err != nil {
		return out, &AuditError{Stage: AuditStageCopy, Err: err}
	}
	// The wall clock, whatever clock drives the run: it is compared with
	// the times the filesystem stamps on the screenshots.
	since := time.Now()

	tip, err := job.Copier.Tip(ctx)
	if err != nil {
		return out, &AuditError{Stage: AuditStageCopy, Err: err}
	}
	out.Tip, out.Commit = tip, tip.SHA
	removeCopy := func() {
		// The audit's own context may be the thing that ended.
		cctx, cancel := context.WithTimeout(context.Background(), auditCleanupTimeout)
		defer cancel()
		if rerr := job.Copier.Remove(cctx, wt); rerr != nil && job.OnCleanupError != nil {
			job.OnCleanupError(wt, rerr)
		}
	}
	if err := job.Copier.Add(ctx, wt, tip.SHA); err != nil {
		removeCopy() // an add that failed half way may have left a directory
		return out, &AuditError{Stage: AuditStageCopy, Err: err}
	}
	defer removeCopy()

	app, err := job.Serving.Serve(ctx, ServeRequest{Dir: wt, Kind: ServeAudit})
	if err != nil {
		return out, &AuditError{Stage: AuditStageServe, Err: err}
	}
	defer app.Stop()
	log.Info("auditing the served app", slog.String("url", app.BaseURL), slog.String("commit", tip.SHA),
		slog.String("dir", job.Dir))

	req := job.Request
	req.Workdir, req.Commit, req.BaseURL, req.ShotsDir, req.Since = wt, tip.SHA, app.BaseURL, out.ShotsDir, since
	if req.BrowserConfigDir == "" {
		req.BrowserConfigDir = job.Dir
	}
	if job.Scan != nil {
		repo, serr := job.Scan(wt)
		if serr != nil {
			return out, &AuditError{Stage: AuditStageFire, Err: serr}
		}
		req.Repo = repo
	}
	out.Request = req

	fctx := ctx
	if job.Timeout > 0 {
		var cancel context.CancelFunc
		fctx, cancel = context.WithTimeoutCause(ctx, job.Timeout, ErrAuditTimeout)
		defer cancel()
	}
	audit, tr, err := job.Fire(fctx, req)
	out.Transcript = tr
	if err != nil {
		if ctx.Err() == nil && errors.Is(context.Cause(fctx), ErrAuditTimeout) {
			err = fmt.Errorf("%w after %s: %w", ErrAuditTimeout, job.Timeout, err)
		}
		return out, &AuditError{Stage: AuditStageFire, Err: err}
	}
	// What sc checked out is the commit, whatever the report says.
	audit.Commit = tip.SHA
	out.Audit = audit
	return out, nil
}

// AuditRecord is one accepted audit as it is written to audit.json.
type AuditRecord struct {
	// Audit is the audit's number in its run; zero for an on-demand one.
	Audit int `json:"audit,omitempty"`
	// Run is the run it belongs to; empty for an on-demand one.
	Run domain.RunID `json:"run,omitempty"`
	// At is when it finished.
	At time.Time `json:"at"`
	// Commit is the commit that was audited, on Branch.
	Commit string `json:"commit"`
	Branch string `json:"branch,omitempty"`
	// Viewports are the sizes the app was looked at in.
	Viewports []string `json:"viewports"`
	// Outcome is filed or clean.
	Outcome events.UXAuditOutcome `json:"outcome"`
	// Filed maps the key of each proposed bead to the bead filed for it;
	// empty when nothing was filed.
	Filed map[string]domain.BeadID `json:"filed,omitempty"`
	// Report is the steward's report.
	Report domain.UXAudit `json:"report"`
}

// WriteAuditFiles writes audit.json and audit.md into dir, beside the shots
// directory.
func WriteAuditFiles(dir string, rec AuditRecord) error {
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, runDirPerm); err != nil {
		return err
	}
	if err := config.WriteAtomic(filepath.Join(dir, AuditJSONName), append(data, '\n'), runFilePerm); err != nil {
		return err
	}
	return config.WriteAtomic(filepath.Join(dir, AuditMarkdownName), []byte(AuditMarkdown(rec)), runFilePerm)
}

// AuditMarkdown renders an audit as a page a person can read.
func AuditMarkdown(rec AuditRecord) string {
	a := rec.Report
	var b strings.Builder
	title := "UX audit"
	if rec.Audit > 0 {
		title += " " + strconv.Itoa(rec.Audit)
	}
	fmt.Fprintf(&b, "# %s\n\n", title)
	fmt.Fprintf(&b, "- Commit: `%s`", rec.Commit)
	if rec.Branch != "" {
		fmt.Fprintf(&b, " (%s)", rec.Branch)
	}
	fmt.Fprintf(&b, "\n- Finished: %s\n- Viewports: %s\n", rec.At.UTC().Format(time.RFC3339), strings.Join(rec.Viewports, ", "))
	if rec.Run != "" {
		fmt.Fprintf(&b, "- Run: %s\n", rec.Run)
	}
	fmt.Fprintf(&b, "- Screenshots: `%s/`\n\n%s\n", AuditShotsDirName, strings.TrimSpace(a.Summary))

	b.WriteString("\n## Screens\n\n| Screen | Path | Assessment | Visible actions | Purpose |\n|---|---|---|---|---|\n")
	for _, s := range a.Screens {
		fmt.Fprintf(&b, "| %s (`%s`) | `%s` | %s | %d | %s |\n",
			mdCell(s.Title), s.ID, mdCell(s.URL), s.Assessment, s.VisibleActions, mdCell(s.Purpose))
	}

	b.WriteString("\n## Findings\n\n")
	if len(a.Findings) == 0 {
		b.WriteString("None.\n")
	}
	for _, f := range a.Findings {
		fmt.Fprintf(&b, "- **%s** (%s, %s, on `%s`): %s Screenshots: %s.\n", f.ID, f.Severity, f.Principle, f.Screen,
			strings.TrimSpace(f.Evidence), mdNames(f.Screenshots))
	}

	b.WriteString("\n## Proposed beads\n\n")
	if len(a.Beads) == 0 {
		b.WriteString("None: nothing is overloaded.\n")
	}
	for _, pb := range a.Beads {
		head := pb.Title
		if id := rec.Filed[pb.Key]; id != "" {
			head += " (" + string(id) + ")"
		}
		fmt.Fprintf(&b, "### %s\n\nAnswers %s.", head, strings.Join(pb.Findings, ", "))
		if d := strings.TrimSpace(pb.Description); d != "" {
			b.WriteString(" " + d)
		}
		b.WriteString("\n\nPreserves:\n\n")
		for _, p := range pb.Preserves {
			fmt.Fprintf(&b, "- %s. Now: %s. After: %s.\n", strings.TrimRight(strings.TrimSpace(p.Capability), "."),
				strings.TrimRight(strings.TrimSpace(p.Now), "."), strings.TrimRight(strings.TrimSpace(p.After), "."))
		}
		b.WriteString("\nAcceptance:\n\n")
		for _, c := range pb.Acceptance {
			fmt.Fprintf(&b, "- %s\n", strings.TrimSpace(c))
		}
		b.WriteString("\n")
	}

	b.WriteString("\n## Placement rules\n\n")
	if len(a.Rules) == 0 {
		b.WriteString("None.\n")
	}
	for _, r := range a.Rules {
		fmt.Fprintf(&b, "- **%s**: %s\n", strings.TrimSpace(r.Surface), strings.TrimSpace(r.Rule))
	}
	return b.String()
}

// mdCell keeps one value inside one table cell.
func mdCell(s string) string {
	return strings.ReplaceAll(strings.Join(strings.Fields(s), " "), "|", "\\|")
}

// mdNames renders file names as code.
func mdNames(names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = "`" + n + "`"
	}
	return strings.Join(out, ", ")
}

// auditDigest is one audit in a paragraph, for the next audit's prompt.
func auditDigest(n int, a domain.UXAudit) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Audit %d of commit %s. %s", n, a.Commit, strings.TrimSpace(a.Summary))
	for _, s := range a.Screens {
		fmt.Fprintf(&b, "\n- screen %s (%s): %s, %d visible actions", s.ID, s.URL, s.Assessment, s.VisibleActions)
	}
	for _, f := range a.Findings {
		fmt.Fprintf(&b, "\n- %s, %s, %s, on %s: %s", f.ID, f.Severity, f.Principle, f.Screen, strings.TrimSpace(f.Evidence))
	}
	for _, pb := range a.Beads {
		fmt.Fprintf(&b, "\n- proposed: %s", strings.TrimSpace(pb.Title))
	}
	s := b.String()
	if len(s) > auditPreviousLimit {
		s = strings.ToValidUTF8(s[:auditPreviousLimit], "") + " …"
	}
	return s
}

// AuditState is the steward's durable state for one repository:
// <repo state dir>/ux/state.json. It outlives runs, so a new run does not
// audit a product that was audited an hour ago, and a resumed run keeps a
// back-off it had earned.
type AuditState struct {
	// Schema is the layout version.
	Schema int `json:"schema"`
	// Last is the last audit whose report was accepted; nil until one was.
	Last *AuditStateLast `json:"last,omitempty"`
	// Failures is how many audits in a row have ended without an accepted
	// report since then, NextAt the earliest time the next may start, and
	// LastError why the last of them failed.
	Failures  int       `json:"failures,omitempty"`
	NextAt    time.Time `json:"next_at,omitzero"`
	LastError string    `json:"last_error,omitempty"`
}

// AuditStateLast is the last accepted audit.
type AuditStateLast struct {
	// At is when it finished and Commit what it audited.
	At     time.Time `json:"at"`
	Commit string    `json:"commit"`
	// Run and Number say which audit of which run it was.
	Run    domain.RunID `json:"run,omitempty"`
	Number int          `json:"number,omitempty"`
	// Outcome, Screens, Findings and Beads are its result in numbers.
	Outcome  events.UXAuditOutcome `json:"outcome"`
	Screens  int                   `json:"screens"`
	Findings int                   `json:"findings"`
	Beads    int                   `json:"beads"`
	// Digest is the audit in a paragraph, for the next audit's prompt.
	Digest string `json:"digest,omitempty"`
	// Assessed are its screens with their counts and assessments, for the
	// steward's reviews of product-owner plans. A state file written before
	// plan reviews existed has none.
	Assessed []domain.UXScreen `json:"assessed,omitempty"`
	// Closed are the beads of Run that were already closed when it
	// finished: "closed since the last audit" is every closed bead that is
	// not one of these.
	Closed []domain.BeadID `json:"closed,omitempty"`
}

// AuditStatePath is where the state of the repository whose state
// directory is stateDir is kept.
func AuditStatePath(stateDir string) string {
	return filepath.Join(stateDir, UXDirName, AuditStateFileName)
}

// LoadAuditState reads the state file. A file that is not there is a
// repository that was never audited.
func LoadAuditState(path string) (AuditState, error) {
	data, err := os.ReadFile(path) //nolint:gosec // sc's own state file
	if errors.Is(err, os.ErrNotExist) {
		return AuditState{Schema: auditStateSchema}, nil
	}
	if err != nil {
		return AuditState{}, err
	}
	var st AuditState
	if err := json.Unmarshal(data, &st); err != nil {
		return AuditState{}, fmt.Errorf("%s: %w", path, err)
	}
	st.Schema = auditStateSchema
	return st, nil
}

// SaveAuditState writes the state file atomically.
func SaveAuditState(path string, st AuditState) error {
	st.Schema = auditStateSchema
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), runDirPerm); err != nil {
		return err
	}
	return config.WriteAtomic(path, append(data, '\n'), runFilePerm)
}

// auditBackoff is the wait after the nth audit in a row that failed: the
// least interval between audits, doubled per failure after the first, up to
// the cap.
func auditBackoff(interval time.Duration, failures int, maxBackoff time.Duration) time.Duration {
	if interval <= 0 {
		interval = config.DefaultStewardAuditMinInterval
	}
	if maxBackoff <= 0 {
		maxBackoff = DefaultMaxAuditBackoff
	}
	d := interval
	for i := 1; i < failures && d < maxBackoff; i++ {
		d *= 2
	}
	return min(d, maxBackoff)
}

// AuditRunner fires the steward for one audit of a run. It is the seam
// between the audit loop and the agent supervisor; a test substitutes a
// function.
type AuditRunner interface {
	// RunAudit runs the firing's agent with req and returns its accepted
	// report.
	RunAudit(ctx context.Context, f Firing, req agents.AuditRequest) (domain.UXAudit, agents.Transcript, error)
}

// AuditRunnerFunc adapts a function to [AuditRunner].
type AuditRunnerFunc func(ctx context.Context, f Firing, req agents.AuditRequest) (domain.UXAudit, agents.Transcript, error)

// RunAudit implements [AuditRunner].
func (fn AuditRunnerFunc) RunAudit(ctx context.Context, f Firing, req agents.AuditRequest) (domain.UXAudit, agents.Transcript, error) {
	return fn(ctx, f, req)
}

// SupervisorAuditRunner fires the steward through the agent supervisor, so
// an audit gets the crash retries, the rate-limit back-off, the credits
// handling and the cartridge selection every other firing gets. The
// supervisor resolves the tool policy from the role and the task, so a
// cartridge that cannot be handed a browser refuses the firing before a
// session starts: an audit never runs without one.
//
// The firing names no worktree of the supervisor's kind. The copy being
// audited is not a bead's worktree, so the session keeps the working
// directory its builder chose, and the read-only bd shim comes with the
// request ([agents.AuditRequest.UseShim]).
//
// usage, when set, hears what every session spent, the failed ones too.
func SupervisorAuditRunner(s *Supervisor, usage func(cartridge.Usage)) AuditRunner {
	spent := func(tr agents.Transcript) {
		if usage != nil && UsageReported(tr.Usage) {
			usage(tr.Usage)
		}
	}
	return AuditRunnerFunc(func(ctx context.Context, f Firing, req agents.AuditRequest) (domain.UXAudit, agents.Transcript, error) {
		if s == nil {
			return domain.UXAudit{}, agents.Transcript{}, ErrAuditIncomplete
		}
		audit, tr, err := FireAgent[domain.UXAudit](ctx, s, AgentFiring{
			Agent:   f.Agent,
			Task:    events.TaskAudit,
			Update:  f.Update,
			NoLease: true,
			Spent:   spent,
			Build: func(_ context.Context, fc FiringContext) (agents.AgentRun, error) {
				return AuditAgentRun(fc, f.Run, req)
			},
		})
		if err == nil {
			spent(tr)
		}
		return audit, tr, err
	})
}

// AuditAgentRun assembles the agent run of one audit attempt: the audit
// prompt, the browse tool policy with its browser, and the `ux_audit`
// contract with [agents.AuditCheck], so a report that breaks a rule is
// retried inside the firing with the reasons.
func AuditAgentRun(fc FiringContext, r *Run, req agents.AuditRequest) (agents.AgentRun, error) {
	req.AgentID = fc.Agent.ID
	if req.Timeout <= 0 {
		req.Timeout = fc.Timeout
	}
	req.Env = mergeEnv(req.Env, fc.Env)
	spec, _, err := agents.AuditRunSpec(req)
	if err != nil && !errors.Is(err, agents.ErrPromptOverBudget) {
		return agents.AgentRun{}, err
	}
	runDir := ""
	if r != nil {
		if err != nil {
			r.Warn(SourceSteward, "the audit prompt is over its token budget; firing it anyway", err)
		}
		runDir = r.Dir()
	}
	return agents.AgentRun{
		Cartridge: fc.Cartridge,
		Spec:      spec,
		Message:   domain.MessageUXAudit,
		Check:     agents.AuditCheck(req),
		Agent:     fc.Agent,
		Task:      events.TaskAudit,
		Run:       fc.Run,
		RunDir:    runDir,
	}, nil
}

// AuditPoster records the audit on the run epic; *beads.Client.
type AuditPoster interface {
	PostMessage(ctx context.Context, id domain.BeadID, actor string, msg any) (beads.Message, error)
}

// AuditorOptions configures [NewAuditor]. Config, Runner, Applier, Beads,
// Serving and Copier are what a real run needs.
type AuditorOptions struct {
	// Config is the run's configuration: the mode, the repository and the
	// [steward] table all come from it. Required.
	Config *config.RunConfig
	// Runner fires the steward; see [SupervisorAuditRunner].
	Runner AuditRunner
	// Applier files the beads of an accepted audit; *beads.Client.
	Applier agents.PlanApplier
	// Poster records the audit on the run epic; nil records nothing.
	Poster AuditPoster
	// Beads lists the run's beads.
	Beads BeadSource
	// Serving serves the app; the run's one [AppServer].
	Serving AppServing
	// Copier makes the copy of the default branch; see [GitAuditCopier].
	Copier AuditCopier
	// StatePath is the steward's state file; empty means the one of the
	// repository's state directory ([AuditStatePath]).
	StatePath string
	// PlacementRulesPath is the stored set of placement rules: every audit
	// is given the set in force, and an accepted audit replaces it. Empty
	// means the one of the repository's state directory
	// ([PlacementRulesPath]).
	PlacementRulesPath string
	// Filter is the run's secrets filter: the scan of the copy and the
	// steward's report both go through it. Nil means the built-in patterns.
	Filter *agents.SecretFilter
	// Scan tunes the scan of the copy.
	Scan prompt.ScanOptions
	// Rules and Vibes are the run's documents; nil means "load them from
	// the effective configuration".
	Rules []prompt.Doc
	Vibes []prompt.Doc
	// Shim installs the read-only bd shim the steward's shell is given; nil
	// means [InstallPlanShim]. NoShim fires without one, for a caller that
	// has no bd at all.
	Shim        PlanShimInstaller
	ShimOptions beads.ShimOptions
	NoShim      bool
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// MaxBackoff caps the wait after failed audits; zero means
	// [DefaultMaxAuditBackoff].
	MaxBackoff time.Duration
	// Logger receives one line per decision; nil means the run's.
	Logger *slog.Logger
}

// StewardStatus is a snapshot of the audit loop, for `sc status`.
type StewardStatus struct {
	// Audits is how many audits this run has started.
	Audits int `json:"audits,omitempty"`
	// Running is true while one is under way.
	Running bool `json:"running,omitempty"`
	// LastAt, LastOutcome, Screens, Findings and Beads describe the last
	// audit that ended, in this run or an earlier one.
	LastAt      time.Time             `json:"last_at,omitzero"`
	LastOutcome events.UXAuditOutcome `json:"last_outcome,omitempty"`
	Screens     int                   `json:"screens,omitempty"`
	Findings    int                   `json:"findings,omitempty"`
	Beads       int                   `json:"beads,omitempty"`
	// Failures is how many audits in a row have failed or been rejected,
	// and NextAt the earliest time the next may start because of them.
	Failures int       `json:"failures,omitempty"`
	NextAt   time.Time `json:"next_at,omitzero"`
	// Waiting says what the next audit is waiting for; empty when one is
	// due or running.
	Waiting string `json:"waiting,omitempty"`
	// LastError is why the last failed audit failed.
	LastError string `json:"last_error,omitempty"`
	// NoAudits is set when the run makes no audits (`steward.audit_every`
	// is 0) and the entry is here for the plan reviews alone.
	NoAudits bool `json:"no_audits,omitempty"`
	// PlanReviews, PlanRevisions and Vetoed count the steward's reviews of
	// product-owner plans in this run: the reviews made, the times a review
	// sent a plan back to the product owner, and the beads the veto
	// dropped. Folded in with [RunVitals.WithPlanReviews].
	PlanReviews   int `json:"plan_reviews,omitempty"`
	PlanRevisions int `json:"plan_revisions,omitempty"`
	Vetoed        int `json:"vetoed,omitempty"`
}

// StewardReporter is the part of [Auditor] the vitals read.
type StewardReporter interface {
	// Status is the audit loop's snapshot; ok is false when the run makes
	// no audits, and then there is nothing to show.
	Status() (st StewardStatus, ok bool)
}

// Auditor is a run's audit loop: a [WorkSource] that asks for the steward
// when an audit is due, and the [Firer] that carries the audit out. Obtain
// one with [NewAuditor]; all methods are safe for concurrent use.
type Auditor struct {
	opts AuditorOptions
	cfg  *config.RunConfig
	st   config.Steward

	mu      sync.Mutex
	run     *Run
	running bool
	seq     int // the number of the last audit this run started
	seqInit bool
	audits  int
	state   AuditState
	loaded  bool
	waiting string
	// last is the last audit that ended in this process, whatever its
	// outcome; the state file only remembers accepted ones.
	last *events.UXAuditFinished

	beadsAt   time.Time
	beadsList []domain.Bead
	beadsErr  string

	docsMu   sync.Mutex
	docsDone bool
	rules    []prompt.Doc
	vibes    []prompt.Doc

	shimMu    sync.Mutex
	shim      beads.Shim
	shimReady bool

	// placement reads the stored placement rules for every audit.
	placement *PlacementRuleReader
}

// NewAuditor builds the audit loop of a run.
func NewAuditor(opts AuditorOptions) (*Auditor, error) {
	if opts.Config == nil || opts.Config.Effective == nil {
		return nil, ErrNoPlanConfig
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Shim == nil {
		opts.Shim = InstallPlanShim
	}
	if opts.StatePath == "" {
		opts.StatePath = AuditStatePath(config.StateDir(opts.Config.Run.RepoPath))
	}
	if opts.PlacementRulesPath == "" {
		opts.PlacementRulesPath = PlacementRulesPath(config.StateDir(opts.Config.Run.RepoPath))
	}
	a := &Auditor{opts: opts, cfg: opts.Config, st: opts.Config.Effective.Steward}
	a.placement = NewPlacementRuleReader(opts.PlacementRulesPath, opts.Filter, a.warn)
	return a, nil
}

// Attach gives the auditor its run.
func (a *Auditor) Attach(r *Run) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r != nil {
		a.run = r
	}
}

// Enabled reports whether this run makes audits at all: the steward is on,
// the run is autopilot, and `steward.audit_every` is not zero.
func (a *Auditor) Enabled() bool {
	return a != nil && a.st.Enabled && a.st.AuditEvery > 0 && a.cfg.Run.Mode == domain.RunModeAutopilot
}

// Status implements [StewardReporter].
func (a *Auditor) Status() (StewardStatus, bool) {
	if !a.Enabled() {
		return StewardStatus{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.loadLocked()
	st := StewardStatus{
		Audits: a.audits, Running: a.running, Failures: a.state.Failures,
		NextAt: a.state.NextAt, LastError: a.state.LastError,
	}
	if !a.running {
		st.Waiting = a.waiting
	}
	switch {
	case a.last != nil:
		st.LastAt, st.LastOutcome = a.last.Time, a.last.Outcome
		st.Screens, st.Findings, st.Beads = a.last.Screens, a.last.Findings, a.last.Beads
	case a.state.Last != nil:
		l := a.state.Last
		st.LastAt, st.LastOutcome, st.Screens, st.Findings, st.Beads = l.At, l.Outcome, l.Screens, l.Findings, l.Beads
	}
	return st, true
}

// host returns the run, if one has been attached.
func (a *Auditor) host() *Run {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.run
}

func (a *Auditor) logger() *slog.Logger {
	if a.opts.Logger != nil {
		return a.opts.Logger
	}
	if r := a.host(); r != nil {
		return r.Log()
	}
	return slog.Default()
}

// warn publishes a steward warning on the run, or logs it when there is no
// run yet.
func (a *Auditor) warn(message string, err error) {
	if r := a.host(); r != nil {
		r.Warn(SourceSteward, message, err)
		return
	}
	a.logger().Warn(message, slog.Any("err", err), slog.String("source", SourceSteward))
}

// loadLocked reads the state file once. A file that cannot be read is
// reported and treated as "never audited": the cost is one audit too many,
// never a run that will not start.
func (a *Auditor) loadLocked() {
	if a.loaded {
		return
	}
	a.loaded = true
	st, err := LoadAuditState(a.opts.StatePath)
	if err != nil {
		go a.warn("could not read the UX steward's state; this repository is treated as never audited", err)
		st = AuditState{Schema: auditStateSchema}
	}
	a.state = st
}

// seqLocked is the number of the last audit of this run, counted from the
// directories on disk so a resumed run goes on from where it stopped.
func (a *Auditor) seqLocked() int {
	if a.seqInit || a.run == nil {
		return a.seq
	}
	a.seqInit = true
	entries, _ := os.ReadDir(filepath.Join(a.run.Dir(), UXDirName, AuditsDirName))
	for _, e := range entries {
		if n, err := strconv.Atoi(e.Name()); err == nil && n > a.seq {
			a.seq = n
		}
	}
	return a.seq
}

// auditDemand is the run's audit demand. Its key is stable, so the
// scheduler never runs two.
func auditDemand(n int) Demand {
	return Demand{
		Kind: DemandAudit, Task: events.TaskAudit, Claim: ClaimNone,
		Agent: domain.AgentID("steward-audit-" + strconv.Itoa(n)),
	}
}

// Demands implements [WorkSource]: it offers the audit demand when an audit
// is due. All of these must hold: the run makes audits ([Auditor.Enabled]);
// none is running; no back-off is in force; the run has its epic, which is
// where an audit's beads go; either no audit has ever finished for this
// repository, or at least `audit_every` work beads have closed and
// `audit_min_interval` has passed since the last one finished; and fewer
// than twice `max_beads_per_audit` beads the steward filed are still not
// closed.
func (a *Auditor) Demands(ctx context.Context) ([]Demand, error) {
	if !a.Enabled() {
		return nil, nil
	}
	// The run's epic is read before the auditor's lock is taken, never
	// under it: the run holds its own lock while it asks the auditor for
	// its status (RunVitals.WithSteward, when it persists state.json), so
	// asking the run for anything with a.mu held deadlocks the two.
	a.mu.Lock()
	run := a.run
	a.mu.Unlock()
	var epic domain.BeadID
	if run != nil {
		epic = run.Epic()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running {
		// Still outstanding; the scheduler recognises the key.
		return []Demand{auditDemand(a.seqLocked())}, nil
	}
	if a.run == nil {
		return nil, nil
	}
	a.loadLocked()
	now := a.opts.Now()
	wait := func(format string, args ...any) ([]Demand, error) {
		a.waiting = fmt.Sprintf(format, args...)
		return nil, nil
	}
	if !a.state.NextAt.IsZero() && now.Before(a.state.NextAt) {
		return wait("backing off until %s after %s", a.state.NextAt.UTC().Format(time.RFC3339),
			planCount(a.state.Failures, "failed audit"))
	}
	if epic == "" {
		return wait("the run's first plan, which makes the epic an audit files its beads under")
	}
	last := a.state.Last
	if last != nil {
		if due := last.At.Add(a.st.AuditMinInterval.Duration()); now.Before(due) {
			return wait("%s since the last audit (steward.audit_min_interval); not before %s",
				a.st.AuditMinInterval, due.UTC().Format(time.RFC3339))
		}
	}
	list, err := a.beadsLocked(ctx, now)
	if err != nil {
		return wait("the run's beads, which could not be listed: %v", err)
	}
	open, limit := 0, 2*a.st.MaxBeadsPerAudit
	for _, b := range list {
		if StewardFiled(b) && b.State != domain.BeadStateClosed {
			open++
		}
	}
	if open >= limit {
		return wait("%d of its own beads are still not closed (the limit is %d, twice steward.max_beads_per_audit)", open, limit)
	}
	if last != nil {
		if closed := len(a.closedSince(list)); closed < a.st.AuditEvery {
			return wait("%d more closed beads (%d of %d since the last audit, steward.audit_every)",
				a.st.AuditEvery-closed, closed, a.st.AuditEvery)
		}
	}
	a.waiting = ""
	return []Demand{auditDemand(a.seqLocked() + 1)}, nil
}

// beadsLocked lists the run's beads, at most every auditBeadsEvery: the
// work source is asked on every tick, and an audit that is hours away is no
// reason to ask bd every second.
func (a *Auditor) beadsLocked(ctx context.Context, now time.Time) ([]domain.Bead, error) {
	if a.opts.Beads == nil {
		return nil, nil
	}
	if !a.beadsAt.IsZero() && now.Sub(a.beadsAt) < auditBeadsEvery && now.Sub(a.beadsAt) >= 0 {
		if a.beadsErr != "" {
			return nil, errors.New(a.beadsErr)
		}
		return a.beadsList, nil
	}
	list, err := a.opts.Beads(ctx)
	a.beadsAt = now
	if err != nil {
		if a.beadsErr != err.Error() {
			go a.warn("could not list the run's beads to decide whether a UX audit is due", err)
		}
		a.beadsErr, a.beadsList = err.Error(), nil
		return nil, err
	}
	a.beadsErr, a.beadsList = "", list
	return list, nil
}

// closedSince returns the work beads of list that have closed since the
// last accepted audit: every closed one the state does not already name.
// The caller holds the lock.
func (a *Auditor) closedSince(list []domain.Bead) []domain.Bead {
	seen := map[domain.BeadID]bool{}
	if l := a.state.Last; l != nil && l.Run == a.cfg.Run.ID {
		for _, id := range l.Closed {
			seen[id] = true
		}
	}
	var out []domain.Bead
	for _, b := range list {
		if b.State == domain.BeadStateClosed && !planInfrastructure(b) && !seen[b.ID] {
			out = append(out, b)
		}
	}
	return out
}

// Fire implements [Firer] for the audit demand: it carries out one audit
// and records what came of it. A failed audit is an error here, which the
// scheduler reports as a failed agent; it never fails the run, and the
// next audit waits out a back-off.
func (a *Auditor) Fire(ctx context.Context, f Firing) (FireResult, error) {
	if f.Demand.Kind != DemandAudit {
		return FireResult{}, fmt.Errorf("%w: %s (agent %s)", ErrNotAnAuditDemand, f.Demand.Kind, f.Agent.ID)
	}
	a.mu.Lock()
	if f.Run != nil && a.run == nil {
		a.run = f.Run
	}
	a.loadLocked()
	n := a.seqLocked() + 1
	if stale := f.Demand.Agent != "" && f.Demand.Agent != auditDemand(n).Agent; stale || a.running {
		// The scheduler gathered this demand while an audit was running
		// (Demands re-offers it under its key) and reserved it once that
		// audit had ended: it names an audit that has already been made.
		// Firing it would start a second audit at once, outside the
		// cadence. Nothing is fired, so nothing is announced: marking the
		// agent as the firer's own keeps the scheduler from publishing a
		// spawn and an end for it.
		a.mu.Unlock()
		a.logger().Debug("ignored a stale UX audit demand", slog.String("agent", f.Demand.Agent.String()),
			slog.Int("next", n))
		if f.Update != nil {
			f.Update(f.Agent)
		}
		return FireResult{}, nil
	}
	a.seq, a.running = n, true
	a.audits++
	a.mu.Unlock()
	a.vitalsChanged()

	rec, err := a.audit(ctx, f, n)
	a.finish(ctx, f, n, rec, err)

	res := FireResult{Produced: domain.MessageUXAudit}
	if err != nil {
		res.Produced, res.Failure = "", agents.FailureOf(err)
		return res, err
	}
	return res, nil
}

// audit is one audit from the copy to the filed beads.
func (a *Auditor) audit(ctx context.Context, f Firing, n int) (AuditRecord, error) {
	r := a.host()
	if r == nil || a.opts.Runner == nil || a.opts.Applier == nil {
		return AuditRecord{}, ErrAuditIncomplete
	}
	dir := filepath.Join(r.Dir(), UXDirName, AuditsDirName, strconv.Itoa(n))
	a.sweep(ctx, r, n)

	req, err := a.request(ctx, f, n)
	if err != nil {
		return AuditRecord{}, &AuditError{Stage: AuditStageFire, Err: err}
	}
	out, err := RunAudit(ctx, AuditJob{
		Request: req, Dir: dir, Copier: a.opts.Copier, Serving: a.opts.Serving,
		Fire: func(ctx context.Context, req agents.AuditRequest) (domain.UXAudit, agents.Transcript, error) {
			return a.opts.Runner.RunAudit(ctx, f, req)
		},
		Scan: func(dir string) (prompt.RepoContext, error) {
			opts := a.opts.Scan
			if opts.CheckCommand == "" {
				opts.CheckCommand = a.cfg.Effective.CheckCommand
			}
			return a.opts.Filter.Scan(dir, opts)
		},
		Timeout: a.st.AuditTimeout.Duration(),
		Logger:  a.logger(),
		OnCleanupError: func(dir string, err error) {
			a.warn("could not remove the UX audit's copy of the default branch at "+dir, err)
		},
	})
	rec := AuditRecord{
		Audit: n, Run: a.cfg.Run.ID, At: a.opts.Now(), Commit: out.Commit, Branch: out.Tip.Branch,
		Viewports: append([]string(nil), a.st.Viewports...),
	}
	if err != nil {
		return rec, err
	}
	// A credential the steward read off a screen and repeated is masked
	// before the report goes anywhere: the beads, the epic, the files.
	audit := out.Audit
	if masked, ok := a.opts.Filter.Message(audit).(domain.UXAudit); ok {
		audit = masked
	}
	rec.Report, rec.Outcome = audit, events.UXAuditClean

	if len(audit.Beads) > 0 {
		res, cerr := agents.CreateAuditBeads(ctx, a.opts.Applier, out.Request, audit, r.Epic())
		if cerr != nil {
			return rec, &AuditError{Stage: AuditStageFire, Err: cerr}
		}
		if res.EpicCreated && res.Epic != "" {
			if serr := r.SetEpic(res.Epic); serr != nil {
				a.warn("could not record the run epic "+string(res.Epic), serr)
			}
		}
		rec.Filed, rec.Outcome = res.IDs, events.UXAuditFiled
	}
	// The audit is accepted: its rules replace the stored set, empty or
	// not, cleaned the way ValidateAudit bounded them.
	if serr := SavePlacementRules(a.opts.PlacementRulesPath, PlacementRulesFile{
		UpdatedAt: a.opts.Now(), Run: a.cfg.Run.ID, Audit: n, Commit: rec.Commit,
		Rules: agents.CleanPlacementRules(a.opts.Filter, audit.Rules),
	}); serr != nil {
		a.warn("could not save the UX placement rules to "+a.opts.PlacementRulesPath, serr)
	}
	if werr := WriteAuditFiles(dir, rec); werr != nil {
		a.warn("could not write the UX audit's report into "+dir, werr)
	}
	if epic := r.Epic(); epic != "" && a.opts.Poster != nil {
		if _, perr := a.opts.Poster.PostMessage(ctx, epic, beads.ActorFor(f.Agent.ID), audit); perr != nil {
			a.warn("could not record the UX audit on the run epic "+string(epic), perr)
		}
	}
	return rec, nil
}

// sweep removes what an audit that was killed with its run left behind: a
// copy of the default branch still registered with git.
func (a *Auditor) sweep(ctx context.Context, r *Run, n int) {
	if a.opts.Copier == nil {
		return
	}
	base := filepath.Join(r.Dir(), UXDirName, AuditsDirName)
	entries, _ := os.ReadDir(base)
	for _, e := range entries {
		if k, err := strconv.Atoi(e.Name()); err != nil || k >= n {
			continue
		}
		wt := filepath.Join(base, e.Name(), AuditWorktreeDirName)
		if _, err := os.Lstat(wt); err != nil {
			continue
		}
		if err := a.opts.Copier.Remove(ctx, wt); err != nil {
			a.warn("could not remove the UX audit's copy of the default branch at "+wt, err)
		}
	}
}

// request assembles what the steward is given, apart from what only the
// audit itself knows (the copy, the URL, the screenshots).
func (a *Auditor) request(ctx context.Context, f Firing, n int) (agents.AuditRequest, error) {
	rules, vibes, err := a.docs()
	if err != nil {
		return agents.AuditRequest{}, err
	}
	flows, err := prompt.LoadDocs(a.st.Flows)
	if err != nil {
		return agents.AuditRequest{}, fmt.Errorf("steward.flows: %w", err)
	}
	principles, err := prompt.LoadDocs(a.st.Principles)
	if err != nil {
		return agents.AuditRequest{}, fmt.Errorf("steward.principles: %w", err)
	}
	var list []domain.Bead
	if a.opts.Beads != nil {
		if list, err = a.opts.Beads(ctx); err != nil {
			return agents.AuditRequest{}, fmt.Errorf("listing the run's beads: %w", err)
		}
	}
	a.mu.Lock()
	a.beadsAt, a.beadsList, a.beadsErr = a.opts.Now(), list, ""
	closed := a.closedSince(list)
	previous := ""
	if a.state.Last != nil {
		previous = a.state.Last.Digest
	}
	a.mu.Unlock()

	req := agents.AuditRequest{
		Run: a.cfg.Run.ID, AgentID: f.Agent.ID, Audit: n,
		Rules: rules, Vibes: vibes, Principles: principles, Flows: flows,
		Previous:       previous,
		Viewports:      append([]string(nil), a.st.Viewports...),
		MaxBeads:       a.st.MaxBeadsPerAudit,
		BrowserCommand: append([]string(nil), a.st.BrowserCommand...),
		Model:          a.cfg.Cartridge.Model,
		Timeout:        a.st.AuditTimeout.Duration(),
		// Read now, for this audit: the set an earlier audit stored.
		PlacementRules: a.placement.Rules(),
		Filter:         a.opts.Filter,
	}
	for _, b := range closed {
		req.ClosedSince = append(req.ClosedSince, b.Title)
	}
	for _, b := range list {
		if !planInfrastructure(b) && b.State != domain.BeadStateClosed {
			req.OpenBeads = append(req.OpenBeads, a.opts.Filter.Bead(b))
		}
	}
	if !a.opts.NoShim {
		shim, err := a.auditShim(ctx)
		if err != nil {
			return agents.AuditRequest{}, err
		}
		req.UseShim(shim)
	}
	return req, nil
}

// docs loads the run's rules and vibes once.
func (a *Auditor) docs() ([]prompt.Doc, []prompt.Doc, error) {
	a.docsMu.Lock()
	defer a.docsMu.Unlock()
	if a.docsDone {
		return a.rules, a.vibes, nil
	}
	rules, vibes := a.opts.Rules, a.opts.Vibes
	if rules == nil {
		loaded, err := prompt.LoadDocs(a.cfg.Effective.Rules)
		if err != nil {
			return nil, nil, fmt.Errorf("rules: %w", err)
		}
		rules = loaded
	}
	if vibes == nil {
		loaded, err := prompt.LoadDocs(a.cfg.Effective.Vibes)
		if err != nil {
			return nil, nil, fmt.Errorf("vibes: %w", err)
		}
		vibes = loaded
	}
	a.rules, a.vibes, a.docsDone = rules, vibes, true
	return rules, vibes, nil
}

// auditShim installs the read-only bd shim the steward's shell gets, once.
func (a *Auditor) auditShim(ctx context.Context) (beads.Shim, error) {
	a.shimMu.Lock()
	defer a.shimMu.Unlock()
	if a.shimReady {
		return a.shim, nil
	}
	r := a.host()
	if r == nil {
		return beads.Shim{}, ErrAuditIncomplete
	}
	dir := filepath.Join(r.Dirs().Shims, AuditShimDirName)
	shim, err := a.opts.Shim(ctx, dir, a.cfg.Run.RepoPath, a.opts.ShimOptions)
	if err != nil {
		return beads.Shim{}, fmt.Errorf("installing the read-only bd shim in %s: %w", dir, err)
	}
	a.shim, a.shimReady = shim, true
	return shim, nil
}

// AuditShimDirName is the directory of the steward's read-only bd shim
// under the run's shim directory.
const AuditShimDirName = "steward"

// finish records how an audit ended: the state file, the event, the
// warning for one that failed, and the vitals.
func (a *Auditor) finish(ctx context.Context, f Firing, n int, rec AuditRecord, err error) {
	now := a.opts.Now()
	ev := events.UXAuditFinished{
		Audit: n, Agent: f.Agent.ID, Commit: rec.Commit, Outcome: rec.Outcome,
		Screens: len(rec.Report.Screens), Findings: len(rec.Report.Findings), Beads: len(rec.Filed),
	}
	stopped := ctx.Err() != nil

	a.mu.Lock()
	a.running = false
	var nextAt time.Time
	failures := 0
	switch {
	case err == nil:
		var closed []domain.BeadID
		for _, b := range a.beadsList {
			if b.State == domain.BeadStateClosed && !planInfrastructure(b) {
				closed = append(closed, b.ID)
			}
		}
		sort.Slice(closed, func(i, j int) bool { return closed[i] < closed[j] })
		a.state = AuditState{Last: &AuditStateLast{
			At: now, Commit: rec.Commit, Run: a.cfg.Run.ID, Number: n, Outcome: rec.Outcome,
			Screens: ev.Screens, Findings: ev.Findings, Beads: ev.Beads,
			Digest: auditDigest(n, rec.Report), Closed: closed,
			Assessed: append([]domain.UXScreen(nil), rec.Report.Screens...),
		}}
		// The beads just filed are in bd now, and the next decision should
		// see them.
		a.beadsAt = time.Time{}
	case stopped:
		// The run is stopping: that says nothing about whether an audit
		// can succeed, so it earns no back-off.
		ev.Outcome, ev.Err = events.UXAuditFailed, err.Error()
	default:
		ev.Outcome, ev.Err = events.UXAuditFailed, err.Error()
		if errors.Is(err, agents.ErrAuditRejected) {
			ev.Outcome = events.UXAuditRejected
		}
		a.state.Failures++
		a.state.LastError = err.Error()
		a.state.NextAt = now.Add(auditBackoff(a.st.AuditMinInterval.Duration(), a.state.Failures, a.opts.MaxBackoff))
		nextAt, failures = a.state.NextAt, a.state.Failures
	}
	state := a.state
	last := ev
	a.mu.Unlock()

	if serr := SaveAuditState(a.opts.StatePath, state); serr != nil {
		a.warn("could not save the UX steward's state to "+a.opts.StatePath, serr)
	}
	if r := a.host(); r != nil {
		ev.Meta = r.Meta()
		last.Meta = ev.Meta
		r.Publish(ev)
	}
	a.mu.Lock()
	a.last = &last
	a.mu.Unlock()

	switch {
	case err == nil:
		a.logger().Info("UX audit finished", slog.Int("audit", n), slog.String("outcome", string(ev.Outcome)),
			slog.Int("screens", ev.Screens), slog.Int("findings", ev.Findings), slog.Int("beads", ev.Beads))
	case stopped:
		a.logger().Info("UX audit stopped with the run", slog.Int("audit", n))
	case ev.Outcome == events.UXAuditRejected:
		a.warn(fmt.Sprintf("the UX steward's audit was rejected and nothing was filed (%s in a row); the next audit is not before %s",
			planCount(failures, "failed audit"), nextAt.UTC().Format(time.RFC3339)), err)
	default:
		a.warn(fmt.Sprintf("the UX audit failed (%s in a row); the next audit is not before %s",
			planCount(failures, "failed audit"), nextAt.UTC().Format(time.RFC3339)), err)
	}
	a.vitalsChanged()
}

// vitalsChanged tells the run its vitals moved, so state.json follows.
func (a *Auditor) vitalsChanged() {
	if r := a.host(); r != nil {
		r.VitalsChanged()
	}
}

// AuditRouter returns a [Firer] that sends audit demands to the auditor and
// everything else to rest.
func AuditRouter(a *Auditor, rest Firer) Firer {
	return FirerFunc(func(ctx context.Context, f Firing) (FireResult, error) {
		if f.Demand.Kind == DemandAudit && a != nil {
			return a.Fire(ctx, f)
		}
		if rest == nil {
			return FireResult{}, ErrNoFirer
		}
		return rest.Fire(ctx, f)
	})
}

// WithSteward folds the audit loop's snapshot into the vitals; a run that
// makes no audits is left as it was.
func (v RunVitals) WithSteward(s StewardReporter) RunVitals {
	if s == nil {
		return v
	}
	if st, ok := s.Status(); ok {
		v.Steward = &st
	}
	return v
}

// StewardLine says what the UX steward has done and what its next audit is
// waiting for; empty for a run that makes no audits.
func (v RunVitals) StewardLine() string {
	s := v.Steward
	if s == nil {
		return ""
	}
	var parts []string
	if !s.NoAudits {
		parts = s.auditParts(v)
	}
	if s.PlanReviews > 0 {
		parts = append(parts, fmt.Sprintf("%s, %s sent back, %s vetoed", planCount(s.PlanReviews, "plan review"),
			planCount(s.PlanRevisions, "plan"), planCount(s.Vetoed, "bead")))
	}
	if len(parts) == 0 {
		return ""
	}
	return "steward: " + strings.Join(parts, " · ")
}

// auditParts are the audit half of the steward's line.
func (s *StewardStatus) auditParts(v RunVitals) []string {
	var parts []string
	switch {
	case s.LastAt.IsZero():
		parts = append(parts, "no audit yet")
	default:
		last := "last audit " + v.when(s.LastAt)
		switch s.LastOutcome {
		case events.UXAuditFiled:
			last += fmt.Sprintf(" filed %s (%s, %s)", planCount(s.Beads, "bead"),
				planCount(s.Screens, "screen"), planCount(s.Findings, "finding"))
		case events.UXAuditClean:
			last += fmt.Sprintf(" found nothing to change (%s, %s)",
				planCount(s.Screens, "screen"), planCount(s.Findings, "finding"))
		default:
			last += " " + string(s.LastOutcome)
		}
		parts = append(parts, last)
	}
	switch {
	case s.Running:
		parts = append(parts, "auditing now")
	case s.Waiting != "":
		parts = append(parts, "next audit is waiting for "+s.Waiting)
	default:
		parts = append(parts, "next audit is due")
	}
	if s.Failures > 0 {
		parts = append(parts, fmt.Sprintf("%d failed in a row", s.Failures))
	}
	if s.LastError != "" {
		parts = append(parts, "last error: "+s.LastError)
	}
	return parts
}

var _ StewardReporter = (*Auditor)(nil)
