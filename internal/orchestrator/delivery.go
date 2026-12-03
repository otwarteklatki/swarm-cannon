package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/beads"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/events"
	"github.com/otwarteklatki/swarm-cannon/internal/gitx"
)

// This file is the delivery handoff (P6-06, P6-16) and the orchestrator half
// of P5-12.
//
// A bead that every tester approved is [domain.BeadStateApproved]. The
// [Deliverer] takes it from there, exactly once per attempt, along the path
// the run's safety setting chooses (D-10):
//
//	safety on   push the branch, open (or reuse the run's own) pull
//	            request, and leave the bead in delivering behind its gh:pr
//	            gate; the gate poll (P6-10) closes it when the pull request
//	            merges (D-20). A human merges it, unless the run was started
//	            with auto_merge: then the gate poll merges the run's own
//	            pull request itself once it is green (D-31), and a failed
//	            check or a conflict found there comes back here as the same
//	            check-failed edge below.
//	safety off  rebase onto the default branch, run the check command,
//	            fast-forward, push, then close the bead with sc_merge_sha
//	            (D-20).
//
// and it maps the three ways that goes wrong onto the D-07 table:
//
//	conflict      delivering → in_progress, back to the engineer in
//	              resolve-conflict mode (D-10). The round does not count
//	              against max_review_rounds; when the engineer's resolution
//	              changed no more than the D-09 re-review threshold the bead
//	              is re-delivered without a new review, otherwise it goes
//	              back to in_review for one.
//	check failed  delivering → changes_requested with a qa feedback item
//	              carrying the check command's output, which the feedback
//	              engine (P6-04) treats as an ordinary change-request round.
//	hand-off      delivering → needs_human when the delivery cannot proceed
//	              without a person (no remote, no gh, a diverged default
//	              branch).
//
// Two call-site rules gitx cannot enforce itself live here (P6-16):
//
//   - [gitx.PRDeliverer.Deliver] never writes `delivering` itself and leaves
//     a push-only or no-remote hand-off in needs_human, so a later retry
//     that does reach gh reports State delivering while the bead is still
//     needs_human. Every delivery therefore starts by putting the bead back
//     into delivering — BeadEventDeliveryStarted from approved,
//     BeadEventDeliveryRetried from needs_human.
//   - [gitx.Manager.CommitLeftovers] would stage and commit the conflict
//     markers of a worktree left mid-rebase by an earlier delivery. Every
//     delivery therefore probes the worktree first and, when a rebase is in
//     progress, commits nothing and sends the bead straight to the engineer
//     as a conflict round — including when the probe could not list the
//     conflicted paths, because a worktree full of markers is its
//     engineer's work with or without a file list, and retrying the probe
//     would leave the bead in delivering with nobody on it. The same guard
//     sits inside [DeliveryGit] itself,
//     because the delivery is not the only caller: the feedback engine
//     commits leftovers before it builds a round's prompt too.
//
// The D-09 measurement a conflict round is judged by is taken with the same
// care. Its baseline is the branch diff from before the delivery, not from
// when the conflict was found — a conflicted rebase is left in progress on
// purpose, and mid-rebase HEAD is the default branch's own tip — and the
// resolution is scored by comparing the two change sets rather than the two
// branch tips, so the upstream commits the branch was rebased onto are not
// counted as the engineer's work (see [Deliverer.reReview]).
//
// Every bd write goes through the [StateMachine], so the D-07 table, the
// Warning on a refused transition and the [events.BeadStateChanged] are the
// same ones the rest of the orchestrator gets. The one thing written outside
// it is the sc_merge_sha metadata, which gitx records inside its own merge
// (before the close, so a crash between the two is recoverable); the close
// itself is intercepted and applied through the machine. The one bd writer
// this package does not own at all — gitx's resume reconciliation — is
// held to the same table by [ResumeTracker] at the bottom of this file
// (P6-37).
//
// Two smaller rules about what a delivery leaves behind:
//
//   - [events.Merged] is published after the close, and once per bead
//     ([Deliverer.announceMerge], P6-40). A merge whose close failed is
//     retried, and an announcement before the close would be repeated by
//     every attempt.
//   - a delivery that ends outside the deliverer — the safety-on one, which
//     stops at delivering behind its gh:pr gate and is closed a poll later
//     by [GatePoller] — is told through [Deliverer.Settle] or
//     [Deliverer.Observe], so nothing stays in the per-bead maps for the
//     life of the run (P6-41).

// SourceDelivery is the [events.Warning] Source the delivery handoff stamps
// on anything it had to hand to a human or skip.
const SourceDelivery = "delivery"

// DefaultMaxConflictRounds bounds how many times one bead may bounce
// between the delivery and its engineer for the same delivery. An engineer
// that keeps leaving the worktree mid-rebase would otherwise loop forever;
// after this many rounds the bead goes to needs_human.
//
// The cap is this package's own policy rather than a Decision: D-08 names
// only max_review_rounds and max_pushback_rounds, and D-10 deliberately
// keeps conflict rounds out of both, which leaves nothing bounding them at
// all. Three is the smallest number that still allows the two rounds a
// legitimate conflict can need — one for the conflict itself and one more
// for the default branch moving again underneath the first resolution —
// plus a spare. It is not a review budget: a conflict round fires one
// engineer and no testers unless D-09 asks for them. A run that wants a
// different number sets [DeliveryOptions.MaxConflictRounds], which `sc run`
// fills from the `limits.max_conflict_rounds` configuration key (P1-18).
//
// Only a round an engineer was really given is counted. A conflict round
// whose bd write failed is a [DeliveryRetryable] outcome the caller answers
// by delivering again, so counting it would let transient bd failures spend
// the whole budget and park the bead in needs_human having fired nobody.
const DefaultMaxConflictRounds = config.DefaultMaxConflictRounds

// DefaultCheckItemCategory is the [domain.FeedbackItem] Category of the qa
// change request a failed check command raises.
const DefaultCheckItemCategory = "check"

// Delivery errors, matched with errors.Is.
var (
	// ErrNoDeliveryHost means [NewDeliverer] was called without a host.
	ErrNoDeliveryHost = errors.New("orchestrator: delivery handoff has no host")
	// ErrNoDeliveryPath means the run's safety setting needs a delivery
	// path the deliverer was not given (the pull request path with safety
	// on, the merge path with safety off).
	ErrNoDeliveryPath = errors.New("orchestrator: delivery handoff has no path for this safety setting")
	// ErrNotDeliverable means the bead is in a state the delivery cannot
	// take: only approved (a fresh delivery), needs_human (a retry of a
	// hand-off, P6-16) and delivering (a retry in flight) are deliverable.
	ErrNotDeliverable = errors.New("orchestrator: bead is not in a deliverable state")
	// ErrNoConflictRound means the bead has no conflict round outstanding.
	ErrNoConflictRound = errors.New("orchestrator: no conflict round is pending for this bead")
	// ErrRebaseInProgress means the bead's worktree is in the middle of a
	// rebase, so what was asked for would have committed or measured the
	// conflict markers (P6-16(b)). [DeliveryGit.CommitLeftovers] returns it
	// rather than silently doing nothing, so every call site — the
	// delivery's own and the feedback context provider that builds the
	// conflict round's prompt — has to decide what to do about it.
	ErrRebaseInProgress = errors.New("orchestrator: the worktree is mid-rebase")
	// errNoMergeResult is what a merge path that answered neither a result
	// nor an error is reported as; gitx never does, but a retryable outcome
	// beats a nil dereference.
	errNoMergeResult = errors.New("orchestrator: the merge path returned no result")
)

// DeliveryHost is the slice of [Run] the delivery handoff needs: who it is
// running for, what the run was configured with, and where events and log
// lines go. *Run satisfies it.
type DeliveryHost interface {
	// EventHost is where the delivery's events and log lines go, with the
	// run's own header on them.
	EventHost
	// ID is the run the delivery belongs to.
	ID() domain.RunID
	// Now is the run's clock; a test's is fake.
	Now() time.Time
	// Snapshot is the frozen configuration the run behaves by; the delivery
	// reads Safety off it (D-10, D-23).
	Snapshot() domain.ConfigSnapshot
}

// PRPath is the safety-on delivery: push the branch and open or find the
// pull request. *gitx.PRDeliverer satisfies it.
type PRPath interface {
	Deliver(ctx context.Context, req gitx.PRRequest) (*gitx.PRResult, error)
}

// *gitx.PRDeliverer is the production PRPath.
var _ PRPath = (*gitx.PRDeliverer)(nil)

// MergePath is the safety-off delivery: rebase, check, fast-forward, push.
// *gitx.Manager satisfies it.
type MergePath interface {
	DeliverMerge(ctx context.Context, bead domain.Bead, opts gitx.MergeOptions) (*gitx.MergeResult, error)
}

// *gitx.Manager is the production MergePath.
var _ MergePath = (*gitx.Manager)(nil)

// PRSettler is what a run with safety off needs for a pull request a bead
// was given while the run still had safety on: a resume with --safety off
// finds such beads behind gh:pr gates that nothing polls any more.
type PRSettler interface {
	// InStep reports whether the bead's local branch holds everything the
	// pull request's branch on the remote does.
	InStep(ctx context.Context, bead domain.Bead) (bool, error)
	// ClearGate resolves the gh:pr gate blocking the bead, if any.
	ClearGate(ctx context.Context, bead domain.BeadID, reason string) error
	// ClosePR closes the pull request with a comment saying why.
	ClosePR(ctx context.Context, number int, comment string) error
}

// *gitx.PRSettler is the production PRSettler.
var _ PRSettler = (*gitx.PRSettler)(nil)

// RebaseState is what a worktree looks like to the delivery before it
// commits anything: a worktree left mid-rebase by an earlier delivery must
// never have its conflict markers committed (P6-16).
type RebaseState struct {
	// InProgress is true when the worktree is in the middle of a rebase.
	InProgress bool
	// Branch is the branch being rebased, when git says.
	Branch string
	// Files are the unmerged paths, relative to the worktree root.
	Files []string
}

// DeliveryGit is the git the delivery needs around the two delivery paths:
// the default branch a conflict names as its target, the mid-rebase probe of
// P6-16, the leftovers commit of D-14, and the diffs the D-09 re-review rule
// compares. [NewDeliveryGit] wraps a *gitx.Manager; tests use a fake.
type DeliveryGit interface {
	// DefaultBranch is the repository's default branch, which is what a
	// bead's branch is rebased onto.
	DefaultBranch(ctx context.Context) (string, error)
	// RebaseState reports whether the bead's worktree is mid-rebase. It
	// fails with [gitx.ErrWorktreeMissing] when the bead has no worktree.
	RebaseState(ctx context.Context, id domain.BeadID) (RebaseState, error)
	// CommitLeftovers commits whatever the engineer left uncommitted
	// (D-14). It refuses with [ErrRebaseInProgress] in a worktree left
	// mid-rebase, where "git add -A" would stage the conflict markers and
	// the commit would destroy the rebase state (P6-16(b)).
	CommitLeftovers(ctx context.Context, bead domain.Bead, round int) (*gitx.Leftovers, error)
	// Diff is the bead's branch against the default branch. It only means
	// anything while no rebase is in progress: mid-rebase HEAD is the
	// commit the branch is being rebased onto, so the diff comes back
	// empty instead of describing the branch. Probe RebaseState first.
	Diff(ctx context.Context, id domain.BeadID) (*gitx.Diff, error)
	// ChangeRatio measures how far the branch moved between two diffs
	// (D-09).
	ChangeRatio(ctx context.Context, id domain.BeadID, previous, current *gitx.Diff) (gitx.ChangeRatio, error)
}

// managerGit is the *gitx.Manager implementation of [DeliveryGit].
type managerGit struct {
	m *gitx.Manager
	// diff are the options every diff this adapter takes is read with —
	// [gitx.WithMaxDiffBytes] from the `max_diff_bytes` key (P1-14), so a
	// reviewer's diff is capped where the configuration says rather than
	// where gitx's own constant does.
	diff []gitx.DiffOption
}

// NewDeliveryGit adapts a worktree manager to [DeliveryGit]. A nil manager
// yields nil, which a [Deliverer] accepts: it then commits no leftovers and
// measures no diffs, which is what a test with pre-committed worktrees
// wants. The options are applied to every diff it takes.
func NewDeliveryGit(m *gitx.Manager, diff ...gitx.DiffOption) DeliveryGit {
	if m == nil {
		return nil
	}
	return &managerGit{m: m, diff: diff}
}

// DefaultBranch implements [DeliveryGit].
func (g *managerGit) DefaultBranch(ctx context.Context) (string, error) {
	return g.m.Repo().DefaultBranch(ctx)
}

// RebaseState implements [DeliveryGit].
func (g *managerGit) RebaseState(ctx context.Context, id domain.BeadID) (RebaseState, error) {
	repo, err := g.m.Open(ctx, id)
	if err != nil {
		return RebaseState{}, err
	}
	if !repo.RebaseInProgress() {
		return RebaseState{}, nil
	}
	files, err := repo.ConflictedPaths(ctx)
	if err != nil {
		return RebaseState{InProgress: true, Branch: repo.RebasingBranch()}, err
	}
	return RebaseState{InProgress: true, Branch: repo.RebasingBranch(), Files: files}, nil
}

// CommitLeftovers implements [DeliveryGit]. The mid-rebase guard of
// P6-16(b) lives here, not only in [Deliverer.Deliver], because
// [gitx.Manager.CommitLeftovers] runs "git add -A" and then commits, which
// in a worktree left mid-rebase stages the conflict markers and destroys
// the rebase state — and the delivery is not its only caller. The feedback
// engine commits leftovers before it builds a round's prompt too, including
// the conflict round's own prompt, which is planned while the worktree is
// mid-rebase by construction.
func (g *managerGit) CommitLeftovers(ctx context.Context, bead domain.Bead, round int) (*gitx.Leftovers, error) {
	if bead.ID == "" {
		// gitx has its own message for this; let it speak.
		return g.m.CommitLeftovers(ctx, bead, round)
	}
	repo, err := g.m.Open(ctx, bead.ID)
	if err != nil {
		return nil, err
	}
	if repo.RebaseInProgress() {
		return nil, fmt.Errorf("%w: %s has conflict markers to resolve, not leftovers to commit",
			ErrRebaseInProgress, bead.ID)
	}
	return g.m.CommitLeftovers(ctx, bead, round)
}

// Diff implements [DeliveryGit].
func (g *managerGit) Diff(ctx context.Context, id domain.BeadID) (*gitx.Diff, error) {
	return g.m.Diff(ctx, id, g.diff...)
}

// ChangeRatio implements [DeliveryGit].
func (g *managerGit) ChangeRatio(ctx context.Context, id domain.BeadID, previous, current *gitx.Diff) (gitx.ChangeRatio, error) {
	repo, err := g.m.Open(ctx, id)
	if err != nil {
		return gitx.ChangeRatio{}, err
	}
	return repo.ChangeRatio(ctx, previous, current)
}

// DeliveryKind classifies what one delivery attempt did.
type DeliveryKind string

// The delivery outcomes.
const (
	// DeliveryPending means the pull request is open and the bead stays in
	// delivering behind its gh:pr gate until it merges (D-20): by a human,
	// or by the gate poller when the run auto-merges (D-31).
	DeliveryPending DeliveryKind = "pending_gate"
	// DeliveryMerged means the work landed on the default branch and the
	// bead is closed (safety off).
	DeliveryMerged DeliveryKind = "merged"
	// DeliveryAlreadySatisfied means the approved branch carried no commit
	// and every tester's final verdict approved it: the reviewers checked
	// the acceptance criteria against the default branch as it is, so the
	// work is already there (another bead landed it) and the bead is closed
	// with no merge SHA (safety off).
	DeliveryAlreadySatisfied DeliveryKind = "already_satisfied"
	// DeliveryHandedOff means the delivery needs a person: no remote, no
	// usable gh, or a repository state the cannon will not touch. The bead
	// is in needs_human and [DeliveryOutcome.Instructions] says what to do.
	DeliveryHandedOff DeliveryKind = "handed_off"
	// DeliveryConflict means the rebase stopped on conflicts and the bead
	// went back to its engineer in resolve-conflict mode (D-10). Call
	// [Deliverer.Resolved] when that engineer is done.
	DeliveryConflict DeliveryKind = "conflict"
	// DeliveryCheckFailed means the check command failed and the bead is in
	// changes_requested with [DeliveryOutcome.Items] to answer.
	DeliveryCheckFailed DeliveryKind = "check_failed"
	// DeliveryNeedsReview means a conflict resolution changed more than the
	// D-09 threshold, so the bead went back to in_review instead of being
	// re-delivered.
	DeliveryNeedsReview DeliveryKind = "needs_review"
	// DeliveryRetryable means the attempt failed for a reason that may pass
	// (the remote was unreachable, the default branch moved). The bead is
	// still in delivering and the caller may deliver it again.
	DeliveryRetryable DeliveryKind = "retryable"
)

// String returns the kind's name.
func (k DeliveryKind) String() string { return string(k) }

// DeliveryRequest is one bead to deliver.
type DeliveryRequest struct {
	// Bead is the bead, with the state the caller last saw it in: approved
	// for a fresh delivery, needs_human for a retry of a hand-off (P6-16),
	// delivering for a retry of an attempt that never finished.
	Bead domain.Bead
	// Round is the review round the bead was approved in; it names the
	// leftovers commit and the conflict round. Zero means the bead's own
	// Round.
	Round int
	// Agent is the engineer that last held the bead; a conflict round is
	// handed back to it. Empty mints one from the bead's assignee or the
	// bead id.
	Agent domain.AgentID
	// Report is the engineer's final implementation report, for the pull
	// request body.
	Report *domain.ImplReport
	// Verdicts are the testers' final verdicts, for the pull request body.
	Verdicts []domain.Verdict
	// UserFacing and Demo are the UX steward's visual review of the bead:
	// set for a bead whose change set touches steward.ui_paths, and the
	// demo in force then, for the pull request body's "Visual demo".
	UserFacing bool
	Demo       *domain.Demo
	// Base overrides the branch the pull request targets (safety on);
	// empty means the repository's default branch. The safety-off path
	// always merges into the default branch.
	Base string
	// BaseSHA is the revision the bead's branch was created from (P4-13's
	// sc_base_sha metadata). It is how a safety-off retry tells "already
	// landed, only the close failed" from "this branch never received a
	// commit"; empty falls back to the bead's recorded sc_merge_sha.
	BaseSHA string
}

// round is the review round the request belongs to.
func (r DeliveryRequest) round() int {
	if r.Round > 0 {
		return r.Round
	}
	return r.Bead.Round
}

// DeliveryOutcome is what one call to [Deliverer.Deliver] did.
type DeliveryOutcome struct {
	// Bead is the delivered bead and Round the review round it was in.
	Bead  domain.BeadID
	Round int
	// Kind classifies the attempt.
	Kind DeliveryKind
	// State is the bead's workflow state afterwards.
	State domain.BeadState
	// Safety is the path that was taken: true for the pull request path.
	Safety bool
	// Branch is the bead's branch and Target the branch it is delivered to.
	Branch string
	Target string
	// PR is the pull request, when one was opened or reused, and Gate the
	// gh:pr gate bead that now blocks this bead (D-20).
	PR   *gitx.PullRequest
	Gate domain.BeadID
	// MergeSHA is the commit that landed on the default branch, and Pushed
	// says whether it reached the remote (safety off).
	MergeSHA string
	Pushed   bool
	// Check is the check command's outcome, when one ran.
	Check *gitx.CheckResult
	// Conflict describes the failed rebase handed to the engineer, for
	// DeliveryConflict.
	Conflict agents.EngineerConflict
	// Items are the feedback items the bead must answer, for
	// DeliveryCheckFailed.
	Items []domain.FeedbackItem
	// Ratio is the D-09 measurement of a conflict resolution, for
	// DeliveryNeedsReview and for a re-delivery that skipped the review.
	Ratio gitx.ChangeRatio
	// Reason explains a hand-off, a conflict or a retryable failure in one
	// sentence, and Instructions tell the human what to do about a
	// hand-off.
	Reason       string
	Instructions string
	// Warnings lists problems that did not stop the attempt.
	Warnings []string
	// Err is the underlying failure of a DeliveryRetryable outcome; it is
	// also returned from Deliver.
	Err error
}

// Summary renders the outcome as one human-readable line.
func (o *DeliveryOutcome) Summary() string {
	switch o.Kind {
	case DeliveryPending:
		if o.PR != nil {
			return fmt.Sprintf("%s: pull request #%d is open, waiting for the gate", o.Bead, o.PR.Number)
		}
		return fmt.Sprintf("%s: waiting for the pull request gate", o.Bead)
	case DeliveryMerged:
		return fmt.Sprintf("%s: merged into %s as %s", o.Bead, o.Target, deliveryShortSHA(o.MergeSHA))
	case DeliveryAlreadySatisfied:
		return fmt.Sprintf("%s: nothing to merge, closed: %s", o.Bead, o.Reason)
	case DeliveryHandedOff:
		return fmt.Sprintf("%s: needs a human: %s", o.Bead, o.Reason)
	case DeliveryConflict:
		return fmt.Sprintf("%s: conflict round %d: %s", o.Bead, o.Round, o.Reason)
	case DeliveryCheckFailed:
		return fmt.Sprintf("%s: the check command failed, sent back as a qa change request", o.Bead)
	case DeliveryNeedsReview:
		return fmt.Sprintf("%s: the conflict resolution changed %.0f%% of the diff, re-reviewing", o.Bead, o.Ratio.Ratio*100)
	case DeliveryRetryable:
		return fmt.Sprintf("%s: delivery did not finish: %s", o.Bead, o.Reason)
	}
	return fmt.Sprintf("%s: %s", o.Bead, o.Kind)
}

// PendingConflict is a bead waiting for its engineer to resolve a delivery
// conflict (D-10). The [Deliverer] offers one [Demand] per pending conflict
// and keeps the context the re-delivery needs.
type PendingConflict struct {
	// Bead is the bead, as the delivery last saw it.
	Bead domain.Bead
	// Round is the review round the conflict interrupted; a conflict round
	// keeps its number (D-10).
	Round int
	// Attempt counts the conflict rounds this delivery has already had,
	// starting at 1.
	Attempt int
	// Agent is the engineer the round is handed to.
	Agent domain.AgentID
	// Conflict is what the engineer is told (P5-12).
	Conflict agents.EngineerConflict
	// Diff is the branch as it stood when the delivery started, taken
	// before the rebase that went on to conflict; the D-09 ratio of the
	// resolution is measured against it. Nil when no such snapshot could be
	// taken — the worktree was already mid-rebase when the delivery
	// started, or the diff failed — which counts as "everything changed".
	Diff *gitx.Diff
	// StartedAt is when the round was opened.
	StartedAt time.Time
	// Request is the delivery this conflict interrupted; the re-delivery
	// reuses it.
	Request DeliveryRequest
}

// DeliveryOptions configures [NewDeliverer].
type DeliveryOptions struct {
	// Host is the run. Required.
	Host DeliveryHost
	// States applies the D-07 transitions. A nil machine is allowed and
	// makes every transition a dry run that still publishes its events.
	States *StateMachine
	// PR is the safety-on path; required when the run has safety on.
	PR PRPath
	// Merge is the safety-off path; required when the run has safety off.
	Merge MergePath
	// Settler lets a run with safety off land or close the pull requests a
	// resumed run opened while it had safety on; nil leaves them to a human.
	Settler PRSettler
	// Git is the worktree side of a delivery; nil skips the leftovers
	// commit, the mid-rebase probe and the D-09 measurement.
	Git DeliveryGit
	// Beads lets the safety-off path record sc_merge_sha before the close
	// and read the bead back when a retry has to tell an already landed
	// delivery from a branch that never received a commit. The close itself
	// is always applied through States. *beads.Client satisfies it; nil
	// skips both.
	Beads gitx.BeadCloser
	// CheckCommand is the repository's check command; empty means gitx
	// autodetects one (D-10).
	CheckCommand string
	// CheckTimeout bounds it; zero means [gitx.DefaultCheckTimeout].
	CheckTimeout time.Duration
	// ReReviewThreshold is the D-09 fraction of changed lines above which a
	// conflict resolution is reviewed again; zero means
	// [gitx.DefaultReReviewThreshold].
	ReReviewThreshold float64
	// MaxConflictRounds bounds the conflict rounds one delivery may have;
	// zero means [DefaultMaxConflictRounds].
	MaxConflictRounds int
	// Filter is the P9-05 secrets filter, applied to the pull request body
	// the delivery hands to `gh`. That body is the only sink of agent prose
	// that leaves the machine, and the report and verdicts quoted in it
	// come from the feedback thread, which a resumed run rebuilt from bd's
	// comments — so it is guarded here as well as at the point the agent
	// replied. A nil filter still applies the built-in rules.
	Filter *agents.SecretFilter
	// RunStarted is when the run first started (a resume keeps the
	// original). The safety-on path reuses an existing pull request only
	// when it is the run's own, and one created before this is not
	// (D-31); zero means no existing pull request is ever reused.
	RunStarted time.Time
}

// Deliverer is the delivery handoff (P6-06): it ships approved beads, keeps
// the conflict rounds a delivery raises, and is the [ResumeHandler] a
// resumed run acts through (P6-15). It is safe for concurrent use, though
// the orchestrator delivers one bead at a time.
type Deliverer struct {
	host      DeliveryHost
	states    *StateMachine
	pr        PRPath
	merge     MergePath
	settler   PRSettler
	git       DeliveryGit
	beads     gitx.BeadCloser
	check     string
	timeout   time.Duration
	threshold float64
	maxRounds int
	safety    bool
	filter    *agents.SecretFilter
	started   time.Time

	mu       sync.Mutex
	pending  map[domain.BeadID]PendingConflict
	attempts map[domain.BeadID]int
	checks   map[domain.BeadID]int
	// merged records the beads whose merge has been announced, so one
	// merge is announced exactly once however many attempts it took
	// (P6-40). It is deliberately not dropped by [Deliverer.forget]: the
	// point of it is to outlive the delivery that ended. One boolean per
	// bead the run merged is the smallest thing that can say "this one has
	// been announced" after the bookkeeping of the delivery is gone.
	merged map[domain.BeadID]bool
}

// The Deliverer is a work source (its conflict rounds) and the resume
// handler for the delivery half of P6-15.
var (
	_ WorkSource    = (*Deliverer)(nil)
	_ ResumeHandler = (*Deliverer)(nil)
	_ BeadHolder    = (*Deliverer)(nil)
)

// NewDeliverer returns a delivery handoff for one run. It fails with
// [ErrNoDeliveryHost] without a host and with [ErrNoDeliveryPath] when the
// path the run's safety setting needs is missing.
func NewDeliverer(opts DeliveryOptions) (*Deliverer, error) {
	if opts.Host == nil {
		return nil, ErrNoDeliveryHost
	}
	d := &Deliverer{
		host:      opts.Host,
		states:    opts.States,
		pr:        opts.PR,
		merge:     opts.Merge,
		settler:   opts.Settler,
		git:       opts.Git,
		beads:     opts.Beads,
		check:     strings.TrimSpace(opts.CheckCommand),
		timeout:   opts.CheckTimeout,
		threshold: opts.ReReviewThreshold,
		maxRounds: opts.MaxConflictRounds,
		filter:    opts.Filter,
		started:   opts.RunStarted,
		safety:    opts.Host.Snapshot().Safety,
		pending:   map[domain.BeadID]PendingConflict{},
		attempts:  map[domain.BeadID]int{},
		checks:    map[domain.BeadID]int{},
		merged:    map[domain.BeadID]bool{},
	}
	if d.threshold <= 0 {
		d.threshold = gitx.DefaultReReviewThreshold
	}
	if d.maxRounds <= 0 {
		d.maxRounds = DefaultMaxConflictRounds
	}
	if d.states == nil {
		d.states = NewStateMachine(nil, WithStatePublisher(PublisherFunc(d.host.Publish)),
			WithStateRun(d.host.ID()), WithStateClock(d.host.Now))
	}
	if d.safety && d.pr == nil {
		return nil, fmt.Errorf("%w: safety is on and there is no pull request path", ErrNoDeliveryPath)
	}
	if !d.safety && d.merge == nil {
		return nil, fmt.Errorf("%w: safety is off and there is no merge path", ErrNoDeliveryPath)
	}
	return d, nil
}

// Safety reports which path the deliverer takes (D-10).
func (d *Deliverer) Safety() bool { return d.safety }

// Deliver ships one approved bead.
//
// It first puts the bead into delivering — from approved with
// BeadEventDeliveryStarted, from needs_human with BeadEventDeliveryRetried,
// which is what makes a retry of a hand-off legal (P6-16) — then, unless the
// worktree was left mid-rebase, commits the engineer's leftovers (D-14) and
// takes the safety-appropriate path.
//
// The outcome says what happened and where the bead now is; an error is
// returned only for a failure the caller may retry (the outcome is then
// [DeliveryRetryable] and the bead is still in delivering) or for a bad
// request ([ErrNotDeliverable], [ErrNoDeliveryPath]). A conflict, a failed
// check and a hand-off are outcomes, not errors: the bead has moved and
// somebody else's work is queued.
func (d *Deliverer) Deliver(ctx context.Context, req DeliveryRequest) (*DeliveryOutcome, error) {
	bead := req.Bead
	if strings.TrimSpace(string(bead.ID)) == "" {
		return nil, fmt.Errorf("%w: the request has no bead", ErrNotDeliverable)
	}
	round := req.round()
	out := &DeliveryOutcome{Bead: bead.ID, Round: round, Safety: d.safety, Branch: gitx.BranchName(bead)}

	state, err := d.startDelivering(ctx, bead, round)
	if err != nil {
		return nil, err
	}
	bead.State = state
	req.Bead = bead
	out.State = state

	// P6-16: a worktree left mid-rebase must never have its conflict
	// markers committed. Probe before the leftovers commit, not after.
	var baseline *gitx.Diff
	if d.git != nil {
		rs, err := d.git.RebaseState(ctx, bead.ID)
		switch {
		case rs.InProgress:
			// The mid-rebase fact outranks the error, because the probe
			// returns both: [managerGit.RebaseState] reports InProgress
			// with the branch even when listing the unmerged paths failed.
			// Treating that as a retryable inspection failure would leave
			// the bead in delivering with nobody working on it and every
			// retry repeating the same probe, when what the worktree needs
			// is its engineer — with whatever files are known, or none.
			if err != nil {
				d.warn(bead.ID, "the conflicted paths could not be listed; opening the conflict round without them", err)
			}
			// No baseline: mid-rebase there is no branch tip to diff, so
			// the resolution cannot be measured and D-09 errs on a review.
			return d.conflictRound(ctx, req, out, d.conflictOf(ctx, rs.Files, midRebaseOutput(rs)),
				"the worktree was left mid-rebase", nil)
		case errors.Is(err, gitx.ErrWorktreeMissing):
			return d.handOff(ctx, req, out, "the bead has no worktree to deliver from", "", err)
		case err != nil:
			return d.retryable(out, "the worktree could not be inspected", err)
		}
		if err := d.commitLeftovers(ctx, bead, round, out); err != nil {
			switch {
			case errors.Is(err, gitx.ErrWorktreeMissing):
				return d.handOff(ctx, req, out, "the bead has no worktree to deliver from", "", err)
			case errors.Is(err, ErrRebaseInProgress):
				// The probe raced with something that started a rebase and
				// the adapter's own guard caught it.
				return d.conflictRound(ctx, req, out, d.conflictOf(ctx, nil, err.Error()),
					"the worktree was left mid-rebase", nil)
			default:
				return d.retryable(out, "the engineer's leftovers could not be committed", err)
			}
		}
		// D-09's baseline for a conflict round is taken here, before any
		// rebase has run. It cannot be taken when the conflict is found:
		// gitx leaves the failed rebase in progress on purpose, and
		// mid-rebase HEAD is the default branch's own tip, so a diff taken
		// then is empty and every resolution, however trivial, would
		// measure as a full rewrite and go back for a three-lens review.
		baseline = d.snapshotDiff(ctx, bead.ID)
	}

	if d.safety {
		return d.deliverPR(ctx, req, out)
	}
	return d.deliverMerge(ctx, req, out, baseline)
}

// startDelivering moves the bead into delivering and returns the state it
// ends up in. A bead already in delivering is left alone: an attempt that
// died halfway is retried, not re-announced.
func (d *Deliverer) startDelivering(ctx context.Context, bead domain.Bead, round int) (domain.BeadState, error) {
	var ev BeadEvent
	switch bead.State {
	case domain.BeadStateDelivering:
		return domain.BeadStateDelivering, nil
	case domain.BeadStateApproved:
		ev = BeadEventDeliveryStarted
	case domain.BeadStateNeedsHuman:
		// P6-16(a): the pull request path hands off in needs_human without
		// writing delivering, so a retry has to put the bead back in flight
		// itself or the successful result describes a state bd never saw.
		ev = BeadEventDeliveryRetried
	default:
		return "", fmt.Errorf("%w: %s is %s (want %s, %s or %s)", ErrNotDeliverable, bead.ID,
			string(bead.State), string(domain.BeadStateApproved), string(domain.BeadStateNeedsHuman),
			string(domain.BeadStateDelivering))
	}
	res, err := d.states.Apply(ctx, StateRequest{
		Bead: bead.ID, From: bead.State, Event: ev, Round: round, Reason: d.startReason(ev),
	})
	if err != nil {
		return "", err
	}
	return res.To, nil
}

// startReason is the BeadStateChanged reason of the delivering transition.
func (d *Deliverer) startReason(ev BeadEvent) string {
	if ev == BeadEventDeliveryRetried {
		return "retrying the delivery"
	}
	if d.safety {
		return "delivering: opening a pull request"
	}
	return "delivering: merging into the default branch"
}

// commitLeftovers implements D-14 for the delivery: whatever the engineer
// left uncommitted is committed before anything is delivered, so the
// delivered diff is the reviewed one.
func (d *Deliverer) commitLeftovers(ctx context.Context, bead domain.Bead, round int, out *DeliveryOutcome) error {
	lo, err := d.git.CommitLeftovers(ctx, bead, round)
	if err != nil {
		return err
	}
	if lo != nil && lo.Committed {
		d.host.Log().Info("committed the engineer's leftovers before delivery",
			slog.String("bead", string(bead.ID)), slog.String("commit", lo.SHA))
		out.Warnings = append(out.Warnings, fmt.Sprintf("committed leftovers as %s", deliveryShortSHA(lo.SHA)))
	}
	return nil
}

// deliverPR is the safety-on path (D-10, D-20).
func (d *Deliverer) deliverPR(ctx context.Context, req DeliveryRequest, out *DeliveryOutcome) (*DeliveryOutcome, error) {
	if d.pr == nil {
		return nil, fmt.Errorf("%w: safety is on and there is no pull request path", ErrNoDeliveryPath)
	}
	// P9-05: the pull request body quotes the bead, the implementation
	// report and every verdict, and `gh` sends it to a remote. Whatever a
	// credential rule matches is masked before it leaves the machine.
	res, err := d.pr.Deliver(ctx, gitx.PRRequest{
		Bead:     d.filter.Bead(req.Bead),
		Run:      d.host.ID(),
		Report:   d.filter.Report(req.Report),
		Verdicts: d.filter.Verdicts(req.Verdicts),
		Rounds:   out.Round,
		Base:     req.Base,
		// The visual demo is the engineer's prose too, masked like the rest.
		UserFacing: req.UserFacing,
		Demo:       d.filter.Report(&domain.ImplReport{Demo: req.Demo}).Demo,
		// D-31: an existing pull request is reused only when it is the
		// run's own.
		RunStarted: d.started,
	})
	if err != nil {
		return d.retryable(out, "the pull request could not be delivered", err)
	}
	out.Warnings = append(out.Warnings, res.Warnings...)
	for _, w := range res.Warnings {
		d.warn(req.Bead.ID, w, nil)
	}
	out.Branch, out.Target, out.PR, out.Gate = res.Branch, res.Base, res.PR, res.Gate
	out.Reason, out.Instructions = res.Reason, res.Instructions

	switch res.Status {
	case gitx.PRCreated, gitx.PRExisting:
		out.Kind, out.State = DeliveryPending, domain.BeadStateDelivering
		if res.PR != nil {
			d.host.Publish(events.PROpened{
				Meta:   d.meta(),
				Bead:   req.Bead.ID,
				URL:    res.PR.URL,
				Number: res.PR.Number,
				Branch: res.Branch,
				Base:   res.Base,
			})
		}
		d.host.Log().Info("delivery is waiting for the pull request gate",
			slog.String("bead", string(req.Bead.ID)), slog.String("gate", string(res.Gate)))
		return out, nil
	default:
		// PRPushOnly and PRNoRemote: gitx did what it could and already set
		// needs_human through its tracker, but it never announced the move.
		// Applying the edge here rewrites the same status (bd is idempotent
		// about that) and publishes the BeadStateChanged the run needs, so
		// nothing downstream thinks the bead is still delivering.
		return d.handOff(ctx, req, out, res.Reason, res.Instructions, nil)
	}
}

// deliverMerge is the safety-off path (D-10, D-20).
func (d *Deliverer) deliverMerge(ctx context.Context, req DeliveryRequest, out *DeliveryOutcome, baseline *gitx.Diff) (*DeliveryOutcome, error) {
	if d.merge == nil {
		return nil, fmt.Errorf("%w: safety is off and there is no merge path", ErrNoDeliveryPath)
	}
	res, err := d.merge.DeliverMerge(ctx, req.Bead, gitx.MergeOptions{
		CheckCommand: d.check,
		CheckTimeout: d.timeout,
		BaseSHA:      req.BaseSHA,
		Beads:        d.mergeBeads(),
	})
	if err != nil {
		// gitx returns no result on any failure path, so everything the
		// outcome can say about a failed merge comes from the
		// [gitx.DeliveryError] instead (the check result included).
		return d.mergeFailure(ctx, req, out, err, baseline)
	}
	if res == nil {
		return d.retryable(out, "the merge reported neither a result nor an error", errNoMergeResult)
	}
	// res.Branch is the branch the work was really on, which is not
	// gitx.BranchName(bead) once the bead has been retitled (P4-12).
	out.Branch, out.Target, out.MergeSHA, out.Pushed, out.Check = res.Branch, res.Target, res.Head, res.Pushed, res.Check
	reason := fmt.Sprintf("merged into %s as %s", res.Target, deliveryShortSHA(res.Head))
	if _, err := d.states.Apply(ctx, StateRequest{
		Bead: req.Bead.ID, From: domain.BeadStateDelivering, Event: BeadEventDelivered,
		Round: out.Round, Reason: reason,
	}); err != nil {
		// The work is on the default branch; only the close failed (a
		// blocker still open, D-20, or bd being unavailable). A retry finds
		// the merge already landed and finishes the close — and announces
		// the merge then. Nothing is published here (P6-40): an
		// [events.Merged] published before the close would be published
		// again by every retry, and everything that counts merges — the
		// run log fold behind `sc status`, the TUI's PRs view — would see
		// one bead merged twice.
		return d.retryable(out, "the merge landed but the bead could not be closed", err)
	}
	out.Kind, out.State, out.Reason = DeliveryMerged, domain.BeadStateClosed, reason
	d.announceMerge(req.Bead.ID, res)
	d.forget(req.Bead.ID)
	d.host.Log().Info("delivered", slog.String("bead", string(req.Bead.ID)), slog.String("sha", res.Head))
	return out, nil
}

// mergeFailure maps a failed safety-off delivery onto the D-07 table.
func (d *Deliverer) mergeFailure(ctx context.Context, req DeliveryRequest, out *DeliveryOutcome, err error, baseline *gitx.Diff) (*DeliveryOutcome, error) {
	var de *gitx.DeliveryError
	if !errors.As(err, &de) {
		return d.retryable(out, "the merge failed", err)
	}
	switch {
	case de.Conflict:
		// D-10: the worktree is left mid-rebase with the markers; the
		// engineer resolves them and the delivery is retried.
		return d.conflictRound(ctx, req, out, d.conflictOf(ctx, de.Files, de.Output),
			"the rebase onto the default branch stopped on conflicts", baseline)
	case de.Stage == gitx.StageCheck:
		return d.checkFailed(ctx, req, out, de)
	case errors.Is(de, gitx.ErrNothingToDeliver) && approvedByAll(req.Verdicts):
		return d.closeSatisfied(ctx, req, out)
	case handOffStage(de):
		return d.handOff(ctx, req, out, deliveryReason(de), "", err)
	default:
		return d.retryable(out, fmt.Sprintf("the delivery failed at %s", string(de.Stage)), err)
	}
}

// holderOf is the agent behind a bead's assignee. bd records the assignee
// as the actor `sc:<agent-id>` (beads.ActorFor), so the prefix is taken
// off; handing the raw assignee on as an agent id made the next claim
// write `sc:sc:<agent-id>`, which no lease renewal could match. An
// assignee that is not an sc actor is passed through unchanged.
func holderOf(assignee string) domain.AgentID {
	assignee = strings.TrimSpace(assignee)
	if agent, ok := beads.AgentOf(assignee); ok {
		return agent
	}
	return domain.AgentID(assignee)
}

// approvedByAll reports whether there are final verdicts and every one of
// them approves.
func approvedByAll(verdicts []domain.Verdict) bool {
	for _, v := range verdicts {
		if v.Outcome != domain.VerdictApprove {
			return false
		}
	}
	return len(verdicts) > 0
}

// closeSatisfied closes a bead whose approved branch has nothing to merge.
// D-20 refuses to close a bead whose code never landed, because its
// dependents would start on work that is not there; here the testers
// approved an empty change against the bead's acceptance criteria, which
// is the evidence that the default branch already meets them (typically
// another bead landed the same work). No sc_merge_sha is recorded and no
// merge is announced, because nothing merged.
func (d *Deliverer) closeSatisfied(ctx context.Context, req DeliveryRequest, out *DeliveryOutcome) (*DeliveryOutcome, error) {
	target, where := d.defaultBranch(ctx), "the default branch"
	if target != "" {
		where = target
	}
	reason := "the approved branch adds no commit and every tester approved it, so its acceptance criteria already hold on " + where
	if _, err := d.states.Apply(ctx, StateRequest{
		Bead: req.Bead.ID, From: domain.BeadStateDelivering, Event: BeadEventDelivered,
		Round: out.Round, Reason: reason,
	}); err != nil {
		return d.retryable(out, "the bead has nothing to merge but could not be closed", err)
	}
	out.Kind, out.State, out.Target, out.Reason = DeliveryAlreadySatisfied, domain.BeadStateClosed, target, reason
	d.forget(req.Bead.ID)
	d.warn(req.Bead.ID, "closed with nothing to merge: "+reason, nil)
	return out, nil
}

// handOffStage reports whether a delivery failure needs a person rather than
// another attempt: the repository is in a state the cannon will not resolve
// on its own.
func handOffStage(de *gitx.DeliveryError) bool {
	switch {
	case errors.Is(de, gitx.ErrDefaultBranchDiverged),
		errors.Is(de, gitx.ErrNonLinearBranch),
		errors.Is(de, gitx.ErrNothingToDeliver),
		errors.Is(de, gitx.ErrWrongBranch),
		errors.Is(de, gitx.ErrWorktreeMissing):
		return true
	default:
		return false
	}
}

// deliveryReason renders a delivery failure as one sentence.
func deliveryReason(de *gitx.DeliveryError) string {
	if de.Err != nil {
		return fmt.Sprintf("%s failed: %s", string(de.Stage), de.Err.Error())
	}
	return fmt.Sprintf("%s failed", string(de.Stage))
}

// checkFailed treats a failing check command as a qa change-request round
// (P6-06): the bead goes to changes_requested with one blocker item holding
// the command's output, which the feedback engine hands to the engineer.
func (d *Deliverer) checkFailed(ctx context.Context, req DeliveryRequest, out *DeliveryOutcome, de *gitx.DeliveryError) (*DeliveryOutcome, error) {
	command := ""
	if de.Check != nil {
		command = de.Check.Command
		out.Check = de.Check
	}
	item := d.checkItem(req.Bead.ID, out.Round, command, de.Output)
	if _, err := d.states.Apply(ctx, StateRequest{
		Bead: req.Bead.ID, From: domain.BeadStateDelivering, Event: BeadEventCheckFailed,
		Round: out.Round, Reason: item.Title,
	}); err != nil {
		return d.retryable(out, "the check failed and the bead could not be moved back", err)
	}
	out.Kind, out.State = DeliveryCheckFailed, domain.BeadStateChangesRequested
	out.Items, out.Reason = []domain.FeedbackItem{item}, item.Title
	d.host.Publish(events.RoundStarted{
		Meta:      d.meta(),
		Bead:      req.Bead.ID,
		Round:     out.Round,
		RoundKind: events.RoundCheckFailed,
		Lenses:    []domain.Lens{domain.LensQA},
	})
	d.warn(req.Bead.ID, "the check command failed at delivery; sending the bead back as a qa change request", de)
	return out, nil
}

// checkItem builds the qa feedback item a failed check raises. The id is
// unique within the bead across rounds and attempts, as feedback items must
// be (domain.FeedbackItem).
func (d *Deliverer) checkItem(id domain.BeadID, round int, command, output string) domain.FeedbackItem {
	d.mu.Lock()
	d.checks[id]++
	n := d.checks[id]
	d.mu.Unlock()
	title := "the repository's check command failed"
	if command != "" {
		title = fmt.Sprintf("the check command failed: %s", deliveryOneLine(command))
	}
	detail := strings.TrimSpace(output)
	if detail == "" {
		detail = "The check command exited non-zero and printed nothing."
	}
	return domain.FeedbackItem{
		ID:       fmt.Sprintf("check-r%d-%d", round, n),
		Severity: domain.SeverityBlocker,
		Category: DefaultCheckItemCategory,
		Title:    title,
		Detail:   detail,
		Status:   domain.ItemOpen,
	}
}

// handOff moves the bead to needs_human and records why.
func (d *Deliverer) handOff(ctx context.Context, req DeliveryRequest, out *DeliveryOutcome, reason, instructions string, cause error) (*DeliveryOutcome, error) {
	if reason == "" {
		reason = "the delivery cannot continue without a person"
	}
	if _, err := d.states.Apply(ctx, StateRequest{
		Bead: req.Bead.ID, From: out.State, Event: BeadEventBlocked, Round: out.Round, Reason: reason,
	}); err != nil {
		return d.retryable(out, "the bead could not be handed to a human", err)
	}
	out.Kind, out.State = DeliveryHandedOff, domain.BeadStateNeedsHuman
	out.Reason = reason
	if instructions != "" {
		out.Instructions = instructions
	}
	d.forget(req.Bead.ID)
	message := reason
	if out.Instructions != "" {
		message = reason + "; " + out.Instructions
	}
	d.warn(req.Bead.ID, "delivery handed to a human: "+message, cause)
	return out, nil
}

// retryable records a failure the caller may try again, leaving the bead in
// delivering. The error is returned as well as recorded.
func (d *Deliverer) retryable(out *DeliveryOutcome, reason string, err error) (*DeliveryOutcome, error) {
	out.Kind, out.Reason, out.Err = DeliveryRetryable, reason, err
	if out.State == "" {
		out.State = domain.BeadStateDelivering
	}
	d.warn(out.Bead, reason, err)
	return out, err
}

// conflictOf builds the engineer's view of a failed rebase (P5-12): the
// target branch it was rebasing onto, the conflicted files and git's output.
// The result may still be empty (git named none of the three);
// [Deliverer.conflictRound] is where that is made good, because a conflict
// reaches it from other callers too.
func (d *Deliverer) conflictOf(ctx context.Context, files []string, output string) agents.EngineerConflict {
	return agents.NewEngineerConflict(d.defaultBranch(ctx), files, output)
}

// DefaultConflictOutput is what a conflict round tells the engineer when git
// named neither a target branch, nor a conflicted file, nor any output of
// its own. It exists because an empty [agents.EngineerConflict] is refused
// by [agents.EngineerRequest.Validate] ("a resolve_conflict with no conflict
// to resolve"), so a round built from one could be demanded for ever and
// never fire. Everything that opens a conflict round does know this much.
const DefaultConflictOutput = "The worktree is in the middle of a rebase whose conflicts are still unresolved. " +
	"Run \"git status\" in the worktree for the unmerged paths."

// midRebaseOutput describes a worktree the mid-rebase probe found, for the
// engineer of the conflict round that probe opens. Git itself said nothing
// here — the delivery only looked — so the description is this package's.
func midRebaseOutput(rs RebaseState) string {
	branch := strings.TrimSpace(rs.Branch)
	if branch == "" {
		return DefaultConflictOutput
	}
	return fmt.Sprintf("The worktree is in the middle of a rebase of %s whose conflicts are still unresolved. "+
		"Run \"git status\" in the worktree for the unmerged paths.", branch)
}

// defaultBranch is the branch a delivery rebases onto; the empty string when
// it cannot be resolved (the conflict then names no target, which the prompt
// tolerates).
func (d *Deliverer) defaultBranch(ctx context.Context) string {
	if d.git == nil {
		return ""
	}
	branch, err := d.git.DefaultBranch(ctx)
	if err != nil {
		d.host.Log().Debug("could not resolve the default branch for a conflict round", slog.Any("err", err))
		return ""
	}
	return branch
}

// ConflictFrom maps a delivery failure onto the engineer's resolve-conflict
// input (P5-12). [agents.EngineerConflict] deliberately does not import
// internal/gitx, so this is the one place that copies Conflict, Files and
// Output across; target is the branch the work was being rebased onto.
//
// The second result is false when err is not a rebase conflict, in which
// case the conflict is the zero value and no conflict round is owed.
func ConflictFrom(err error, target string) (agents.EngineerConflict, bool) {
	var de *gitx.DeliveryError
	if !errors.As(err, &de) || !de.Conflict {
		return agents.EngineerConflict{}, false
	}
	return agents.NewEngineerConflict(target, de.Files, de.Output), true
}

// ConflictFromResume maps what a resume found in a worktree
// ([gitx.ResumeEntry]: Conflict, ConflictFiles) onto the same engineer
// input, for the conflict round a resumed run owes (P6-15, P5-12).
func ConflictFromResume(e gitx.ResumeEntry, target string) (agents.EngineerConflict, bool) {
	if !e.Conflict {
		return agents.EngineerConflict{}, false
	}
	return agents.NewEngineerConflict(target, e.ConflictFiles, e.Reason), true
}

// conflictRound sends the bead back to its engineer in resolve-conflict mode
// (D-10) and registers the pending round the work source offers. The round
// does not count against max_review_rounds, so the bead keeps its round
// number; it does count against MaxConflictRounds, and a bead that exhausts
// those is handed to a human instead.
//
// baseline is the branch diff taken before the delivery that conflicted; it
// is what [Deliverer.Resolved] measures the resolution against (D-09). A nil
// baseline means the branch could not be diffed, which counts as
// "everything changed" and buys the resolution a full review.
func (d *Deliverer) conflictRound(ctx context.Context, req DeliveryRequest, out *DeliveryOutcome, conflict agents.EngineerConflict, reason string, baseline *gitx.Diff) (*DeliveryOutcome, error) {
	if conflict.Empty() {
		// agents refuses a resolve_conflict request with nothing in it, so
		// an empty conflict is a round that can be offered but never fired.
		conflict = agents.NewEngineerConflict("", nil, DefaultConflictOutput)
	}
	attempt := d.peekAttempt(req.Bead.ID)
	if attempt > d.maxRounds {
		return d.handOff(ctx, req, out,
			fmt.Sprintf("%s and %d conflict rounds did not resolve it", reason, d.maxRounds), "", nil)
	}
	agent := d.engineerFor(req, out.Round, attempt)
	if out.State != domain.BeadStateInProgress {
		if _, err := d.states.Apply(ctx, StateRequest{
			Bead: req.Bead.ID, From: out.State, Event: BeadEventConflict,
			Agent: agent, Round: out.Round, Reason: reason,
		}); err != nil {
			// The round was never opened, so it must not be counted: the
			// caller's answer to DeliveryRetryable is to deliver again, and
			// a budget spent on bd hiccups would park the bead in
			// needs_human having fired no engineer at all.
			return d.retryable(out, "the conflict round could not be opened", err)
		}
	}
	// The bead really is with its engineer now; this attempt is spent.
	d.spendAttempt(req.Bead.ID, attempt)
	bead := req.Bead
	bead.State = domain.BeadStateInProgress
	pending := PendingConflict{
		Bead:      bead,
		Round:     out.Round,
		Attempt:   attempt,
		Agent:     agent,
		Conflict:  conflict,
		Diff:      baseline,
		StartedAt: d.host.Now(),
		Request:   req,
	}
	d.mu.Lock()
	d.pending[req.Bead.ID] = pending
	d.mu.Unlock()

	out.Kind, out.State, out.Conflict, out.Reason = DeliveryConflict, domain.BeadStateInProgress, conflict, reason
	commit := ""
	if pending.Diff != nil {
		commit = pending.Diff.Head()
	}
	d.host.Publish(events.RoundStarted{
		Meta:      d.meta(),
		Bead:      req.Bead.ID,
		Round:     out.Round,
		RoundKind: events.RoundConflict,
		Commit:    commit,
	})
	d.host.Log().Info("delivery conflict: sending the bead back to its engineer",
		slog.String("bead", string(req.Bead.ID)), slog.String("agent", string(agent)),
		slog.Int("attempt", attempt), slog.Any("files", conflict.Files))
	return out, nil
}

// snapshotDiff takes the branch diff a later D-09 measurement compares
// against. It is only called before a delivery path runs, while the bead's
// own branch is still checked out: a conflicted rebase is left in progress
// by gitx, and mid-rebase HEAD is the commit the branch is being rebased
// onto, so a diff taken then describes nothing. A failure is not fatal: a
// nil diff means "everything changed", which sends the bead back for a full
// review rather than skipping one.
func (d *Deliverer) snapshotDiff(ctx context.Context, id domain.BeadID) *gitx.Diff {
	if d.git == nil {
		return nil
	}
	diff, err := d.git.Diff(ctx, id)
	if err != nil {
		d.host.Log().Debug("could not snapshot the diff before a conflict round",
			slog.String("bead", string(id)), slog.Any("err", err))
		return nil
	}
	return diff
}

// engineerFor names the engineer a conflict round is handed to: the caller's
// choice, else the agent bd records as the bead's holder, else a minted id
// in the scheduler's shape with a conflict suffix so it does not collide
// with the review round's engineer.
func (d *Deliverer) engineerFor(req DeliveryRequest, round, attempt int) domain.AgentID {
	if req.Agent != "" {
		return req.Agent
	}
	if a := holderOf(req.Bead.Assignee); a != "" {
		return a
	}
	id := fmt.Sprintf("eng-%s-r%d-conflict", req.Bead.ID, round)
	if attempt > 1 {
		id = fmt.Sprintf("%s%d", id, attempt)
	}
	return domain.AgentID(id)
}

// peekAttempt numbers the conflict round a delivery is about to open —
// one more than the rounds it has already had — without spending it. The
// count is only committed by [Deliverer.spendAttempt], once the bead has
// actually moved to its engineer, so a delivery that failed to open the
// round keeps its budget (MaxConflictRounds bounds rounds an engineer was
// given, not bd write failures).
func (d *Deliverer) peekAttempt(id domain.BeadID) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.attempts[id] + 1
}

// spendAttempt records the conflict round [Deliverer.peekAttempt] numbered
// as opened. It never lowers the count, so it is safe to call twice for one
// round.
func (d *Deliverer) spendAttempt(id domain.BeadID, attempt int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if attempt > d.attempts[id] {
		d.attempts[id] = attempt
	}
}

// forget drops the per-bead bookkeeping of a delivery that ended.
func (d *Deliverer) forget(id domain.BeadID) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.pending, id)
	delete(d.attempts, id)
	delete(d.checks, id)
}

// announceMerge publishes the [events.Merged] of a safety-off delivery,
// once per bead (P6-40).
//
// It is called after the close, not before it: a merge whose close failed
// is a [DeliveryRetryable] outcome the caller answers by delivering again,
// and gitx's already-landed check then finishes the close on the second
// attempt. Announcing before the close would therefore announce the same
// commit once per attempt, and everything that counts merges — the run log
// fold behind `sc status`, the TUI's PRs view — would report one bead
// merged twice. The ledger is belt and braces on top of that ordering: a
// caller that re-delivers a bead it still believes is `delivering` after
// the close landed would otherwise reach here a second time.
func (d *Deliverer) announceMerge(id domain.BeadID, res *gitx.MergeResult) {
	d.mu.Lock()
	announced := d.merged[id]
	d.merged[id] = true
	d.mu.Unlock()
	if announced {
		d.host.Log().Debug("the merge was already announced; not publishing it again",
			slog.String("bead", string(id)), slog.String("sha", res.Head))
		return
	}
	d.host.Publish(events.Merged{
		Meta:   d.meta(),
		Bead:   id,
		SHA:    res.Head,
		Branch: res.Target,
		Pushed: res.Pushed,
	})
}

// announced reports whether the delivery has already published an
// [events.Merged] for this bead (P6-40).
func (d *Deliverer) announced(id domain.BeadID) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.merged[id]
}

// DeliverySettler is what something that ends a delivery elsewhere tells:
// the delivery is over, so the deliverer may drop what it was keeping for
// it. *Deliverer satisfies it.
//
// Only the safety-off path ends inside the deliverer (the merge closes the
// bead, the hand-off parks it). A safety-on delivery correctly stops at
// `delivering` behind its gh:pr gate (D-20), and the thing that ends it is
// the gate poller closing the bead one poll — or one human merge — later
// (P6-10). Without this seam the conflict attempts, the check-item counter
// and any pending conflict of every delivered bead would stay in the
// deliverer's maps for the life of the run (P6-41).
type DeliverySettler interface {
	// Settle is called with the bead whose delivery ended.
	Settle(id domain.BeadID)
}

// *Deliverer is the production DeliverySettler.
var _ DeliverySettler = (*Deliverer)(nil)

// Settle implements [DeliverySettler]: the delivery of this bead ended
// somewhere else — the gate poller closed it, a human parked it — so the
// bookkeeping the deliverer kept for it is dropped (P6-41). It is
// idempotent and safe to call for a bead the deliverer never saw.
func (d *Deliverer) Settle(id domain.BeadID) { d.forget(id) }

// Observe is [Settle] driven by the run's event stream, for an assembly
// that would rather subscribe than call: hand it every event (as a
// [PublisherFunc], or from a bus subscriber) and a bead that reaches a
// settled state — closed, needs_human, failed (see [BeadStateSettled]) —
// or whose merge is announced is settled.
//
// An escalated bead is not settled: the product owner still owes it a
// ruling and the delivery may yet be retried (D-08). The deliverer's own
// events reach it too when it is subscribed to the same bus, which is
// harmless: it has already forgotten those beads itself.
func (d *Deliverer) Observe(ev events.Event) {
	switch e := ev.(type) {
	case events.BeadStateChanged:
		if e.Bead != "" && BeadStateSettled(e.To) {
			d.Settle(e.Bead)
		}
	case events.Merged:
		if e.Bead != "" {
			d.Settle(e.Bead)
		}
	}
}

// tracking reports how many beads the deliverer is keeping bookkeeping
// for: a conflict round outstanding, conflict attempts spent, or check
// items raised. It is what [Deliverer.Settle] empties.
func (d *Deliverer) tracking() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	ids := map[domain.BeadID]bool{}
	for id := range d.pending {
		ids[id] = true
	}
	for id := range d.attempts {
		ids[id] = true
	}
	for id := range d.checks {
		ids[id] = true
	}
	return len(ids)
}

// Pending returns the conflict rounds still outstanding, ordered by bead id.
func (d *Deliverer) Pending() []PendingConflict {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]PendingConflict, 0, len(d.pending))
	for _, p := range d.pending {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Bead.ID < out[j].Bead.ID })
	return out
}

// PendingFor returns the conflict round outstanding for one bead.
func (d *Deliverer) PendingFor(id domain.BeadID) (PendingConflict, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	p, ok := d.pending[id]
	return p, ok
}

// Demands implements [WorkSource]: one engineer firing per outstanding
// conflict round, re-offered every tick until [Deliverer.Resolved] or
// [Deliverer.AbandonConflict] settles it (the scheduler drops the demand
// while its agent is in flight). The payload is the [PendingConflict], whose
// Conflict field is what an [agents.EngineerRequest] in
// [agents.EngineerResolveConflict] mode needs (P5-12).
func (d *Deliverer) Demands(context.Context) ([]Demand, error) {
	pending := d.Pending()
	out := make([]Demand, 0, len(pending))
	for _, p := range pending {
		if p.Bead.State != domain.BeadStateInProgress {
			// The engineer's work is done and only a transition after it
			// failed (see [Deliverer.Resolved]); re-firing the round would
			// undo it. The round stays registered so Resolved can be
			// retried and AbandonConflict still has something to give up.
			continue
		}
		out = append(out, Demand{
			Kind:      DemandImplement,
			Bead:      p.Bead.ID,
			BeadTitle: p.Bead.Title,
			Round:     p.Round,
			Task:      events.TaskResolveConflict,
			Claim:     ClaimRework,
			// The deliverer already moved the bead to in_progress (D-10),
			// so the claim is a hand-over, not a transition.
			From:    domain.BeadStateInProgress,
			HeldBy:  holderOf(p.Bead.Assignee),
			Agent:   p.Agent,
			Payload: p,
		})
	}
	return out, nil
}

// Holds implements [BeadHolder]: the deliverer holds a bead from the moment
// it opens a conflict round until the round is resolved, abandoned or the
// delivery ends, so no other work source is offered that bead meanwhile.
func (d *Deliverer) Holds(bead domain.BeadID) bool {
	if d == nil {
		return false
	}
	_, ok := d.PendingFor(bead)
	return ok
}

// Resolved is called when the engineer of a conflict round has finished.
//
// It applies D-09 to what that engineer did: when the resolution changed no
// more than the re-review threshold the bead is re-delivered straight away,
// with no new review (D-10) — it walks in_progress → in_review → approved so
// the D-07 table stays honest about where the bead has been — and otherwise
// it stops at in_review and lets the feedback engine run a full round. A
// bead with no diff to compare against is treated as "everything changed".
//
// The pending round is forgotten only once the bead has actually moved. If
// a bd write fails the outcome is [DeliveryRetryable] and the round is
// still registered, so this method can be called again (it resumes at the
// transition that failed) and [Deliverer.AbandonConflict] still has a bead
// to hand to a human. A conflict round that vanished with its bead left in
// in_progress would be offered by no work source and reachable by no
// caller.
func (d *Deliverer) Resolved(ctx context.Context, id domain.BeadID) (*DeliveryOutcome, error) {
	p, ok := d.PendingFor(id)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoConflictRound, id)
	}
	ratio, full := d.reReview(ctx, p)
	out := &DeliveryOutcome{
		Bead: id, Round: p.Round, Safety: d.safety, Branch: gitx.BranchName(p.Bead),
		State: p.Bead.State, Ratio: ratio,
	}
	if p.Bead.State != domain.BeadStateInReview {
		if _, err := d.states.Apply(ctx, StateRequest{
			Bead: id, From: domain.BeadStateInProgress, Event: BeadEventSubmitted,
			Round: p.Round, Reason: "conflict resolved",
		}); err != nil {
			return d.retryable(out, "the resolved conflict could not be submitted", err)
		}
		p.Bead.State = domain.BeadStateInReview
		d.rememberConflict(p)
	}
	out.State = domain.BeadStateInReview
	if full {
		d.dropConflict(id)
		out.Kind = DeliveryNeedsReview
		out.Reason = fmt.Sprintf("the conflict resolution changed %d of %d lines, above the %.0f%% re-review threshold",
			ratio.Delta, ratio.Total, d.threshold*100)
		d.host.Log().Info("conflict resolution needs a full re-review (D-09)",
			slog.String("bead", string(id)), slog.Float64("ratio", ratio.Ratio))
		return out, nil
	}
	if _, err := d.states.Apply(ctx, StateRequest{
		Bead: id, From: domain.BeadStateInReview, Event: BeadEventApproved,
		Round: p.Round, Reason: "conflict resolved; no re-review needed (D-09)",
	}); err != nil {
		return d.retryable(out, "the resolved conflict could not be approved", err)
	}
	d.dropConflict(id)
	req := p.Request
	req.Bead = p.Bead
	req.Bead.State = domain.BeadStateApproved
	req.Round = p.Round
	res, err := d.Deliver(ctx, req)
	if res != nil {
		res.Ratio = ratio
	}
	return res, err
}

// reReview applies D-09 to a conflict round: it returns the measurement and
// whether every tester must review again.
//
// It compares the two change sets — the branch's diff against its merge-base
// before the delivery and again after the resolution — rather than the two
// branch tips. A rebase moves the tip by every upstream commit as well as by
// the engineer's resolution, so [gitx.ChangeRatio]'s tip-to-tip delta counts
// the whole default branch's movement as the engineer's work: on any busy
// branch that is more than the change set itself, and every conflict,
// however trivial, would score above the threshold and buy a three-lens
// re-review. [gitx.ChangeSetRatio] compares the lines the two patches add
// and remove instead, which upstream's own commits are in neither of.
// Tip-to-tip is still the fallback for a diff too large to have a patch,
// where it over-reports and so errs towards a review.
func (d *Deliverer) reReview(ctx context.Context, p PendingConflict) (gitx.ChangeRatio, bool) {
	if d.git == nil {
		// Nothing to measure with: the delivery has no git of its own, so
		// the resolution is trusted and re-delivered.
		return gitx.ChangeRatio{}, false
	}
	if p.Diff == nil {
		// The diff before the conflict round could not be taken, so how
		// much moved is unknown: err on the side of a full review (D-09).
		return gitx.ChangeRatio{Ratio: 1}, true
	}
	rs, err := d.git.RebaseState(ctx, p.Bead.ID)
	switch {
	case err != nil:
		d.warn(p.Bead.ID, "the conflict resolution could not be measured; reviewing it again", err)
		return gitx.ChangeRatio{Ratio: 1}, true
	case rs.InProgress:
		// The engineer stopped short of "git rebase --continue", which its
		// prompt asks for, so the resolved change set does not exist yet
		// and there is nothing to measure. gitx finishes such a rebase on
		// the next delivery, but the review decision has to be made now.
		d.warn(p.Bead.ID, "the rebase was left unfinished, so the resolution could not be measured; reviewing it again", nil)
		return gitx.ChangeRatio{Ratio: 1}, true
	}
	current, err := d.git.Diff(ctx, p.Bead.ID)
	if err != nil {
		d.warn(p.Bead.ID, "the conflict resolution could not be measured; reviewing it again", err)
		return gitx.ChangeRatio{Ratio: 1}, true
	}
	if ratio, ok := gitx.ChangeSetRatio(p.Diff, current); ok {
		return ratio, ratio.Exceeds(d.threshold)
	}
	ratio, err := d.git.ChangeRatio(ctx, p.Bead.ID, p.Diff, current)
	if err != nil {
		d.warn(p.Bead.ID, "the conflict resolution could not be measured; reviewing it again", err)
		return gitx.ChangeRatio{Ratio: 1}, true
	}
	return ratio, ratio.Exceeds(d.threshold)
}

// rememberConflict stores an updated conflict round.
func (d *Deliverer) rememberConflict(p PendingConflict) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pending[p.Bead.ID] = p
}

// dropConflict stops offering a conflict round, without forgetting how many
// the delivery has had: the re-delivery may conflict again.
func (d *Deliverer) dropConflict(id domain.BeadID) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.pending, id)
}

// AbandonConflict gives up on a conflict round: the bead goes to needs_human
// and the round stops being offered. Use it when the engineer could not be
// fired or failed for good.
func (d *Deliverer) AbandonConflict(ctx context.Context, id domain.BeadID, reason string, cause error) error {
	p, ok := d.PendingFor(id)
	if !ok {
		return fmt.Errorf("%w: %s", ErrNoConflictRound, id)
	}
	if strings.TrimSpace(reason) == "" {
		reason = "the delivery conflict was not resolved"
	}
	out := &DeliveryOutcome{Bead: id, Round: p.Round, Safety: d.safety, State: p.Bead.State}
	req := p.Request
	req.Bead = p.Bead
	if _, err := d.handOff(ctx, req, out, reason, "", cause); err != nil {
		return err
	}
	return nil
}

// RedeliverPR implements [ResumeHandler]: a resumed run found a pull request
// for a bead, so the (idempotent) pull request delivery is run again to
// recreate its gh:pr gate (D-20). A bead the resume already settled is left
// alone; a run with safety off settles the pull request itself (see
// [Deliverer.settlePR]).
func (d *Deliverer) RedeliverPR(ctx context.Context, e gitx.ResumeEntry) error {
	if !d.safety {
		return d.settlePR(ctx, e)
	}
	bead := e.Bead
	bead.State = e.State
	if e.PR != nil {
		bead.PRURL, bead.PRNumber = e.PR.URL, e.PR.Number
	}
	switch bead.State {
	case domain.BeadStateApproved, domain.BeadStateDelivering, domain.BeadStateNeedsHuman:
	default:
		d.host.Log().Debug("resume: nothing to redeliver",
			slog.String("bead", string(bead.ID)), slog.String("state", string(bead.State)))
		return nil
	}
	_, err := d.Deliver(ctx, DeliveryRequest{Bead: bead, Round: bead.Round})
	return err
}

// settlePR is RedeliverPR with safety off: the run was started with safety
// on, so a bead may be waiting behind a pull request, and with safety off
// nothing polls its gate. A merged pull request closes the bead. An open one
// is landed the safety-off way — rebased, checked and fast-forwarded like any
// other bead — and then closed with a comment naming the commit, unless its
// branch on the remote has commits the local one lacks: someone pushed to
// it, and landing the local branch would leave their work behind, so it is
// left to a human.
func (d *Deliverer) settlePR(ctx context.Context, e gitx.ResumeEntry) error {
	if d.settler == nil || e.PR == nil {
		d.warn(e.Bead.ID, "a pull request exists but this run has safety off; leaving it to a human", nil)
		return nil
	}
	bead := e.Bead
	bead.State = e.State
	bead.PRURL, bead.PRNumber = e.PR.URL, e.PR.Number
	switch bead.State {
	case domain.BeadStateApproved, domain.BeadStateDelivering, domain.BeadStateNeedsHuman:
	default:
		d.host.Log().Debug("resume: nothing to settle",
			slog.String("bead", string(bead.ID)), slog.String("state", string(bead.State)))
		return nil
	}
	n := e.PR.Number
	merged := strings.EqualFold(e.PRState, "MERGED")
	if !merged {
		inStep, err := d.settler.InStep(ctx, bead)
		if err != nil {
			d.warn(bead.ID, fmt.Sprintf("pull request #%d could not be compared with the local branch; leaving it to a human", n), err)
			return nil
		}
		if !inStep {
			d.warn(bead.ID, fmt.Sprintf("pull request #%d has commits the local branch lacks; leaving it to a human", n), nil)
			return nil
		}
	}
	if err := d.settler.ClearGate(ctx, bead.ID, fmt.Sprintf("safety is off; settling pull request #%d directly", n)); err != nil {
		d.warn(bead.ID, fmt.Sprintf("the gate for pull request #%d could not be cleared; leaving it to a human", n), err)
		return nil
	}
	if merged {
		return d.closeMerged(ctx, bead, n)
	}
	out, err := d.Deliver(ctx, DeliveryRequest{Bead: bead, Round: bead.Round})
	if err != nil {
		return err
	}
	if out.Kind != DeliveryMerged {
		d.warn(bead.ID, fmt.Sprintf("pull request #%d stays open: the bead did not land yet (%s); close it once it has", n, out.Kind), nil)
		return nil
	}
	comment := fmt.Sprintf("swarm-cannon landed this bead on %s as %s with safety off (rebased, checked and fast-forwarded), so this pull request is closed.",
		out.Target, out.MergeSHA)
	if err := d.settler.ClosePR(ctx, n, comment); err != nil {
		d.warn(bead.ID, fmt.Sprintf("pull request #%d landed as %s but could not be closed", n, deliveryShortSHA(out.MergeSHA)), err)
	}
	return nil
}

// closeMerged closes a bead whose pull request a human already merged.
func (d *Deliverer) closeMerged(ctx context.Context, bead domain.Bead, pr int) error {
	state, err := d.startDelivering(ctx, bead, bead.Round)
	if err != nil {
		return err
	}
	if _, err := d.states.Apply(ctx, StateRequest{
		Bead: bead.ID, From: state, Event: BeadEventDelivered,
		Round: bead.Round, Reason: fmt.Sprintf("pull request #%d merged", pr),
	}); err != nil {
		return err
	}
	d.mu.Lock()
	announced := d.merged[bead.ID]
	d.merged[bead.ID] = true
	d.mu.Unlock()
	if !announced {
		d.host.Publish(events.Merged{Meta: d.meta(), Bead: bead.ID, PRNumber: pr, Pushed: true})
	}
	d.forget(bead.ID)
	return nil
}

// Redeliver implements [ResumeHandler]: a resumed run found a bead the
// crash left in delivering with no pull request to point at and no
// conflict to resolve, because the process died between the delivering
// status and the delivery itself (P9-03). The delivery is simply run
// again: [Deliverer.Deliver] is idempotent about the status — a bead
// already delivering is neither re-announced nor refused (startDelivering)
// — and every stage under it is a retry of the same attempt, so a rebase
// that already happened, a merge that already landed and a pull request
// that already exists are all recognised rather than repeated.
//
// A bead reconciliation moved somewhere else, and one whose conflict round
// is already pending, are left alone: this is the last resort for the one
// state nothing else in the run can move.
func (d *Deliverer) Redeliver(ctx context.Context, e gitx.ResumeEntry) error {
	bead := e.Bead
	bead.State = e.State
	if bead.State != domain.BeadStateDelivering {
		d.host.Log().Debug("resume: nothing to redeliver",
			slog.String("bead", string(bead.ID)), slog.String("state", string(bead.State)))
		return nil
	}
	if _, ok := d.PendingFor(bead.ID); ok {
		return nil
	}
	d.host.Log().Info("resume: finishing the delivery the crash interrupted",
		slog.String("bead", string(bead.ID)), slog.String("reason", e.Reason))
	_, err := d.Deliver(ctx, DeliveryRequest{Bead: bead, Round: bead.Round})
	return err
}

// ConflictRound implements [ResumeHandler]: a resumed run found a worktree
// left mid-rebase, so the bead owes its engineer a conflict round before
// anything else can happen to it (D-10). The bead is moved to in_progress
// when it is not there already and the round is offered to the scheduler.
func (d *Deliverer) ConflictRound(ctx context.Context, e gitx.ResumeEntry) error {
	bead := e.Bead
	bead.State = e.State
	if _, ok := d.PendingFor(bead.ID); ok {
		return nil
	}
	conflict, ok := ConflictFromResume(e, d.defaultBranch(ctx))
	if !ok {
		conflict = agents.NewEngineerConflict(d.defaultBranch(ctx), e.ConflictFiles, e.Reason)
	}
	round := bead.Round
	out := &DeliveryOutcome{
		Bead: bead.ID, Round: round, Safety: d.safety,
		Branch: gitx.BranchName(bead), State: bead.State,
	}
	switch bead.State {
	case domain.BeadStateInProgress, domain.BeadStateDelivering:
	default:
		// The bead is somewhere the conflict edge cannot start from; record
		// the round without moving it, so the engineer is still fired.
		out.State = domain.BeadStateInProgress
	}
	req := DeliveryRequest{Bead: bead, Round: round, Agent: holderOf(bead.Assignee)}
	res, err := d.conflictRound(ctx, req, out, conflict,
		"the worktree was left mid-rebase before the restart", nil)
	if err != nil {
		return err
	}
	if res.Kind != DeliveryConflict {
		return fmt.Errorf("orchestrator: resume: %s: %s", bead.ID, res.Reason)
	}
	return nil
}

// DeliveryResumeHandler is the [ResumeHandler] every assembly gives its
// run (P6-15, P9-03). All three hand-offs belong to the delivery handoff,
// which is built after the run and so cannot be named in the run's
// options, hence the function: it is the same late-bound indirection the
// supervisor and the scheduler use, and like them it is only ever called
// once the assembly has finished — the run acts on a resume inside
// [Run.Start].
//
// It lives here rather than in the command layer so that the end-to-end
// and crash-recovery rigs act on a resume through the very type `sc run`
// does, instead of through a look-alike of their own.
//
// A deliverer that is somehow still missing is an assembly bug, not a
// resume failure, so it is reported rather than silently skipped: the run
// turns the error into a warning naming the bead.
type DeliveryResumeHandler struct {
	// Deliverer returns the run's delivery handoff. Required.
	Deliverer func() *Deliverer
}

// DeliveryResumeHandler is a ResumeHandler.
var _ ResumeHandler = DeliveryResumeHandler{}

// RedeliverPR re-runs the idempotent pull request delivery for a bead whose
// pull request already exists, so its gh:pr gate is recreated (D-20).
func (h DeliveryResumeHandler) RedeliverPR(ctx context.Context, e gitx.ResumeEntry) error {
	d, err := h.deliverer("re-run the pull request delivery")
	if err != nil {
		return err
	}
	return d.RedeliverPR(ctx, e)
}

// Redeliver finishes a delivery a crash interrupted before it had a pull
// request or a conflict to point at (P9-03).
func (h DeliveryResumeHandler) Redeliver(ctx context.Context, e gitx.ResumeEntry) error {
	d, err := h.deliverer("finish the interrupted delivery")
	if err != nil {
		return err
	}
	return d.Redeliver(ctx, e)
}

// ConflictRound sends a bead whose worktree was left mid-rebase back to its
// engineer as a conflict round (D-10).
func (h DeliveryResumeHandler) ConflictRound(ctx context.Context, e gitx.ResumeEntry) error {
	d, err := h.deliverer("open the conflict round")
	if err != nil {
		return err
	}
	return d.ConflictRound(ctx, e)
}

// deliverer reads the late-bound handoff, or says what could not be done
// without it.
func (h DeliveryResumeHandler) deliverer(what string) (*Deliverer, error) {
	if h.Deliverer != nil {
		if d := h.Deliverer(); d != nil {
			return d, nil
		}
	}
	return nil, fmt.Errorf("the run has no delivery handoff to %s with", what)
}

// ------------------------------------------------- the resume guard (P6-37)

// The resume is the one bead-status writer outside this package: gitx
// reconciles branch state into bead state after a crash and writes the
// answer through a [gitx.ResumeTracker], which in production is
// *beads.Client itself. That made it the second writer that chose its own
// edges — "the recorded pull request is no longer open or merged" moves a
// bead to needs_human from every non-closed state, `failed` included, and
// D-07 has no edge out of failed at all.
//
// [ResumeTracker] closes that hole from the orchestrator's side, where the
// D-07 table lives. It is a [gitx.ResumeTracker] that wraps the real one
// and refuses to write a status the table has no edge for, reading the
// state bd has the bead in right now to know where the edge starts (D-06:
// bd is the source of truth, and the resume's own view of the bead is as
// old as the crash).
//
// It checks rather than applies: [StateMachine.Apply] would publish an
// [events.BeadStateChanged] of its own, and [Run.reconcileResume] already
// publishes exactly one per entry gitx marked Applied. Two announcements
// of one move would be worse than the guard is good.

// ResumeBeadReader is the read the resume guard needs: the status bd has a
// bead in right now, so the edge a resume wants to take can be checked
// against the D-07 table before anything is written. That is the same read
// the gate poller makes, so it is the same interface — one definition per
// concept — under the name the resume guard's own options use.
type ResumeBeadReader = GateBeadReader

// *beads.Client is the production bead store and reader of a resume.
var (
	_ ResumeBeadReader   = (*beads.Client)(nil)
	_ gitx.ResumeTracker = (*beads.Client)(nil)
)

// Resume guard errors, matched with errors.Is.
var (
	// ErrNoResumeStore means [NewResumeTracker] was given nothing to write
	// through.
	ErrNoResumeStore = errors.New("orchestrator: the resume tracker has no bead store")
	// ErrNoResumeReader means [NewResumeTracker] was given no bead reader,
	// so no edge could be checked and the guard would be a lie.
	ErrNoResumeReader = errors.New("orchestrator: the resume tracker has no bead reader")
	// ErrNotAResumeEdge means the resume asked for a state no D-07 event
	// leads to from a resume ([ResumeEvent]).
	ErrNotAResumeEdge = errors.New("orchestrator: a resume does not write this state")
	// ErrResumeStateUnknown means bd could not say what state the bead is
	// in, so the edge could not be checked and nothing was written.
	ErrResumeStateUnknown = errors.New("orchestrator: the bead's current state could not be read")
)

// ResumeEvent is the D-07 event a resume raises to reach a state, and
// whether a resume may write that state at all.
//
// A resume reconciles git into bd; the three answers it can reach are:
//
//	closed       the branch landed on the default branch before the crash
//	             (BeadEventDelivered, from delivering)
//	needs_human  the recorded pull request is gone, or the branch is
//	             (BeadEventBlocked, from any state still in flight)
//	failed       nothing writes it today, but the exit exists (D-07)
//
// Every other state is somebody's live work and is not a resume's to
// write, so the guard refuses it with [ErrNotAResumeEdge] rather than
// guessing an edge.
func ResumeEvent(to domain.BeadState) (BeadEvent, bool) {
	switch to {
	case domain.BeadStateClosed:
		return BeadEventDelivered, true
	case domain.BeadStateNeedsHuman:
		return BeadEventBlocked, true
	case domain.BeadStateFailed:
		return BeadEventFailed, true
	default:
		return "", false
	}
}

// ResumeTrackerOptions configures [NewResumeTracker].
type ResumeTrackerOptions struct {
	// Store is the tracker the writes go to once they are allowed.
	// Required; *beads.Client is the production one.
	Store gitx.ResumeTracker
	// Beads reads the state bd has a bead in. Required: without it the
	// guard could not tell where an edge starts.
	Beads ResumeBeadReader
	// Statuses resolves the repository's own custom statuses, so a bead
	// with a foreign status is never written (P3-14, P6-12). Nil still
	// resolves every D-07 state.
	Statuses beads.StatusMap
	// Logger records the refusals; nil means slog.Default().
	Logger *slog.Logger
}

// ResumeTracker is a [gitx.ResumeTracker] that checks every bead-status
// write of a resume against the D-07 table before letting it through
// (P6-37). A write the table has no edge for is refused with the same
// errors [Transition] returns ([ErrInvalidTransition],
// [ErrNotWorkflowState], [ErrForeignStatus]), which gitx records as the
// entry's Err and leaves not applied — so [Run.reconcileResume] warns and
// publishes nothing, exactly as it does for a bd failure.
type ResumeTracker struct {
	store    gitx.ResumeTracker
	beads    ResumeBeadReader
	statuses beads.StatusMap
	log      *slog.Logger
}

// *ResumeTracker is a drop-in for the tracker gitx.NewResumer takes.
var _ gitx.ResumeTracker = (*ResumeTracker)(nil)

// NewResumeTracker wraps store in the D-07 guard. Pass the result to
// [gitx.NewResumer] in place of the bead client:
//
//	tracker, err := orchestrator.NewResumeTracker(orchestrator.ResumeTrackerOptions{
//		Store: client, Beads: client, Statuses: statuses,
//	})
//	resumer, err := gitx.NewResumer(manager, tracker)
//
// It needs no run, so it can be built before the [Run] it belongs to,
// which is the order the assembly has to use ([Options.Resumer] is set
// before [New]).
func NewResumeTracker(opts ResumeTrackerOptions) (*ResumeTracker, error) {
	if opts.Store == nil {
		return nil, ErrNoResumeStore
	}
	if opts.Beads == nil {
		return nil, ErrNoResumeReader
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	return &ResumeTracker{store: opts.Store, beads: opts.Beads, statuses: opts.Statuses, log: log}, nil
}

// SetStatus writes the reconciled status once the edge to it is one the
// D-07 table has.
func (t *ResumeTracker) SetStatus(ctx context.Context, id domain.BeadID, state domain.BeadState) (beads.Issue, error) {
	if err := t.guard(ctx, id, state); err != nil {
		return beads.Issue{}, err
	}
	return t.store.SetStatus(ctx, id, state)
}

// Update applies the patch. A patch that carries no status — which is all
// gitx sends, the sc_merge_sha metadata of a merge found on resume — is
// not a status write and goes straight through; one that does is guarded
// like [ResumeTracker.SetStatus].
func (t *ResumeTracker) Update(ctx context.Context, id domain.BeadID, p beads.Patch) (beads.Issue, error) {
	if p.Status != "" {
		if err := t.guard(ctx, id, p.Status); err != nil {
			return beads.Issue{}, err
		}
	}
	return t.store.Update(ctx, id, p)
}

// Close closes the bead once delivering --delivered--> closed is legal for
// it. A close bd refuses because a gate still blocks the bead comes back
// unwrapped, so gitx's [beads.ErrBlockedOpen] check still recognises it
// and leaves the bead to the gate poller (D-20).
func (t *ResumeTracker) Close(ctx context.Context, id domain.BeadID, reason string) (beads.Issue, error) {
	if err := t.guard(ctx, id, domain.BeadStateClosed); err != nil {
		return beads.Issue{}, err
	}
	return t.store.Close(ctx, id, reason)
}

// guard refuses a write the D-07 table has no edge for.
//
// A bead bd already has in the target state is written again rather than
// refused: the table has no self-edges, but "the bead is already where the
// resume wants it" is a crash between the write and the record of it, not
// a violation, and bd is idempotent about a status it already holds.
func (t *ResumeTracker) guard(ctx context.Context, id domain.BeadID, to domain.BeadState) error {
	ev, ok := ResumeEvent(to)
	if !ok {
		return t.refuse(id, to, fmt.Errorf("%w: %s", ErrNotAResumeEdge, string(to)))
	}
	from, err := t.current(ctx, id)
	if err != nil {
		return t.refuse(id, to, err)
	}
	if from == to {
		return nil
	}
	if _, err := Transition(from, ev); err != nil {
		return t.refuse(id, to, err)
	}
	return nil
}

// current is the state bd has the bead in, through the P6-12 guard so a
// foreign or read-only status is refused rather than transitioned.
func (t *ResumeTracker) current(ctx context.Context, id domain.BeadID) (domain.BeadState, error) {
	issues, err := t.beads.Show(ctx, id)
	if err != nil {
		return "", fmt.Errorf("%w: %s: %w", ErrResumeStateUnknown, id, err)
	}
	for _, issue := range issues {
		if issue.ID != id {
			continue
		}
		return ResolveBeadStatus(issue.Status, t.statuses)
	}
	return "", fmt.Errorf("%w: bd returned nothing for %s", ErrResumeStateUnknown, id)
}

// refuse logs the refusal and hands the error back for gitx to record on
// the entry. Nothing is published: the run announces what the resume
// applied, and a write that did not happen is not a transition.
func (t *ResumeTracker) refuse(id domain.BeadID, to domain.BeadState, err error) error {
	t.log.Warn("resume: refusing a bead-status write the D-07 table has no edge for",
		slog.String("bead", string(id)), slog.String("to", string(to)), slog.Any("err", err))
	return fmt.Errorf("resume: %s: %w", id, err)
}

// warn publishes an [events.Warning] against the bead and logs it.
func (d *Deliverer) warn(bead domain.BeadID, message string, err error) {
	w := events.Warning{Meta: d.meta(), Source: SourceDelivery, Message: message, Bead: bead}
	if err != nil {
		w.Err = err.Error()
	}
	d.host.Log().Warn(message, slog.String("source", SourceDelivery),
		slog.String("bead", string(bead)), slog.Any("err", err))
	d.host.Publish(w)
}

// meta stamps an event with the run and the run's clock.
func (d *Deliverer) meta() events.Meta { return d.host.Meta() }

// mergeBeads is what the safety-off delivery is allowed to do in bd: record
// sc_merge_sha (which must happen before the close, and inside the delivery,
// so a crash between the two is recoverable) and read the bead back for the
// already-landed check. The close is withheld and applied through the state
// machine instead, so it takes the D-07 edge and publishes its event like
// every other transition.
func (d *Deliverer) mergeBeads() gitx.BeadCloser {
	if d.beads == nil {
		return nil
	}
	return withheldClose{d.beads}
}

// withheldClose is a [gitx.BeadCloser] whose Close does nothing; see
// [Deliverer.mergeBeads].
type withheldClose struct{ gitx.BeadCloser }

// Close does nothing and reports success: the delivery's close is the state
// machine's (BeadEventDelivered).
func (withheldClose) Close(context.Context, domain.BeadID, string) (beads.Issue, error) {
	return beads.Issue{}, nil
}

// deliveryOneLine collapses s to a single line for a title.
func deliveryOneLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = strings.TrimSpace(s[:i]) + " …"
	}
	return s
}

// deliveryShortSHA abbreviates a commit for a message; it is the empty string for an
// empty sha.
func deliveryShortSHA(sha string) string {
	sha = strings.TrimSpace(sha)
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
