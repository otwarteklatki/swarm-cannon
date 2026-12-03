package orchestrator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/beads"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/events"
)

// The scheduler (P6-02) is the run's [Loop]: a tick loop that wakes on
// events and on an interval, asks a [WorkSource] what wants doing, and
// fills the free ammo slots in the D-05 priority order
//
//	arbitrations and escalations   (the product owner)
//	reviews owed on in_review beads (testers, one per lens)
//	implementation of ready beads   (engineers)
//	planning                        (the product owner)
//
// under the D-05 allocation, which splits ammo into role pools:
//
//	ammo | PO | engineers | testers | testers per bead
//	-----+----+-----------+---------+-----------------
//	   3 |  1 |         1 |       1 |                1
//	   4 |  1 |         1 |       2 |                2
//	  10 |  1 |         2 |       7 |                3
//	  12 |  1 |         2 |       9 |                3
//	  13 |  1 |         3 |       9 |                3
//
// (PO + engineers + testers always add up to exactly ammo, so honouring the
// per-role caps is what keeps live agents ≤ ammo; the total is checked as
// well, in priority order, in case a caller hands in an allocation whose
// parts do not add up.) The table is [config.Allocate]'s, mirrored here
// because the scheduler is what makes it true at runtime; the "testers per
// bead" column is [SlotCaps.TestersPerBead], the D-05 rule that a review
// gets one tester per lens, fewer when ammo cannot afford three, never
// zero.
//
// Slot accounting is exact: a slot is taken in [Scheduler.dispatch], which
// is the only place that starts an agent and only ever runs on the loop
// goroutine, and given back when the agent's goroutine returns — whether it
// finished, failed, was cancelled or panicked. So a crashing agent frees
// its slot, and the counts never drift.
//
// Everything the loop waits on goes through [beads.Clock], so a test with a
// fake clock is deterministic: nothing here reads the wall clock.
//
// P6-13 lives here too: a demand that hands a bead to an agent claims it
// through the beads client before the agent is fired — [beads.Client.ClaimFor]
// for a fresh claim, [beads.Client.Reclaim] for a bead coming back from
// review or a conflict round, and [beads.Client.Release] first when the bead
// is still assigned to a different agent (bd 1.2.2 refuses a claim
// otherwise). The lease is renewed every [beads.DefaultRenewInterval] while
// the agent runs.
//
// A demand is re-offered every tick until the work behind it is done, so
// nothing but the scheduler bounds how often a job that cannot succeed is
// tried: P6-31's consecutive-failure budget does that. Every firing of one
// bead's demand that fails without the run being stopped spends a unit of
// [SchedulerOptions.FailureLimit]; when it runs out the scheduler gives up
// on the demand for good — it publishes a [events.Warning] naming the last
// error and takes the bead's D-07 failed edge through
// [SchedulerOptions.Park] — instead of claiming and firing it again for
// ever. A firing cancelled by a stop does not count, and a firing that
// succeeds gives the budget back.
//
// The agent events are the scheduler's unless a [Firer] publishes its own,
// which is what [SchedulerOptions.SuppressAgentEvents] says. Suppression is
// a promise, not a guarantee: a firer that announced nothing — a planning
// firer of its own (P6-23), a firing that failed before the supervisor
// reached a cartridge (P6-31) — would leave the agent out of the run log,
// `sc status` and the TUI altogether, so the scheduler publishes the pair
// itself in that case. [Firing.Update] is the signal: a firer that
// publishes its own agent events records the agent through it at the same
// moment (the supervisor does both in one step).

// SourceScheduler is the [events.Warning] Source the scheduler
// stamps on anything it had to skip.
const SourceScheduler = "scheduler"

// DefaultDemandFailureLimit bounds how many firings of one demand may fail
// in a row before the scheduler gives up on it and parks its bead (P6-31).
// Three is the same shape as the supervisor's crash budget: enough for a
// transient bd or git hiccup, few enough that a job that cannot work costs
// three sessions and not a run's worth.
const DefaultDemandFailureLimit = 3

// DefaultTickInterval is how often the loop wakes up when nothing kicks it.
// The scheduler is event-driven — every finished agent kicks it — so the
// tick is only a backstop for work that appears in beads without an event.
const DefaultTickInterval = time.Second

// DefaultDrainGrace bounds how long [Scheduler.Run] waits for its agent
// goroutines after its context is cancelled. Subprocesses that outlive it
// are the supervisor's problem ([AgentStopper]).
const DefaultDrainGrace = DefaultStopGrace

// Scheduler errors, matched with errors.Is.
var (
	// ErrNoFirer means the scheduler was given work to do but no [Firer]
	// to do it with.
	ErrNoFirer = errors.New("orchestrator: scheduler has a work source but no firer")
	// ErrAgentPanic wraps a panic recovered from a [Firer]. One agent must
	// not take the run down with it.
	ErrAgentPanic = errors.New("orchestrator: agent panicked")
)

// DemandKind is a job the scheduler can fire an agent for. The kinds are
// declared in the D-05 priority order and [DemandKind.Priority] returns it.
type DemandKind string

// The demand kinds, highest priority first.
const (
	// DemandArbitrate is the product owner ruling on held feedback items or
	// deciding a bead that hit the round cap (D-08).
	DemandArbitrate DemandKind = "arbitrate"
	// DemandReview is a tester reviewing a bead through one lens.
	DemandReview DemandKind = "review"
	// DemandImplement is an engineer implementing a bead, answering a round
	// of feedback, or resolving a merge conflict.
	DemandImplement DemandKind = "implement"
	// DemandPlan is the product owner producing a plan: at the start of a
	// run and, in autopilot, whenever the ready queue empties (D-18).
	DemandPlan DemandKind = "plan"
	// DemandAudit is the UX steward walking the running product and
	// proposing beads. It is the lowest priority of all, runs one at a time
	// and spends a tester slot (the steward has no pool of its own, so the
	// D-05 allocation is what it was). It is background work: a plan is not
	// "being carried out" because an audit started, so an audit firing is
	// left out of the two things the planning loop reads to decide when to
	// plan again, [SchedulerStatus.Fired] and [SchedulerStatus.Quiet].
	DemandAudit DemandKind = "audit"
	// DemandVisual is the UX steward's visual review of a user-facing bead:
	// following the engineer's demo in the app served from the bead's
	// worktree. It is review work, ranked with [DemandReview], and it spends
	// a tester slot (the steward has no pool of its own), so the D-05
	// allocation and the review width are what they were. Unlike an audit it
	// is not background work: it is part of the round a plan set in motion.
	// It is the one kind not in the priority order of its own:
	// [DemandKind.Priority] gives it the priority of a review.
	DemandVisual DemandKind = "visual"
)

// demandKinds are the kinds in D-05 priority order, one per rank.
// [DemandVisual] is not one of them: it shares [DemandReview]'s rank (see
// [DemandKind.Priority]).
var demandKinds = []DemandKind{DemandArbitrate, DemandReview, DemandImplement, DemandPlan, DemandAudit}

// allDemandKinds is every kind in priority order, [DemandVisual] beside
// the review it ranks with.
var allDemandKinds = []DemandKind{DemandArbitrate, DemandReview, DemandVisual, DemandImplement, DemandPlan, DemandAudit}

// DemandKinds returns every kind in priority order, [DemandVisual] (which
// shares a review's priority) right after [DemandReview].
func DemandKinds() []DemandKind { return append([]DemandKind(nil), allDemandKinds...) }

// String returns the kind's name.
func (k DemandKind) String() string { return string(k) }

// Valid reports whether k is one of the declared kinds.
func (k DemandKind) Valid() bool {
	for _, c := range allDemandKinds {
		if c == k {
			return true
		}
	}
	return false
}

// Priority is the D-05 rank, 0 being the first to be given a slot.
// An unknown kind sorts last. A visual review is a review: it ranks with
// [DemandReview].
func (k DemandKind) Priority() int {
	if k == DemandVisual {
		k = DemandReview
	}
	for i, c := range demandKinds {
		if c == k {
			return i
		}
	}
	return len(allDemandKinds)
}

// Role is the role that serves this kind of demand.
func (k DemandKind) Role() domain.Role {
	switch k {
	case DemandArbitrate, DemandPlan:
		return domain.RolePO
	case DemandReview:
		return domain.RoleTester
	case DemandImplement:
		return domain.RoleEngineer
	case DemandAudit, DemandVisual:
		return domain.RoleSteward
	default:
		return ""
	}
}

// background reports whether a firing of this kind is outside the work a
// plan set in motion. Such a firing takes a slot like any other, but the
// planning loop must not read it as progress on its plan.
func (k DemandKind) background() bool { return k == DemandAudit }

// poolOf is the role whose D-05 pool an agent of role spends a slot of. The
// UX steward has none of its own: it spends a tester's, so the allocation
// and the ammo cap are what they were before the steward existed.
func poolOf(role domain.Role) domain.Role {
	if role == domain.RoleSteward {
		return domain.RoleTester
	}
	return role
}

// Task is the default [events.Task] for the kind, used when a [Demand]
// does not name a more specific one.
func (k DemandKind) Task() events.Task {
	switch k {
	case DemandArbitrate:
		return events.TaskArbitrate
	case DemandReview:
		return events.TaskReview
	case DemandImplement:
		return events.TaskImplement
	case DemandPlan:
		return events.TaskPlan
	case DemandAudit:
		return events.TaskAudit
	case DemandVisual:
		return events.TaskVisualReview
	default:
		return events.Task(k)
	}
}

// ClaimMode says what the scheduler must do in beads before an agent may
// touch the bead (P6-13, D-07).
type ClaimMode string

// The claim modes.
const (
	// ClaimNone takes no lease: testers and the product owner read a bead,
	// they do not own it.
	ClaimNone ClaimMode = ""
	// ClaimNew is the atomic `bd update --claim` for a bead in the ready
	// set: open, and not assigned to anybody else.
	ClaimNew ClaimMode = "claim"
	// ClaimRework is the plain update bd's atomic claim cannot do: a bead
	// in changes_requested (whose assignee is still the previous round's
	// engineer) or a delivery conflict round handed to an engineer.
	ClaimRework ClaimMode = "reclaim"
)

// Demand is one unit of work that wants an agent. A [WorkSource] returns
// the demands that are outstanding right now; the scheduler orders them,
// drops the ones already in flight, and fires as many as the ammo
// allocation allows. A demand is not a queue entry: it is re-offered on
// every tick until the work behind it is done, so a source stays
// stateless and the scheduler never holds stale work.
type Demand struct {
	// Kind is what wants doing; it decides the priority and the role.
	Kind DemandKind
	// Bead is the bead the work is about; empty for planning.
	Bead domain.BeadID
	// BeadTitle is that bead's title, for the events the scheduler
	// publishes; optional.
	BeadTitle string
	// Lens is the tester's perspective; set for DemandReview, and
	// domain.LensVisual for DemandVisual.
	Lens domain.Lens
	// Round is the review round the work belongs to (D-08). It is part of
	// the demand's identity, so a new round is new work.
	Round int
	// Slots is how many agent sessions this demand reserves. Zero means one.
	// A parallel planning round sets it to its internal producer count.
	Slots int
	// Task overrides the kind's default [events.Task] — an engineer
	// answering feedback (events.TaskAddressFeedback) or resolving a
	// conflict (events.TaskResolveConflict) is still a DemandImplement.
	Task events.Task
	// Claim says whether the bead must be claimed before firing, and how
	// (P6-13).
	Claim ClaimMode
	// From is the state the bead is in before the claim, when the source
	// knows it. The claim itself is a D-07 transition to in_progress that
	// bd performs atomically rather than through the state machine, so the
	// scheduler publishes it from here; leave it empty (or already
	// in_progress) and no BeadStateChanged is published for the claim.
	From domain.BeadState
	// HeldBy is the agent beads records as the bead's current holder, when
	// the source knows it. A different holder makes a ClaimNew a
	// hand-over: the bead is released first, because bd refuses to claim a
	// bead assigned to somebody else.
	HeldBy domain.AgentID
	// Agent overrides the minted agent id; leave empty for the default
	// naming ("eng-<bead>-r<round>", "tester-<lens>-<bead>-r<round>", …).
	Agent domain.AgentID
	// Order breaks ties within a kind, lower first; use it for bead age or
	// priority. Demands with equal Order fall back to a stable order:
	// conflict rounds before feedback rounds before fresh implementation,
	// then bead id, lens and round.
	Order int
	// Payload is whatever the source wants handed back to the [Firer] —
	// the round's feedback items, the plan request, the verdicts to
	// arbitrate. The scheduler never looks at it.
	Payload any
}

// Role is the role that serves the demand.
func (d Demand) Role() domain.Role { return d.Kind.Role() }

// slots is the capacity this demand reserves; invalid non-positive values
// retain the ordinary single-session behavior.
func (d Demand) slots() int { return max(d.Slots, 1) }

// FiringTask is the [events.Task] the agent is fired for.
func (d Demand) FiringTask() events.Task {
	if d.Task != "" {
		return d.Task
	}
	return d.Kind.Task()
}

// Key identifies the work, not the attempt: two demands with the same key
// are the same job, so the scheduler never has two agents on it at once.
//
// The task is deliberately not part of it. One lens can owe two firings in
// one round (D-08: judge the engineer's pushback, then re-review the fix)
// and a bead in a conflict round can be offered by two sources at once;
// keeping the key coarse is what stops either pair running as two agents on
// one bead. [jobKey] is the finer identity, used only for naming.
//
// A disputed item is part of it, though (P6-25): a round can hold two items
// at once and each is its own arbitration, decided by its own product
// owner, so two of them are two jobs rather than one job fired twice. The
// D-05 product-owner cap still bounds how many run together.
func (d Demand) Key() string {
	k := string(d.Kind) + "|" + string(d.Bead) + "|" + string(d.Lens) + "|" + strconv.Itoa(d.Round)
	if d.Kind == DemandPlan && d.Agent != "" {
		k += "|" + string(d.Agent)
	}
	if w, ok := d.Payload.(FeedbackWork); ok && w.Item != "" {
		k += "|" + w.Item
	}
	return k
}

// jobKey is the identity the scheduler counts attempts against: the
// demand's key plus the task it is fired for. The two firings one lens owes
// in a round that both judges a pushback and re-reviews a fix are different
// jobs, not a retry of one, so they must not share an attempt counter and
// be named "-a2" (P6-35). It is never used for the in-flight check, which
// stays [Demand.Key].
func jobKey(d Demand) string { return d.Key() + "|" + string(d.FiringTask()) }

// WorkSource reports everything that wants an agent right now. It is
// consulted once per tick on the loop goroutine, so it need not be safe for
// concurrent use, but it must not block for long: nothing else is scheduled
// while it thinks.
//
// The feedback engine (P6-04), the planning loop (P6-05) and the delivery
// handoff (P6-06) each contribute demands; a run composes them.
type WorkSource interface {
	// Demands returns the outstanding work in any order. An error is a
	// warning, not a run failure: the loop keeps its current agents and
	// tries again on the next tick.
	Demands(ctx context.Context) ([]Demand, error)
}

// WorkSourceFunc adapts a function to [WorkSource].
type WorkSourceFunc func(ctx context.Context) ([]Demand, error)

// Demands implements [WorkSource].
func (f WorkSourceFunc) Demands(ctx context.Context) ([]Demand, error) { return f(ctx) }

// WorkSources concatenates several sources into one, in the order given.
// An error from any of them is returned with whatever the others produced,
// so one broken source does not silence the rest.
func WorkSources(sources ...WorkSource) WorkSource {
	return WorkSourceFunc(func(ctx context.Context) ([]Demand, error) {
		var (
			all  []Demand
			errs []error
		)
		for _, s := range sources {
			if s == nil {
				continue
			}
			ds, err := s.Demands(ctx)
			all = append(all, ds...)
			if err != nil {
				errs = append(errs, err)
			}
		}
		return all, errors.Join(errs...)
	})
}

// BeadHolder is a work source that can hold a bead exclusively: while it
// does, no other source may be offered work on that bead.
type BeadHolder interface {
	// Holds reports whether the source holds the bead right now.
	Holds(bead domain.BeadID) bool
}

// ExceptHeld wraps src so that it offers no demand for a bead holder holds.
// The delivery handoff holds a bead for the whole of its conflict round
// (D-10): the worktree is mid-rebase and only the conflict engineer may
// touch it. Without this a resumed run fired the feedback loop's review of
// that bead as well, every tester failed for want of a diff, the review was
// parked and the bead failed under the engineer still resolving it. A nil
// holder or source returns src unchanged.
func ExceptHeld(holder BeadHolder, src WorkSource) WorkSource {
	if holder == nil || src == nil {
		return src
	}
	return WorkSourceFunc(func(ctx context.Context) ([]Demand, error) {
		ds, err := src.Demands(ctx)
		out := ds[:0:0]
		for _, d := range ds {
			if d.Bead != "" && holder.Holds(d.Bead) {
				continue
			}
			out = append(out, d)
		}
		return out, err
	})
}

// Firing is everything a [Firer] needs to run one agent.
type Firing struct {
	// Agent is the agent record the scheduler minted and registered. Its
	// State is running and its StartedAt is set.
	Agent domain.Agent
	// Demand is the work it was fired for, Payload included.
	Demand Demand
	// Run is the run, for publishing events and reading configuration.
	Run *Run
	// Update records a change to the agent record — most usefully the pid
	// once the subprocess exists — in state.json and in the scheduler's
	// own view. Never nil.
	Update func(domain.Agent)
}

// FireResult is what an agent produced. Everything in it is optional; the
// scheduler only puts it in the [events.AgentFinished] and
// [events.AgentFailed] it publishes.
type FireResult struct {
	// Produced is the structured message the agent returned.
	Produced domain.MessageType
	// ExitCode is the subprocess exit status.
	ExitCode int
	// Failure classifies a non-nil error; empty means [events.FailureCrash].
	Failure events.Failure
}

// Firer runs one agent to completion; a [Firing] is one firing of the
// cannon. The scheduler calls it on its own
// goroutine, one per agent, and frees the slot when it returns.
//
// The context is cancelled when the run stops, so Fire must return promptly
// on cancellation. Fire owns the subprocess: the agent supervisor (P6-07)
// implements it, applying the per-agent timeout, the crash retries and the
// rate-limit backoff, and it is the supervisor's [AgentStopper] that kills
// whatever is left at shutdown.
type Firer interface {
	// Fire runs the shot's agent and returns when it is done.
	Fire(ctx context.Context, f Firing) (FireResult, error)
}

// FirerFunc adapts a function to [Firer].
type FirerFunc func(ctx context.Context, f Firing) (FireResult, error)

// Fire implements [Firer].
func (fn FirerFunc) Fire(ctx context.Context, f Firing) (FireResult, error) { return fn(ctx, f) }

// ClaimStore is the slice of *beads.Client the scheduler needs to hand
// beads to agents (P3-05, P6-13). Every method matches the client's
// signature, so *beads.Client satisfies it; tests use a fake.
//
// It is deliberately separate from [StateStore]: the state machine (P6-03)
// moves beads between statuses, the scheduler decides who holds them.
type ClaimStore interface {
	// ClaimFor atomically assigns an open, unassigned bead and sets
	// in_progress.
	ClaimFor(ctx context.Context, id domain.BeadID, agent domain.AgentID) (beads.Issue, error)
	// Reclaim moves a bead that came back from review to in_progress for a
	// possibly different agent.
	Reclaim(ctx context.Context, id domain.BeadID, agent domain.AgentID) (beads.Issue, error)
	// Release returns a bead to the ready set and drops the lease.
	Release(ctx context.Context, id domain.BeadID) (beads.Issue, error)
	// Renew refreshes the lease of a bead the agent still holds.
	Renew(ctx context.Context, id domain.BeadID, agent domain.AgentID) (beads.Issue, error)
}

// *beads.Client is the production ClaimStore.
var _ ClaimStore = (*beads.Client)(nil)

// BeadParker is the slice of the [StateMachine] the scheduler needs to park
// a bead whose demand ran out of firings (P6-31): one D-07 transition,
// applied and persisted like every other. The scheduler asks for the
// narrowest interface rather than the machine itself so a test can watch
// exactly the one write it makes.
type BeadParker interface {
	// Apply takes the edge the request names, or refuses it.
	Apply(ctx context.Context, req StateRequest) (StateResult, error)
}

// *StateMachine is the production BeadParker.
var _ BeadParker = (*StateMachine)(nil)

// SlotCaps is the D-05 allocation as the scheduler enforces it: one pool
// per role plus the overall ammo cap and an independent planning pool.
type SlotCaps struct {
	// Ammo is the total number of agents that may be live at once.
	Ammo int
	// PO is how many arbitration or escalation product owners may run at once.
	PO int
	// Planning is how many read-only planning product owners may run at once.
	Planning int
	// Engineers is max_engineers_in_flight.
	Engineers int
	// Testers is every remaining slot.
	Testers int
}

// CapsFor turns an allocation into the caps the scheduler enforces. An
// allocation with no ammo (the zero value) falls back to the D-05 minimum,
// so a misconfigured scheduler still fires one agent of each role rather
// than nothing at all.
func CapsFor(a config.Allocation) SlotCaps {
	if a.Ammo < config.MinAmmo {
		a, _ = config.Allocate(config.MinAmmo)
	}
	return SlotCaps{Ammo: a.Ammo, PO: max(a.PO, 1), Planning: 1, Engineers: max(a.MaxEngineers, 1), Testers: max(a.MaxTesters, 1)}
}

// For returns the cap of one role's pool; an unknown role has none. The UX
// steward has no pool of its own and is given the testers': its firings are
// counted against that cap together with the testers' (see [poolOf]).
func (c SlotCaps) For(role domain.Role) int {
	switch poolOf(role) {
	case domain.RolePO:
		return c.PO
	case domain.RoleEngineer:
		return c.Engineers
	case domain.RoleTester:
		return c.Testers
	default:
		return 0
	}
}

// TestersPerBead is the D-05 review width: one tester per lens, fewer when
// ammo cannot afford three, never zero.
func (c SlotCaps) TestersPerBead() int {
	return max(1, min(len(domain.Lenses()), c.Testers))
}

// String renders the caps the way the CLI renders an allocation.
func (c SlotCaps) String() string {
	line := fmt.Sprintf("ammo %d → %d PO, up to %d engineers, up to %d testers, %d testers per bead",
		c.Ammo, c.PO, c.Engineers, c.Testers, c.TestersPerBead())
	if c.Planning > 1 {
		line += fmt.Sprintf(", up to %d planning POs", c.Planning)
	}
	return line
}

// SchedulerStatus is a snapshot of the ammo in use, for `sc status`, the
// TUI header and the stop conditions.
type SchedulerStatus struct {
	// Caps is the allocation being enforced.
	Caps SlotCaps
	// Live is how many ammo slots running demands occupy.
	Live int
	// ByRole counts the occupied slots of each role.
	ByRole map[domain.Role]int
	// Agents are the live agent records, in the order they were fired.
	Agents []domain.Agent
	// Ticks is how many times the loop has dispatched.
	Ticks uint64
	// Fired is how many agents the scheduler has started for the run's
	// planned work. A background firing (a UX audit) is not counted: the
	// planning loop reads this to tell whether its last plan is being
	// carried out.
	Fired uint64
	// Idle is true when nothing is running and the last dispatch found
	// nothing to fire: the state a stop condition looks for.
	Idle bool
	// Parked is how many demands the scheduler has given up on (P6-31):
	// their firings failed [SchedulerOptions.FailureLimit] times in a row,
	// so they are refused a slot however often they are re-offered.
	Parked int
	// Quiet is true when the last dispatch fired nothing but background
	// work (a UX audit), whether or not agents are still running: the ready queue is empty (or every slot it
	// wanted was taken). A work source that only wants to offer work when
	// there is nothing left to dispatch — the planning loop's autopilot
	// re-plan (P6-05) — looks at this rather than Idle, which also demands
	// that every agent has finished.
	Quiet bool
	// arbitration is the PO subset using the arbitration cap rather than the
	// planning cap; it is derived while the scheduler lock is held.
	arbitration int
}

// Free is how many slots of the role are still available.
func (s SchedulerStatus) Free(role domain.Role) int {
	used := 0
	for r, n := range s.ByRole {
		if poolOf(r) == poolOf(role) {
			used += n
		}
	}
	if role == domain.RolePO && s.Caps.Planning > 1 {
		used = s.arbitration
	}
	return max(0, min(s.Caps.For(role)-used, s.Caps.Ammo-s.Live))
}

// StopCondition decides when the run is over. The planning loop (P6-05)
// implements it: brief mode finishes when every bead has settled, autopilot
// only on a stop or when every cartridge is out of credits (D-18). With no
// stop condition the scheduler runs until its context is cancelled.
type StopCondition interface {
	// Done is consulted after every dispatch. It returns the outcome to
	// finish with and true to stop; an error ends the run as a failure.
	Done(ctx context.Context, r *Run, st SchedulerStatus) (Outcome, bool, error)
}

// StopConditionFunc adapts a function to [StopCondition].
type StopConditionFunc func(ctx context.Context, r *Run, st SchedulerStatus) (Outcome, bool, error)

// Done implements [StopCondition].
func (f StopConditionFunc) Done(ctx context.Context, r *Run, st SchedulerStatus) (Outcome, bool, error) {
	return f(ctx, r, st)
}

// SchedulerOptions configures a [Scheduler]. The zero value is a scheduler
// that fires nothing and never finishes, which is what a lifecycle test
// wants; everything else is opt-in.
type SchedulerOptions struct {
	// Allocation is the D-05 split to enforce. The zero value means "the
	// run's own", read from [Run.Allocation] when the loop starts.
	Allocation config.Allocation
	// Planning is the independent planning-PO cap. Zero or negative preserves
	// the single-planner behavior; values above ammo run in ammo-sized waves.
	Planning int
	// Work reports what wants doing. Nil means nothing ever does.
	Work WorkSource
	// Fire runs the agents. Required whenever Work is set.
	Fire Firer
	// Claims claims, reclaims, releases and renews beads (P6-13). Nil
	// skips the bd writes, which is what a test with no beads wants.
	Claims ClaimStore
	// Stop decides when the run finishes (P6-05). Nil means "never".
	Stop StopCondition
	// Clock is the time source; nil means [beads.SystemClock]. Tests pass a
	// fake one and nothing in the loop reads the wall clock.
	Clock beads.Clock
	// Tick is the backstop interval between dispatches; zero means
	// [DefaultTickInterval].
	Tick time.Duration
	// RenewInterval is how often a running agent's bead lease is renewed;
	// zero means [beads.DefaultRenewInterval]. Negative disables renewal.
	RenewInterval time.Duration
	// DrainGrace bounds the wait for agent goroutines after the context is
	// cancelled; zero means [DefaultDrainGrace].
	DrainGrace time.Duration
	// Wake is an extra kick channel: send (or close) to make the loop
	// dispatch at once. A bead watcher's changes go here.
	Wake <-chan struct{}
	// SuppressAgentEvents stops the scheduler publishing AgentSpawned,
	// AgentFinished and AgentFailed, for a [Firer] that publishes richer
	// ones itself (it knows the pid, the exit code and the retries).
	//
	// It only applies to a firing whose firer announced its agent through
	// [Firing.Update]: one that announced nothing published no agent events
	// either, so the scheduler publishes the pair rather than leaving the
	// firing invisible (P6-23, P6-31).
	SuppressAgentEvents bool
	// FailureLimit is how many firings of one demand that names a bead may
	// fail in a row before the scheduler gives up on it (P6-31). Zero means
	// [DefaultDemandFailureLimit]; negative disables the budget, which is
	// what a test that wants the old unbounded behaviour asks for. Planning
	// is not bounded here: it has no bead to park and [Planner] has a
	// give-up policy of its own (P6-19).
	FailureLimit int
	// Servers is `steward.max_servers`: how many demands that serve the
	// app ([DemandVisual] and [DemandAudit]) may run at once, so a firing
	// waiting for a served copy does not hold a tester slot while it waits. Zero or negative means no cap of the scheduler's own (the
	// app server still bounds the copies).
	Servers int
	// Park takes the bead of a demand that ran out of firings down the D-07
	// failed edge. Nil parks the demand anyway — it is never offered an
	// agent again — but leaves the bead where it is, with the warning as
	// the only record.
	Park BeadParker
}

// liveAgent is one reservation, which may occupy several slots.
type liveAgent struct {
	agent   domain.Agent
	demand  Demand
	seq     uint64
	attempt int
	cancel  context.CancelFunc
	// announced is set the first time the firer records the agent through
	// [Firing.Update], which is the moment a firer that publishes its own
	// agent events publishes the spawn. A firing that ends with it still
	// false told nobody about its agent, so the scheduler does.
	announced bool
}

// Scheduler is the run's [Loop]: it keeps the ammo full, in D-05 priority
// order, and hands every bead to its agent through the beads claim
// protocol. Obtain one with [NewScheduler]; all methods are safe for
// concurrent use.
type Scheduler struct {
	opts  SchedulerOptions
	clock beads.Clock
	tick  time.Duration
	renew time.Duration
	drain time.Duration
	limit int

	kickCh chan struct{}
	wg     sync.WaitGroup

	mu        sync.Mutex
	caps      SlotCaps
	live      map[domain.AgentID]*liveAgent
	usedSlots int
	byKey     map[string]domain.AgentID
	attempts  map[string]int
	failures  map[string]int
	parked    map[string]bool
	byRole    map[domain.Role]int
	ticks     uint64
	fired     uint64
	// background counts the firings among fired that are background work
	// (see [DemandKind.background]).
	background uint64
	idle       bool
}

// NewScheduler returns a scheduler configured by opts.
func NewScheduler(opts SchedulerOptions) *Scheduler {
	opts.Planning = max(opts.Planning, 1)
	s := &Scheduler{
		opts:     opts,
		clock:    opts.Clock,
		tick:     opts.Tick,
		renew:    opts.RenewInterval,
		drain:    opts.DrainGrace,
		limit:    opts.FailureLimit,
		kickCh:   make(chan struct{}, 1),
		caps:     CapsFor(opts.Allocation),
		live:     map[domain.AgentID]*liveAgent{},
		byKey:    map[string]domain.AgentID{},
		attempts: map[string]int{},
		failures: map[string]int{},
		parked:   map[string]bool{},
		byRole:   map[domain.Role]int{},
	}
	s.caps.Planning = opts.Planning
	if s.limit == 0 {
		s.limit = DefaultDemandFailureLimit
	}
	if s.limit < 0 {
		s.limit = 0 // the budget is off
	}
	if s.clock == nil {
		s.clock = beads.SystemClock()
	}
	if s.tick <= 0 {
		s.tick = DefaultTickInterval
	}
	if s.renew == 0 {
		s.renew = beads.DefaultRenewInterval
	}
	if s.drain <= 0 {
		s.drain = DefaultDrainGrace
	}
	return s
}

// Kick wakes the loop so it dispatches at once instead of waiting for the
// next tick. It never blocks: a kick that arrives while one is pending is
// dropped, because a dispatch that has not happened yet will see the same
// world.
func (s *Scheduler) Kick() {
	select {
	case s.kickCh <- struct{}{}:
	default:
	}
}

// Caps returns the allocation the scheduler enforces.
func (s *Scheduler) Caps() SlotCaps {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.caps
}

// Live is how many ammo slots running demands occupy right now.
func (s *Scheduler) Live() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usedSlots
}

// Status snapshots the ammo in use.
func (s *Scheduler) Status() SchedulerStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statusLocked()
}

func (s *Scheduler) statusLocked() SchedulerStatus {
	st := SchedulerStatus{
		Caps:        s.caps,
		Live:        s.usedSlots,
		ByRole:      make(map[domain.Role]int, len(s.byRole)),
		Ticks:       s.ticks,
		Fired:       s.fired - s.background,
		Parked:      len(s.parked),
		Idle:        s.idle && len(s.live) == 0,
		Quiet:       s.idle,
		arbitration: s.demandsOn(DemandArbitrate),
	}
	for role, n := range s.byRole {
		if n > 0 {
			st.ByRole[role] = n
		}
	}
	ordered := make([]*liveAgent, 0, len(s.live))
	for _, l := range s.live {
		ordered = append(ordered, l)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].seq < ordered[j].seq })
	for _, l := range ordered {
		// A reservation whose agent record does not exist yet (the claim is
		// still in flight) holds a slot but has nothing to show.
		if l.agent.ID == "" {
			continue
		}
		st.Agents = append(st.Agents, l.agent)
	}
	return st
}

// Run drives the run until its work is done or ctx is cancelled. It
// implements [Loop], so it is what [Options.Loop] is given.
//
// One dispatch happens immediately, then on every kick, on every agent that
// ends, and at least every tick. While the run is paused no agent is fired
// and the loop waits on [Run.AwaitResume]; the agents already running
// finish. When ctx is cancelled the agents' own contexts are cancelled too
// and Run waits up to the drain grace for their goroutines.
func (s *Scheduler) Run(ctx context.Context, r *Run) (Outcome, error) {
	if r == nil {
		return Outcome{}, errors.New("orchestrator: scheduler: nil run")
	}
	if s.opts.Work != nil && s.opts.Fire == nil {
		return Outcome{}, ErrNoFirer
	}
	if s.opts.Allocation.Ammo < config.MinAmmo {
		s.mu.Lock()
		s.caps = CapsFor(r.Allocation())
		s.caps.Planning = s.opts.Planning
		s.mu.Unlock()
	}
	r.Log().Info("scheduler started", slog.String("caps", s.Caps().String()))
	defer s.drainAgents(r)

	for {
		if err := ctx.Err(); err != nil {
			return Outcome{Reason: events.FinishStopped, Summary: "the scheduler was stopped"}, nil
		}
		if r.Paused() {
			if err := r.AwaitResume(ctx); err != nil {
				return Outcome{Reason: events.FinishStopped, Summary: "the scheduler was stopped"}, nil
			}
		}
		if !r.Paused() {
			s.dispatch(ctx, r)
		}
		if out, done, err := s.stopped(ctx, r); err != nil {
			return out, err
		} else if done {
			return out, nil
		}
		select {
		case <-ctx.Done():
		case <-s.kickCh:
		case <-s.wake():
		case <-s.clock.After(s.tick):
		}
	}
}

// wake returns the caller's extra kick channel, or nil (which blocks
// forever in a select) when there is none.
func (s *Scheduler) wake() <-chan struct{} { return s.opts.Wake }

// stopped consults the stop condition.
func (s *Scheduler) stopped(ctx context.Context, r *Run) (Outcome, bool, error) {
	if s.opts.Stop == nil {
		return Outcome{}, false, nil
	}
	out, done, err := s.opts.Stop.Done(ctx, r, s.Status())
	if err != nil {
		return out, false, err
	}
	return out, done, nil
}

// dispatch fills every free slot it can, in the D-05 priority order. It
// runs only on the loop goroutine, which is what makes the slot accounting
// exact: nothing else ever takes a slot.
func (s *Scheduler) dispatch(ctx context.Context, r *Run) {
	s.mu.Lock()
	s.ticks++
	s.mu.Unlock()

	if s.opts.Work == nil {
		s.setIdle(true)
		return
	}
	demands, err := s.opts.Work.Demands(ctx)
	if err != nil {
		r.Warn(SourceScheduler, "could not work out what to schedule", err)
	}
	sortDemands(demands)
	demands = dedupeDemands(demands)

	fired := 0
	for _, d := range demands {
		if ctx.Err() != nil {
			return
		}
		if !d.Kind.Valid() {
			r.Warn(SourceScheduler, fmt.Sprintf("ignored a demand of unknown kind %q", d.Kind), nil)
			continue
		}
		if !s.reserve(d) {
			continue
		}
		agentID := s.plannedAgentID(d)
		if err := s.claim(ctx, d, agentID); err != nil {
			s.unreserve(d)
			r.Warn(SourceScheduler, fmt.Sprintf("could not claim %s for %s", d.Bead, d.Kind), err)
			continue
		}
		s.announceClaim(r, d, agentID)
		s.start(ctx, r, d)
		if !d.Kind.background() {
			// An audit starting says nothing about the ready queue, which
			// is what "quiet" reports: the planning loop must see the same
			// thing with and without it.
			fired++
		}
	}
	s.setIdle(fired == 0)
}

// dedupeDemands drops every demand whose [Demand.Key] an earlier one in the
// same batch already carries, keeping the first — which, after
// [sortDemands], is the highest-priority offer of that job.
//
// One job is fired once per pass even if the source offers it twice, and a
// source that tracks what it has had fired offers a demand again until the
// firing it has not seen yet comes back (the feedback loop does exactly
// this, P6-25). The in-flight check in [Scheduler.reserve] is not enough on
// its own: a firing that finishes while the dispatch loop is still walking
// the same batch gives its slot and its byKey entry back, and the duplicate
// further down the batch would then reserve a second product owner for one
// disputed item — the D-05 single-PO slot and P6-25's "the same dispute
// offered twice is still fired once" both broken, rarely and only under
// load. Deduplicating the batch up front closes that window without any
// extra locking.
func dedupeDemands(ds []Demand) []Demand {
	if len(ds) < 2 {
		return ds
	}
	seen := make(map[string]bool, len(ds))
	dup := false
	for _, d := range ds {
		k := d.Key()
		if seen[k] {
			dup = true
			break
		}
		seen[k] = true
	}
	if !dup {
		return ds
	}
	// A source may hand out the same backing array on every tick, so the
	// copy is what keeps the batch from eating its own tail.
	out := make([]Demand, 0, len(ds))
	kept := make(map[string]bool, len(ds))
	for _, d := range ds {
		k := d.Key()
		if kept[k] {
			continue
		}
		kept[k] = true
		out = append(out, d)
	}
	return out
}

func (s *Scheduler) setIdle(v bool) {
	s.mu.Lock()
	s.idle = v
	s.mu.Unlock()
}

// sortDemands puts the demands in the order the slots are handed out:
// the D-05 kind priority first, then the source's own ordering, then
// unfinished work before fresh work, then a stable tie-break.
//
// It sorts in place and allocates nothing (P6-53): this is the hottest loop
// in the scheduler — every tick orders every outstanding demand before it
// hands out a single slot — so it uses the generic stable sort rather than
// [sort.SliceStable], whose reflect-based swapper allocates per call, and
// [lensRank] reads a table built once rather than calling domain.Lenses per
// comparison.
func sortDemands(ds []Demand) {
	slices.SortStableFunc(ds, compareDemands)
}

// compareDemands is [sortDemands]'s ordering, as a cmp function. Two
// demands whose first differing field ranks equal — two kinds of the same
// D-05 priority, two lenses of the same rank — compare equal, so the
// source's own order decides between them, exactly as the "less" form did.
func compareDemands(a, b Demand) int {
	if a.Kind != b.Kind {
		return cmp.Compare(a.Kind.Priority(), b.Kind.Priority())
	}
	if a.Order != b.Order {
		return cmp.Compare(a.Order, b.Order)
	}
	if ra, rb := taskRank(a.FiringTask()), taskRank(b.FiringTask()); ra != rb {
		return cmp.Compare(ra, rb)
	}
	if a.Bead != b.Bead {
		return cmp.Compare(a.Bead, b.Bead)
	}
	if a.Lens != b.Lens {
		return cmp.Compare(lensRank(a.Lens), lensRank(b.Lens))
	}
	return cmp.Compare(a.Round, b.Round)
}

// taskRank prefers finishing a bead over starting one: a conflict blocks a
// delivery, feedback blocks a review round, fresh implementation blocks
// nothing yet.
func taskRank(t events.Task) int {
	switch t {
	case events.TaskResolveConflict:
		return 0
	case events.TaskAddressFeedback:
		return 1
	case events.TaskImplement:
		return 3
	default:
		return 2
	}
}

// lensRanks is [domain.AllLenses] as a lookup table, built once: the tester
// lenses in their order, then the steward's visual lens. domain.AllLenses
// returns a fresh slice on every call, and lensRank is asked on every
// comparison between two review demands of one bead, so calling it there
// allocated once per comparison — 311 allocations to order 300 demands
// (P6-53).
var lensRanks = func() map[domain.Lens]int {
	all := domain.AllLenses()
	m := make(map[domain.Lens]int, len(all))
	for i, l := range all {
		m[l] = i
	}
	return m
}()

// lensRank orders lenses the way domain.AllLenses does; an unknown lens
// sorts after every known one.
func lensRank(l domain.Lens) int {
	if i, ok := lensRanks[l]; ok {
		return i
	}
	return len(lensRanks)
}

// reserve takes a slot for the demand if the allocation allows one and the
// work is not already in flight. It is the whole of the ammo accounting.
func (s *Scheduler) reserve(d Demand) bool {
	role, slots := d.Role(), d.slots()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, busy := s.byKey[d.Key()]; busy {
		return false
	}
	if s.parked[d.Key()] {
		// The scheduler gave up on this demand (P6-31). The source has no
		// way of knowing that, so it goes on offering it; refusing it here
		// silently is what ends the livelock.
		return false
	}
	if s.usedSlots+slots > s.caps.Ammo {
		return false
	}
	switch {
	case s.caps.Planning == 1 && s.poolUsed(role)+slots > s.caps.For(role):
		return false
	case d.Kind == DemandPlan && s.demandsOn(DemandPlan)+slots > s.caps.Planning:
		return false
	case d.Kind == DemandArbitrate && s.demandsOn(DemandArbitrate)+slots > s.caps.PO:
		return false
	case d.Kind != DemandPlan && d.Kind != DemandArbitrate && s.poolUsed(role)+slots > s.caps.For(role):
		return false
	}
	if d.Kind == DemandAudit && s.demandsOn(DemandAudit) > 0 {
		// One audit at a time, whatever key the source offers it under: it
		// serves the app, and two audits would be two copies of it.
		return false
	}
	if (d.Kind == DemandVisual || d.Kind == DemandAudit) && s.opts.Servers > 0 &&
		s.demandsOn(DemandVisual)+s.demandsOn(DemandAudit)+slots > s.opts.Servers {
		// steward.max_servers: every visual review serves its own copy of
		// the app and an audit one more, so neither takes a slot only to
		// wait for a copy.
		return false
	}
	if d.Kind == DemandReview && s.testersOn(d.Bead)+slots > s.caps.TestersPerBead() {
		return false
	}
	if role == domain.RoleEngineer && d.Bead != "" && s.engineerOn(d.Bead) {
		// A bead has one worktree, so it has one engineer at a time. Two
		// sources can each owe it one under different keys — a resumed
		// run found a delivery that stops on conflicts, so the deliverer
		// offers a conflict round while the feedback loop, seeing the bead
		// back in in_progress, offers an implement round — and both used
		// to fire into the same worktree. The later one waits its turn.
		return false
	}
	// A placeholder holds the slots until start() replaces it, so two
	// demands of one dispatch cannot both take the last capacity.
	s.byKey[d.Key()] = ""
	s.byRole[role] += slots
	s.usedSlots += slots
	s.live[s.pendingID(d)] = &liveAgent{demand: d}
	return true
}

// pendingID is the placeholder key a reservation holds in the live map
// until the real agent record exists.
func (s *Scheduler) pendingID(d Demand) domain.AgentID {
	return domain.AgentID("\x00pending|" + d.Key())
}

// unreserve gives a reservation back when the claim failed.
func (s *Scheduler) unreserve(d Demand) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byKey, d.Key())
	delete(s.live, s.pendingID(d))
	s.byRole[d.Role()] -= d.slots()
	s.usedSlots -= d.slots()
}

// poolUsed counts the occupied slots of the pool role spends from: its own,
// plus the UX steward's for the testers' pool. The caller holds the lock.
func (s *Scheduler) poolUsed(role domain.Role) int {
	n := 0
	for r, used := range s.byRole {
		if poolOf(r) == poolOf(role) {
			n += used
		}
	}
	return n
}

// demandsOn counts slots occupied by live or reserved demands of one kind;
// the caller holds the lock. Planning and arbitration have separate caps.
func (s *Scheduler) demandsOn(kind DemandKind) int {
	n := 0
	for _, l := range s.live {
		if l.demand.Kind == kind {
			n += l.demand.slots()
		}
	}
	return n
}

// testersOn counts the slots used by testers reviewing one bead; the caller
// holds the lock.
func (s *Scheduler) testersOn(bead domain.BeadID) int {
	n := 0
	for _, l := range s.live {
		if l.demand.Kind == DemandReview && l.demand.Bead == bead {
			n += l.demand.slots()
		}
	}
	return n
}

// engineerOn reports whether an engineer is live or reserved on the bead;
// the caller holds the lock.
func (s *Scheduler) engineerOn(bead domain.BeadID) bool {
	for _, l := range s.live {
		if l.demand.Role() == domain.RoleEngineer && l.demand.Bead == bead {
			return true
		}
	}
	return false
}

// plannedAgentID is the id the demand's agent will get, needed before the
// claim because the claim records the holder.
func (s *Scheduler) plannedAgentID(d Demand) domain.AgentID {
	if d.Agent != "" {
		return d.Agent
	}
	s.mu.Lock()
	attempt := s.attempts[jobKey(d)] + 1
	s.mu.Unlock()
	return s.mintAgentID(d, attempt)
}

// mintAgentID keeps the legacy names for a single planner. Parallel planning
// names include the round, while an explicit contributor id always wins.
func (s *Scheduler) mintAgentID(d Demand, attempt int) domain.AgentID {
	if d.Kind == DemandPlan && s.opts.Planning > 1 {
		id := "po-plan"
		if d.Round > 0 {
			id += "-r" + strconv.Itoa(d.Round)
		}
		return domain.AgentID(id + "-" + strconv.Itoa(attempt))
	}
	return mintAgentID(d, attempt)
}

// mintAgentID names an agent after its job: "eng-sc-68s-r2",
// "tester-qa-sc-68s-r2", "tester-qa-sc-68s-r2-pushback", "po-sc-68s-r3",
// "po-plan-1". A retry of the same job gets an "-a<attempt>" suffix so no
// two agents of a run share a name.
func mintAgentID(d Demand, attempt int) domain.AgentID {
	var id string
	switch d.Kind {
	case DemandPlan:
		id = "po-plan-" + strconv.Itoa(attempt)
		return domain.AgentID(id)
	case DemandArbitrate:
		id = "po-" + string(d.Bead)
	case DemandReview:
		id = "tester-" + string(d.Lens) + "-" + string(d.Bead)
	case DemandImplement:
		id = "eng-" + string(d.Bead)
	case DemandAudit:
		// S1: "steward-audit-<n>". The audit loop names its own, because
		// its numbering has to survive a resume; this is the fallback.
		return domain.AgentID("steward-audit-" + strconv.Itoa(attempt))
	case DemandVisual:
		// S1: "steward-visual-<bead-id>-r<round>", and its pushback
		// evaluation named the way a tester's is.
		id = "steward-visual-" + string(d.Bead)
	default:
		id = string(d.Kind) + "-" + string(d.Bead)
	}
	if d.Round > 0 {
		id += "-r" + strconv.Itoa(d.Round)
	}
	id += reviewTaskSuffix(d)
	if attempt > 1 {
		id += "-a" + strconv.Itoa(attempt)
	}
	return domain.AgentID(id)
}

// reviewTaskSuffix tells the two firings one lens can owe in a single round
// apart (P6-35). A round that both judges an engineer's pushback and
// re-reviews the fix fires the same lens twice at the same round number
// (D-08), and both are the tester's first go at their own job: naming the
// second one "-a2" would say it was a retry of the first. The re-review
// keeps the plain name and the pushback judgement is marked, so a reader of
// the event stream, the TUI or an agent log file can see which is which.
//
// Only reviews are marked: an engineer's tasks are already distinct agents
// by construction (a conflict round names its own agent, P6-06) and the
// product owner's arbitration ids carry the item they rule on.
//
// The UX steward's visual review is marked the same way: both its firings
// are fired for the one task it has (events.TaskVisualReview), so its
// pushback evaluation names itself through the demand's own task, which the
// feedback loop sets to events.TaskEvaluatePushback for exactly that firing.
func reviewTaskSuffix(d Demand) string {
	if d.Kind != DemandReview && d.Kind != DemandVisual {
		return ""
	}
	switch task := d.FiringTask(); task {
	case events.TaskReview, events.TaskVisualReview, "":
		return ""
	case events.TaskEvaluatePushback:
		return "-pushback"
	default:
		return "-" + strings.ReplaceAll(string(task), "_", "-")
	}
}

// claim gives the bead to the agent before it is fired (P6-13).
//
// Verified against bd 1.2.2 (Appendix A): `bd update --claim` succeeds only
// on an open, unassigned bead or on the same actor's in_progress bead, and
// a changes_requested bead keeps the previous round's engineer as its
// assignee. So a fresh claim uses ClaimFor, a bead coming back from review
// or a conflict round uses Reclaim, and a bead still assigned to somebody
// else is released first — which is the only way a second engineer ever
// gets it without ErrAlreadyClaimed.
func (s *Scheduler) claim(ctx context.Context, d Demand, agent domain.AgentID) error {
	if s.opts.Claims == nil || d.Bead == "" || d.Claim == ClaimNone {
		return nil
	}
	switch d.Claim {
	case ClaimRework:
		_, err := s.opts.Claims.Reclaim(ctx, d.Bead, agent)
		return err
	case ClaimNew:
		if d.HeldBy != "" && d.HeldBy != agent {
			if _, err := s.opts.Claims.Release(ctx, d.Bead); err != nil {
				return fmt.Errorf("release %s before handing it to %s: %w", d.Bead, agent, err)
			}
		}
		_, err := s.opts.Claims.ClaimFor(ctx, d.Bead, agent)
		if err != nil && errors.Is(err, beads.ErrAlreadyClaimed) && d.HeldBy == "" {
			// The bead carries an assignee the source did not know about;
			// hand it over the same way and try once more.
			if _, rerr := s.opts.Claims.Release(ctx, d.Bead); rerr != nil {
				return fmt.Errorf("release %s after a lost claim: %w", d.Bead, errors.Join(err, rerr))
			}
			_, err = s.opts.Claims.ClaimFor(ctx, d.Bead, agent)
		}
		return err
	default:
		return fmt.Errorf("orchestrator: scheduler: unknown claim mode %q", d.Claim)
	}
}

// announceClaim publishes the D-07 transition the claim just performed.
//
// bd's atomic claim sets in_progress itself, so the write does not go
// through the state machine (P6-03) and nothing else would publish it: the
// run log, `sc status` and the TUI graph would show a bead jumping from
// open straight to in_review. The demand has to say where the bead was
// ([Demand.From]); a bead already in_progress — the conflict round of a
// bead the deliverer already moved (D-10) — announces nothing, because it
// did not move.
func (s *Scheduler) announceClaim(r *Run, d Demand, agent domain.AgentID) {
	if d.Bead == "" || d.Claim == ClaimNone || d.From == "" ||
		d.From == domain.BeadStateInProgress || !d.From.Workflow() {
		return
	}
	r.Publish(events.BeadStateChanged{
		Meta:   r.Meta(),
		Bead:   d.Bead,
		From:   d.From,
		To:     domain.BeadStateInProgress,
		Round:  d.Round,
		Reason: "claimed by " + string(agent),
	})
}

// start turns a reservation into a running agent.
func (s *Scheduler) start(ctx context.Context, r *Run, d Demand) {
	actx, cancel := context.WithCancel(ctx)
	now := s.clock.Now()

	s.mu.Lock()
	s.attempts[jobKey(d)]++
	attempt := s.attempts[jobKey(d)]
	s.fired++
	if d.Kind.background() {
		s.background++
	}
	seq := s.fired
	id := d.Agent
	if id == "" {
		id = s.mintAgentID(d, attempt)
	}
	agent := domain.Agent{
		ID:        id,
		Role:      d.Role(),
		Lens:      d.Lens,
		Cartridge: r.RunConfig().CartridgeName,
		Model:     r.RunConfig().Cartridge.Model,
		Bead:      d.Bead,
		State:     domain.AgentStateRunning,
		StartedAt: now,
	}
	l := &liveAgent{agent: agent, demand: d, seq: seq, attempt: attempt, cancel: cancel}
	delete(s.live, s.pendingID(d))
	s.live[id] = l
	s.byKey[d.Key()] = id
	s.mu.Unlock()

	if err := r.AgentStarted(agent); err != nil {
		r.Warn(SourceScheduler, "could not record agent "+string(id), err)
	}
	if !s.opts.SuppressAgentEvents {
		r.Publish(events.AgentSpawned{
			Meta:      r.Meta(),
			Agent:     agent,
			Task:      d.FiringTask(),
			BeadTitle: d.BeadTitle,
			Round:     d.Round,
			Attempt:   attempt,
		})
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		s.fire(actx, r, l, now)
	}()
}

// fire runs one agent and gives its slot back, whatever happens to it.
func (s *Scheduler) fire(ctx context.Context, r *Run, l *liveAgent, startedAt time.Time) {
	defer func() {
		s.finished(l)
		s.Kick()
	}()

	s.mu.Lock()
	spawned := l.agent
	s.mu.Unlock()

	if s.opts.Claims != nil && l.demand.Claim != ClaimNone && l.demand.Bead != "" && s.renew > 0 {
		stop := make(chan struct{})
		defer close(stop)
		go s.renewLease(ctx, r, l.demand.Bead, spawned.ID, stop)
	}

	res, err := s.call(ctx, Firing{
		Agent:  spawned,
		Demand: l.demand,
		Run:    r,
		Update: func(a domain.Agent) { s.update(l, r, a) },
	})
	dur := s.clock.Now().Sub(startedAt)

	s.mu.Lock()
	agent := l.agent
	announced := l.announced
	s.mu.Unlock()

	if stopErr := r.AgentStopped(agent.ID); stopErr != nil {
		r.Warn(SourceScheduler, "could not clear agent "+string(agent.ID), stopErr)
	}

	killed := err != nil && ctx.Err() != nil && errors.Is(err, context.Canceled)
	switch {
	case err == nil:
		s.clearFailures(l.demand)
	case ctx.Err() == nil && !rateLimited(res, err):
		// A firing that failed on its own spends the demand's budget. One
		// that ended because the run is stopping says nothing about
		// whether the work can ever succeed, whichever error it reports,
		// so it spends nothing (P6-31), and neither does a rate limit,
		// which only pauses (D-18): with every account of a quota router
		// empty for hours, every bead in flight would otherwise be parked
		// as failed.
		s.spendBudget(ctx, r, l, agent.ID, err)
	}

	if s.opts.SuppressAgentEvents {
		if announced {
			// The firer published its own, richer pair.
			return
		}
		// Nobody announced this agent, so nobody published it either: the
		// scheduler minted it, recorded it in state.json and is about to
		// report how it ended, so it publishes the spawn too and the pair
		// stays balanced (P6-23, P6-31).
		r.Publish(events.AgentSpawned{
			Meta:      r.Meta(),
			Agent:     agent,
			Task:      l.demand.FiringTask(),
			BeadTitle: l.demand.BeadTitle,
			Round:     l.demand.Round,
			Attempt:   l.attempt,
		})
	}
	if err != nil {
		failure := res.Failure
		if failure == "" {
			failure = events.FailureCrash
			if s.opts.SuppressAgentEvents && !announced {
				// The firing never reached a cartridge — it failed before
				// the firer had an agent to announce — so nothing crashed
				// but the run's own machinery (P6-31).
				failure = events.FailureInternal
			}
		}
		if killed {
			failure = events.FailureKilled
		}
		r.Publish(events.AgentFailed{
			Meta:     r.Meta(),
			Agent:    agent.ID,
			Role:     agent.Role,
			Bead:     agent.Bead,
			Failure:  failure,
			Err:      err.Error(),
			Duration: dur,
			ExitCode: res.ExitCode,
			Attempt:  l.attempt,
		})
		return
	}
	r.Publish(events.AgentFinished{
		Meta:     r.Meta(),
		Agent:    agent.ID,
		Role:     agent.Role,
		Bead:     agent.Bead,
		Duration: dur,
		ExitCode: res.ExitCode,
		Produced: res.Produced,
	})
}

// call invokes the firer, turning a panic into an error so one bad agent
// cannot take the run down.
func (s *Scheduler) call(ctx context.Context, f Firing) (res FireResult, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("%w: %v", ErrAgentPanic, p)
			res.Failure = events.FailureCrash
		}
	}()
	if s.opts.Fire == nil {
		return FireResult{}, ErrNoFirer
	}
	return s.opts.Fire.Fire(ctx, f)
}

// update records a change to a live agent (its pid, most usefully). It is
// also how the scheduler learns that the firer has announced the agent: a
// firer that publishes its own events.AgentSpawned records the agent
// through this hook in the same step, so a firing that never calls it never
// published anything either (P6-23, P6-31).
func (s *Scheduler) update(l *liveAgent, r *Run, a domain.Agent) {
	s.mu.Lock()
	a.ID = l.agent.ID
	l.agent = a
	l.announced = true
	s.mu.Unlock()
	if err := r.AgentUpdated(a); err != nil {
		r.Warn(SourceScheduler, "could not record agent "+string(a.ID), err)
	}
}

// finished frees the agent's slots.
func (s *Scheduler) finished(l *liveAgent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.live[l.agent.ID]; !ok {
		return
	}
	delete(s.live, l.agent.ID)
	if s.byKey[l.demand.Key()] == l.agent.ID {
		delete(s.byKey, l.demand.Key())
	}
	if n := s.byRole[l.demand.Role()]; n > 0 {
		s.byRole[l.demand.Role()] = n - l.demand.slots()
	}
	s.usedSlots -= l.demand.slots()
}

// clearFailures forgets a demand's failures once one of its firings has
// worked: the budget bounds failures in a row, not failures in a run.
func (s *Scheduler) clearFailures(d Demand) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.failures, d.Key())
}

// rateLimited reports whether a firing failed only because its cartridge
// is rate limited.
func rateLimited(res FireResult, err error) bool {
	return res.Failure == events.FailureRateLimited || agents.FailureOf(err) == events.FailureRateLimited ||
		cartridge.KindOf(err) == cartridge.KindRateLimited
}

// spendBudget charges one failed firing to its demand and parks the demand
// when the budget is gone (P6-31).
//
// Every failure counts, [ErrPostSession] included: that one says the agent
// answered and the run could not record the result, which firing the same
// demand again would only repeat — the supervisor refuses to re-run the
// session, so the demand comes back to the scheduler and is claimed and
// fired from scratch instead. It is the clearest case of a demand that must
// not be tried for ever, so the warning names the bookkeeping rather than
// the cartridge.
//
// A demand with no bead is left alone: planning is the only one, it has
// nothing to park, and P6-19's own give-up policy already bounds a product
// owner that cannot produce a plan (a shorter budget here would silently
// override the planner's).
func (s *Scheduler) spendBudget(ctx context.Context, r *Run, l *liveAgent, agent domain.AgentID, err error) {
	if s.limit <= 0 || l.demand.Bead == "" {
		return
	}
	key := l.demand.Key()
	s.mu.Lock()
	s.failures[key]++
	n := s.failures[key]
	spent := n >= s.limit && !s.parked[key]
	if spent {
		s.parked[key] = true
		delete(s.failures, key)
	}
	s.mu.Unlock()
	if !spent {
		return
	}
	s.park(ctx, r, l.demand, agent, n, err)
}

// park gives up on a demand: it says so, and takes its bead down the D-07
// failed edge so the run can settle instead of offering work nothing will
// ever pick up. The bead keeps whatever the last agent left behind — this
// is an abandonment, not a rollback — and a person reads the warning to
// find out why. It is only ever reached for a demand that names a bead.
func (s *Scheduler) park(ctx context.Context, r *Run, d Demand, agent domain.AgentID, n int, err error) {
	msg := fmt.Sprintf("gave up on the %s of %s after %d firings failed in a row; it will not be offered an agent again",
		d.Kind, d.Bead, n)
	if errors.Is(err, ErrPostSession) {
		msg += " (the last agent answered: it was the run's own bookkeeping afterwards that failed, not the cartridge)"
	}
	s.warnAbout(r, d, agent, msg, err)

	if s.opts.Park == nil {
		return
	}
	if ctx.Err() != nil {
		// The run is stopping; the shutdown release owns the bead now.
		return
	}
	from := parkFrom(d)
	if from == "" {
		s.warnAbout(r, d, agent, fmt.Sprintf(
			"could not park %s: nothing told the scheduler what state it is in", d.Bead), nil)
		return
	}
	if _, aerr := s.opts.Park.Apply(ctx, StateRequest{
		Bead:   d.Bead,
		From:   from,
		Event:  BeadEventFailed,
		Reason: fmt.Sprintf("%d firings of the %s failed in a row", n, d.Kind),
		Round:  d.Round,
	}); aerr != nil {
		s.warnAbout(r, d, agent, "could not park "+string(d.Bead)+" as failed", aerr)
	}
}

// parkFrom is the state the bead of a parked demand is in. A demand that
// claims its bead moved it to in_progress before the firing (P6-13);
// anything else is where the work source last saw it. An unknown state is
// not guessed: the D-07 table is given a real one or nothing happens.
func parkFrom(d Demand) domain.BeadState {
	if d.Claim != ClaimNone {
		return domain.BeadStateInProgress
	}
	if d.From.Workflow() {
		return d.From
	}
	return ""
}

// warnAbout publishes a Warning that names the bead and the agent it is
// about, which [Run.Warn] does not, and logs it the same way.
func (s *Scheduler) warnAbout(r *Run, d Demand, agent domain.AgentID, msg string, err error) {
	w := events.Warning{
		Meta:    r.Meta(),
		Source:  SourceScheduler,
		Message: msg,
		Bead:    d.Bead,
		Agent:   agent,
	}
	if err != nil {
		w.Err = err.Error()
	}
	r.Log().Warn(msg, slog.String("source", SourceScheduler),
		slog.String("bead", string(d.Bead)), slog.String("agent", string(agent)), slog.Any("err", err))
	r.Publish(w)
}

// renewLease keeps the agent's claim alive while it works (P6-13). A lease
// that is gone is a warning, not a kill: the bead has moved on, and what to
// do about that is the supervisor's and the feedback engine's business.
func (s *Scheduler) renewLease(ctx context.Context, r *Run, bead domain.BeadID, agent domain.AgentID, stop <-chan struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-s.clock.After(s.renew):
		}
		if _, err := s.opts.Claims.Renew(ctx, bead, agent); err != nil {
			if ctx.Err() != nil {
				return
			}
			r.Warn(SourceScheduler, fmt.Sprintf("stopped renewing the lease %s holds on %s", agent, bead), err)
			return
		}
	}
}

// drainAgents cancels every live agent and waits for its goroutine, so the
// run's shutdown does not race the scheduler's own bookkeeping. Agents that
// outstay the drain grace are left to the supervisor's [AgentStopper].
func (s *Scheduler) drainAgents(r *Run) {
	s.mu.Lock()
	for _, l := range s.live {
		if l.cancel != nil {
			l.cancel()
		}
	}
	remaining := len(s.live)
	s.mu.Unlock()
	if remaining == 0 {
		return
	}
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-s.clock.After(s.drain):
		s.mu.Lock()
		remaining = len(s.live)
		s.mu.Unlock()
		r.Warn(SourceScheduler,
			fmt.Sprintf("%d agents were still running after %s; leaving them to the supervisor", remaining, s.drain), nil)
	}
}
