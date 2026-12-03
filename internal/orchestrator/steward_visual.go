package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/agents/prompt"
	"github.com/otwarteklatki/swarm-cannon/internal/beads"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/events"
	"github.com/otwarteklatki/swarm-cannon/internal/gitx"
	"github.com/otwarteklatki/swarm-cannon/internal/logging"
)

// The UX steward's visual review of user-facing changes (S2, S5). sc, not
// an agent, decides that a bead is user-facing: the files its branch
// changes against the merge base with the default branch match
// `steward.ui_paths` ([UserFacingFiles]). Such a bead's review needs a
// verdict on the visual lens as well as the testers', and it is approved
// only when that lens has approved too ([Feedback.plan]).
//
// The visual lens is a full member of the bead's review thread — the
// consolidation of items, the engineer's answers, pushback, the product
// owner's arbitration, the D-09 re-review rule, the round cap and the
// escalation all treat it as they treat a tester's — but its verdicts come
// from three places:
//
//   - the steward, fired by [VisualRouter] in a browser held to a copy of
//     the app served from the bead's own worktree;
//   - sc itself, when the bead has no demo in force: one `major` item
//     asking for demo steps, and no agent fired ([Feedback.plan]);
//   - sc itself, when the app does not start from the worktree twice in a
//     row: one `major` item carrying the end of what the serve command
//     printed, the way a failed check command becomes a `qa` item.
//
// Neither of sc's own verdicts is ever an approval: when the steward cannot
// look, the gate stays shut and the engineer is told why.

// VisualDirName holds the visual reviews' files under the run's UX
// directory: <run-dir>/ux/visual/<bead-id>/r<round>/shots/.
const VisualDirName = "visual"

// VisualCategory is the category of the items sc raises on the visual lens
// itself: no demo, an app that did not start.
const VisualCategory = "visual"

// visualServeAttempts is how often a visual review tries to start the app
// before sc records the failure as an item: once, and once more.
const visualServeAttempts = 2

// visualMaxFilesNamed is how many matching files the no-demo item names.
const visualMaxFilesNamed = 3

// ErrNoVisualServe means a visual review demand reached the feedback loop
// without the copy of the app [VisualRouter] serves for it.
var ErrNoVisualServe = errors.New("orchestrator: a visual review needs the app served for it")

// VisualReview turns on the UX steward's visual review of user-facing
// beads in a feedback loop ([FeedbackOptions.Visual]): set when
// `steward.enabled` and `steward.visual_review` are both true, in every run
// mode. A nil one leaves the loop exactly as it was (S8).
type VisualReview struct {
	// UIPaths are `steward.ui_paths`, in the syntax and with the matching
	// of `exclude`. Required.
	UIPaths []string
	// Flows and Principles are the paths of `steward.flows` and
	// `steward.principles`, read for every firing that shows them.
	Flows      []string
	Principles []string
	// Viewports are the sizes the demo is followed at.
	Viewports []string
	// BrowserCommand launches the browser server of a browse firing.
	BrowserCommand []string
	// Timeout bounds one visual review firing (`steward.visual_timeout`);
	// zero leaves it to the supervisor's agent timeout.
	Timeout time.Duration
	// Serving serves the app: the run's one [AppServer], whose
	// `steward.max_servers` is shared with the audits.
	Serving AppServing
	// Dir is where visual reviews keep their files; empty means
	// <run-dir>/ux/visual of the firing's run.
	Dir string
}

// VisualServed is the copy of the app [VisualRouter] serves for one visual
// review firing, handed to [Feedback.PlanFiring] in the demand's payload.
type VisualServed struct {
	// BaseURL is where the app answers.
	BaseURL string
	// Dir is the firing's own directory; the browser's config goes there.
	Dir string
	// ShotsDir is where the browser saves the screenshots.
	ShotsDir string
	// Since is when the firing started, by the wall clock the filesystem
	// stamps the screenshots with.
	Since time.Time
}

// UserFacingFiles returns the files of a change set that match one of the
// globs, in git's order: a rename counts by its old path as well as its
// new one. A nil diff, or no globs, matches nothing. Matching is the
// `exclude` matcher's ([agents.MatchPathGlobs]).
func UserFacingFiles(d *gitx.Diff, globs []string) []string {
	if d == nil || len(globs) == 0 {
		return nil
	}
	var out []string
	add := func(p string) {
		if p == "" || slices.Contains(out, p) {
			return
		}
		if _, ok := agents.MatchPathGlobs(globs, p); ok {
			out = append(out, p)
		}
	}
	files := d.Files
	if len(files) == 0 {
		for _, f := range d.Stats.Changed {
			files = append(files, gitx.DiffFile{FileStat: f})
		}
	}
	for _, f := range files {
		add(f.Path)
		add(f.OldPath)
	}
	return out
}

// VisualRouter sends the visual review demands ([DemandVisual]) through the
// feedback loop's serving step and everything else to rest. Wrap the run's
// firer with it whenever the loop has a [VisualReview]; with none it
// returns rest.
func VisualRouter(f *Feedback, rest Firer) Firer {
	if f == nil || f.opts.Visual == nil {
		return rest
	}
	return FirerFunc(func(ctx context.Context, fi Firing) (FireResult, error) {
		if fi.Demand.Kind != DemandVisual {
			return rest.Fire(ctx, fi)
		}
		return f.fireVisual(ctx, fi, rest)
	})
}

// fireVisual is one visual review firing: serve the bead's worktree (once,
// and once more), hand the copy to the firing, fire the steward through
// rest, and stop the copy on every way out. An app that does not start
// twice becomes a `changes` verdict on the visual lens, recorded by sc.
func (f *Feedback) fireVisual(ctx context.Context, fi Firing, rest Firer) (FireResult, error) {
	vr := f.opts.Visual
	w, ok := fi.Demand.Payload.(FeedbackWork)
	if !ok || w.Lens != domain.LensVisual {
		return FireResult{}, fmt.Errorf("%w: %s wants %s", ErrUnknownFeedbackWork, fi.Agent.ID, fi.Demand.Kind)
	}
	f.mu.Lock()
	t, tracked := f.threads[w.Bead]
	noDemo := tracked && t.demo.Empty()
	f.mu.Unlock()
	if !tracked {
		return FireResult{}, fmt.Errorf("%w: %s", ErrNoFeedbackThread, w.Bead)
	}
	if noDemo {
		// A thread the loop adopted already in review can owe the visual
		// lens a verdict it never planned; with no demo there is nothing to
		// follow, so sc answers for the lens here, as plan does, and fires
		// nobody (S5).
		if fi.Update != nil {
			fi.Update(fi.Agent)
		}
		return FireResult{Produced: domain.MessageVerdict}, f.visualNoDemo(ctx, t, w)
	}
	if vr.Serving == nil {
		return FireResult{}, fmt.Errorf("%w: no app server for %s", ErrNoVisualServe, fi.Agent.ID)
	}
	bc, err := f.opts.Context(ctx, w.Bead)
	if err != nil {
		return FireResult{}, fmt.Errorf("orchestrator: feedback context for %s: %w", w.Bead, err)
	}
	wt := strings.TrimSpace(bc.Bead.Worktree)
	if wt == "" {
		return FireResult{}, fmt.Errorf("%w: bead %s has no worktree", ErrNoFeedbackContext, w.Bead)
	}
	base := vr.Dir
	if base == "" && fi.Run != nil {
		base = filepath.Join(fi.Run.Dir(), UXDirName, VisualDirName)
	}
	if base == "" || !filepath.IsAbs(base) {
		return FireResult{}, fmt.Errorf("%w: no directory for the visual review's screenshots", ErrNoVisualServe)
	}
	dir := filepath.Join(base, logging.SafeFileName(w.Bead.String()), visualRoundDir(w))
	shots := filepath.Join(dir, AuditShotsDirName)
	if err := os.MkdirAll(shots, runDirPerm); err != nil {
		return FireResult{}, fmt.Errorf("orchestrator: making %s: %w", shots, err)
	}
	// The wall clock, whatever clock drives the run: it is compared with
	// the times the filesystem stamps on the screenshots.
	since := time.Now()

	var app *ServedApp
	for attempt := 1; attempt <= visualServeAttempts; attempt++ {
		app, err = vr.Serving.Serve(ctx, ServeRequest{Dir: wt, Kind: ServeVisual})
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return FireResult{}, err
		}
		f.log.Info("the app did not start from the bead's worktree for its visual review",
			slog.String("bead", w.Bead.String()), slog.Int("attempt", attempt), slog.Any("err", err))
	}
	if err != nil {
		// Nothing was fired, so nothing is announced: the scheduler would
		// otherwise publish a spawn and an end for an agent that never ran.
		if fi.Update != nil {
			fi.Update(fi.Agent)
		}
		if rerr := f.visualServeFailed(ctx, w, err); rerr != nil {
			return FireResult{}, rerr
		}
		return FireResult{Produced: domain.MessageVerdict}, nil
	}
	defer app.Stop()

	w.Served = &VisualServed{BaseURL: app.BaseURL, Dir: dir, ShotsDir: shots, Since: since}
	fi.Demand.Payload = w
	fctx := ctx
	if vr.Timeout > 0 {
		var cancel context.CancelFunc
		fctx, cancel = context.WithTimeout(ctx, vr.Timeout)
		defer cancel()
	}
	return rest.Fire(fctx, fi)
}

// visualRoundDir names one firing's directory under the bead's: r<round>
// for a review, r<round>-pushback for the evaluation of a pushback, which
// shares the round number but must not overwrite the review's screenshots.
func visualRoundDir(w FeedbackWork) string {
	name := "r" + strconv.Itoa(max(w.Round, 1))
	if w.Tester == agents.TesterModeEvaluatePushback {
		name += "-pushback"
	}
	return name
}

// visualOn reports whether this loop reviews user-facing beads visually.
func (f *Feedback) visualOn() bool { return f.opts.Visual != nil && len(f.opts.Visual.UIPaths) > 0 }

// lensesFor are the lenses that review this bead: the testers', and the
// visual lens when the bead is user-facing. The caller holds the lock.
func (f *Feedback) lensesFor(t *fbThread) []domain.Lens {
	if !t.visual || !f.visualOn() {
		return f.lenses
	}
	return append(append([]domain.Lens(nil), f.lenses...), domain.LensVisual)
}

// noteUserFacing records what a change set says about the bead: whether it
// touches `steward.ui_paths`, and which files do. A bead that was
// user-facing once stays so for its whole thread. A review bead of somebody
// else's pull request (D-11) is never user-facing. The caller holds the
// lock.
func (f *Feedback) noteUserFacing(t *fbThread, d *gitx.Diff) {
	if !f.visualOn() {
		return
	}
	t.uiChecked = true
	if slices.Contains(t.bead.Labels, beads.LabelExternalPR) {
		return
	}
	if files := UserFacingFiles(d, f.opts.Visual.UIPaths); len(files) > 0 {
		t.visual, t.uiFiles = true, files
	}
}

// ensureUserFacing works out whether a thread nobody submitted in this
// process — a resumed one, or one adopted already in review — is
// user-facing, before the loop decides anything on it. It reads the change
// set once; a change set that cannot be read counts as user-facing, so a
// failure never lets a bead past the visual lens.
func (f *Feedback) ensureUserFacing(ctx context.Context, t *fbThread) {
	if !f.visualOn() {
		return
	}
	f.mu.Lock()
	skip := t.uiChecked || t.phase == FeedbackSettled || t.phase == FeedbackImplementing
	f.mu.Unlock()
	if skip {
		return
	}
	bc, err := f.opts.Context(ctx, t.id)
	f.mu.Lock()
	defer f.mu.Unlock()
	if t.uiChecked {
		return
	}
	if err != nil {
		f.log.Warn("could not read the change set to tell whether the bead is user-facing, so the UX steward reviews it visually",
			slog.String("bead", t.id.String()), slog.Any("err", err))
		t.uiChecked = true
		if !slices.Contains(t.bead.Labels, beads.LabelExternalPR) {
			t.visual = true
		}
		return
	}
	f.noteUserFacing(t, fbMeasured(bc))
}

// visualDocs reads the flows or principles files for one firing. A file
// that cannot be read is a warning and is left out: it is the steward's
// configuration, and the firing is better off without it than not at all.
func (f *Feedback) visualDocs(bead domain.BeadID, key string, paths []string) []prompt.Doc {
	if len(paths) == 0 {
		return nil
	}
	docs, err := prompt.LoadDocs(paths)
	if err != nil {
		f.warn(bead, "the UX steward's visual review could not read "+key, err)
		return nil
	}
	return docs
}

// demoFlows are the flows files an engineer's "Demo environment" section
// holds, or nil when the loop does not review visually. A flows file that
// cannot be read leaves a line saying so, so the section is still there.
func (f *Feedback) demoFlows(bead domain.BeadID) []prompt.Doc {
	if !f.visualOn() {
		return nil
	}
	if docs := f.visualDocs(bead, "steward.flows", f.opts.Visual.Flows); len(docs) > 0 {
		return docs
	}
	return []prompt.Doc{{Name: "flows", Content: "The repository's flows files could not be read for this firing; " +
		"describe what to open and what to look for as precisely as you can."}}
}

// noDemoItems are what sc says on the visual lens when a user-facing bead
// has no demo in force: the items the lens already carries, still open
// (nobody could look), or, the first time, one `major` item naming up to
// three of the matching files and asking for demo steps. The caller holds
// the lock.
func (f *Feedback) noDemoItems(t *fbThread) []domain.FeedbackItem {
	carried := f.itemsFor(t, domain.LensVisual)
	if len(carried) > 0 {
		out := make([]domain.FeedbackItem, len(carried))
		for i, it := range carried {
			it.Status = domain.ItemOpen
			out[i] = it
		}
		return out
	}
	files := t.uiFiles
	more := ""
	if len(files) > visualMaxFilesNamed {
		more = fmt.Sprintf(" and %d more", len(files)-visualMaxFilesNamed)
		files = files[:visualMaxFilesNamed]
	}
	named := "files the repository marks as user-facing"
	if len(files) > 0 {
		named = "files the repository marks as user-facing (" + strings.Join(files, ", ") + more + ")"
	}
	return []domain.FeedbackItem{{
		ID:       fmt.Sprintf("visual-r%d-demo", max(t.round, 1)),
		Severity: domain.SeverityMajor,
		Category: VisualCategory,
		Title:    "No visual demo for a user-facing change",
		Detail: "This change touches " + named + " (steward.ui_paths), so the UX steward has to see it in the running " +
			"app before the bead can be approved, and it finds the change by following your demo steps. There are none.",
		Suggestion: "Answer this item with the demo steps in `demo`: for each step the page to `open` (a path on the " +
			"served app, such as /settings), what to `do` there and what to `look_for`. Extend the seeded demo data if " +
			"the change needs state to be seen.",
		Status: domain.ItemOpen,
	}}
}

// noDemoVerdict is sc's own `changes` verdict on the visual lens for a
// user-facing bead with no demo in force. No agent is fired for it. In a
// pushback evaluation the disputed items are held, for the reason that
// nobody could look: the product owner arbitrates them as it would any.
// The caller holds the lock.
func (f *Feedback) noDemoVerdict(t *fbThread, mode agents.TesterMode) domain.Verdict {
	v := domain.Verdict{
		Lens: domain.LensVisual, Round: t.round, Outcome: domain.VerdictChanges,
		Summary: "the bead is user-facing and has no visual demo, so the UX steward could not look at it",
	}
	if mode == agents.TesterModeEvaluatePushback {
		items, _ := f.disputedFor(t, domain.LensVisual)
		for _, it := range items {
			it.Status = domain.ItemHeld
			it.Detail = "sc could not ask the UX steward to judge this: the bead is user-facing and has no demo steps " +
				"to follow in the running app. Give them in `demo` with your answer."
			v.Items = append(v.Items, it)
		}
		return v
	}
	v.Items = f.noDemoItems(t)
	return v
}

// visualNoDemo records sc's own no-demo verdict for a visual review demand
// that reached a firing (see [Feedback.noDemoVerdict]) and plans on.
func (f *Feedback) visualNoDemo(ctx context.Context, t *fbThread, w FeedbackWork) error {
	f.mu.Lock()
	mode := w.Tester
	if !mode.Valid() {
		mode = f.testerMode(t, domain.LensVisual)
	}
	v := f.noDemoVerdict(t, mode)
	var auto *domain.Verdict
	if len(v.Items) > 0 {
		f.applyVerdict(t, domain.LensVisual, mode, v)
		auto = &v
	}
	t.setReviewers(fbWithout(t.reviewers, domain.LensVisual))
	t.evaluating = fbWithout(t.evaluating, domain.LensVisual)
	restoring := t.restoring
	f.mu.Unlock()
	f.recordVisual(ctx, t, auto, restoring)
	return f.plan(ctx, t)
}

// visualServeFailed records sc's own `changes` verdict on the visual lens
// for a bead whose app did not start from its worktree, twice: one `major`
// item with the reason and the end of what the serve command printed, for
// the engineer to fix as it would a failed check (P6-06's `qa` item). The
// items the lens already carried stay open: nobody could look at them.
func (f *Feedback) visualServeFailed(ctx context.Context, w FeedbackWork, cause error) error {
	f.mu.Lock()
	t, ok := f.threads[w.Bead]
	if !ok {
		f.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrNoFeedbackThread, w.Bead)
	}
	reason, output := cause.Error(), ""
	var se *ServeError
	if errors.As(cause, &se) {
		reason, output = se.Reason, se.Output
	}
	detail := fmt.Sprintf("sc started the app from this bead's worktree with steward.serve_command for the UX "+
		"steward's visual review, twice, and it did not come up: %s.", strings.TrimSuffix(reason, "."))
	if tail := strings.TrimSpace(output); tail != "" {
		detail += "\n\nThe end of what the serve command printed:\n\n" + prompt.Fenced("text", tail)
	}
	item := domain.FeedbackItem{
		ID:       fmt.Sprintf("visual-r%d-serve", max(t.round, 1)),
		Severity: domain.SeverityMajor,
		Category: VisualCategory,
		Title:    "The app does not start from this bead's worktree",
		Detail:   detail,
		Suggestion: "Make the app start and answer on 127.0.0.1:$SC_UX_PORT from this worktree, with its seeded demo " +
			"data, the way it does on the default branch.",
		Status: domain.ItemOpen,
	}
	mode := w.Tester
	if mode == agents.TesterModeEvaluatePushback {
		// The serve failure is this round's problem, not an answer to the
		// argument: the disputed items are held for the reason that nobody
		// could look, and the new item goes with them.
		mode = agents.TesterModeReview
	}
	v := domain.Verdict{
		Lens: domain.LensVisual, Round: t.round, Outcome: domain.VerdictChanges,
		Summary: "the app did not start from the bead's worktree, so the UX steward could not look at it",
	}
	carried := false
	for _, it := range f.itemsFor(t, domain.LensVisual) {
		if it.Category == VisualCategory && strings.HasSuffix(it.ID, "-serve") {
			// The same failure as a round before: one item, brought up to
			// date, rather than one more per round.
			it.Detail, carried = item.Detail, true
		}
		it.Status = domain.ItemOpen
		v.Items = append(v.Items, it)
	}
	if !carried {
		v.Items = append(v.Items, item)
	}
	if masked, ok := f.filter.Message(v).(domain.Verdict); ok {
		v = masked // P9-05: the output tail quotes the app
	}
	f.applyVerdict(t, domain.LensVisual, mode, v)
	t.evaluating = fbWithout(t.evaluating, domain.LensVisual)
	f.mu.Unlock()

	f.warn(w.Bead, "the app did not start from the bead's worktree for the UX steward's visual review, so the "+
		"bead goes back to the engineer with the serve command's output", cause)
	f.post(ctx, t.id, "", v)
	f.publish(events.VerdictReceived{Meta: f.meta(), Bead: t.id, Round: v.Round, Verdict: v})
	return f.plan(ctx, t)
}

// planVisual builds the steward's visual review firing of one round: a
// review, a re-review, or the evaluation of the engineer's pushback on the
// steward's own items, in the copy of the app [VisualRouter] serves.
func (f *Feedback) planVisual(ctx context.Context, t *fbThread, w FeedbackWork, fi Firing, bc FeedbackBeadContext) (AgentFiring, error) {
	vr := f.opts.Visual
	if vr == nil || w.Served == nil {
		return AgentFiring{}, fmt.Errorf("%w: %s", ErrNoVisualServe, fi.Agent.ID)
	}
	flows := f.visualDocs(w.Bead, "steward.flows", vr.Flows)
	principles := f.visualDocs(w.Bead, "steward.principles", vr.Principles)

	f.mu.Lock()
	diff := t.diff
	if diff == nil {
		diff = bc.Diff
	}
	items, responses := f.itemsFor(t, domain.LensVisual), f.responsesFor(t, domain.LensVisual)
	if w.Tester == agents.TesterModeEvaluatePushback {
		items, responses = f.disputedFor(t, domain.LensVisual)
	}
	req := agents.VisualRequest{
		Mode:             w.Tester,
		Run:              f.opts.Run,
		AgentID:          fi.Agent.ID,
		Round:            w.Round,
		Bead:             bc.Bead,
		Repo:             bc.Repo,
		Brief:            bc.Brief,
		Rules:            bc.Rules,
		Vibes:            bc.Vibes,
		Principles:       principles,
		Flows:            flows,
		PlacementRules:   bc.PlacementRules,
		History:          f.filter.History(t.history),
		Report:           f.latestReport(t),
		Demo:             t.demo,
		Diff:             f.filter.GitDiff(diff),
		Items:            items,
		Responses:        responses,
		Notes:            f.filter.Texts(append(append([]string(nil), t.notes...), bc.Notes...)),
		BaseURL:          w.Served.BaseURL,
		Viewports:        append([]string(nil), vr.Viewports...),
		ShotsDir:         w.Served.ShotsDir,
		Since:            w.Served.Since,
		BrowserCommand:   append([]string(nil), vr.BrowserCommand...),
		BrowserConfigDir: w.Served.Dir,
		Model:            bc.Model,
		MaxTurns:         bc.MaxTurns,
		Timeout:          bc.Timeout,
		InheritEnv:       bc.InheritEnv,
		Budget:           bc.Budget,
	}
	f.mu.Unlock()

	if req.Mode == agents.TesterModeEvaluatePushback {
		req.Diff = nil
	}
	if err := req.Validate(); err != nil {
		return AgentFiring{}, err
	}
	agent := req.Agent()
	return AgentFiring{
		Agent:     agent,
		Task:      events.TaskVisualReview,
		Round:     w.Round,
		BeadTitle: bc.Bead.Bead.Title,
		Worktree:  bc.Bead.Worktree,
		Build: func(_ context.Context, fc FiringContext) (agents.AgentRun, error) {
			r := req
			r.Env = mergeEnv(bc.Env, fc.Env)
			r.Timeout = fc.Timeout
			spec, _, err := agents.VisualRunSpec(r)
			if err != nil && !errors.Is(err, agents.ErrPromptOverBudget) {
				return agents.AgentRun{}, err
			}
			if err != nil {
				f.warn(w.Bead, fmt.Sprintf("the visual %s prompt is over its token budget", r.Mode), err)
			}
			return agents.AgentRun{
				Spec: spec, Message: domain.MessageVerdict,
				Check: agents.VisualCheck(r), Now: f.now,
			}, nil
		},
		Result: func(payload any, _ agents.Transcript) error {
			return f.testerReplied(context.WithoutCancel(ctx), w, fi.Agent.ID, payload)
		},
	}, nil
}

// latestReport is the newest implementation report of the thread, whatever
// round filed it: a round the engineer spent answering items has none of
// its own. The caller holds the lock.
func (f *Feedback) latestReport(t *fbThread) *domain.ImplReport {
	if t.report != nil {
		return t.report
	}
	for i := len(t.history) - 1; i >= 0; i-- {
		if t.history[i].Report != nil {
			return t.history[i].Report
		}
	}
	return nil
}
