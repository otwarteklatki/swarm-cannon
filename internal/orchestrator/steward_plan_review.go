package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/agents/prompt"
	"github.com/otwarteklatki/swarm-cannon/internal/beads"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/events"
)

// This file is the UX steward's review of a product-owner plan as the run
// carries it out. A plan that passed validation is shown to the steward
// before any bead is created; the steward approves it (with notes that are
// appended to the beads they name) or sends beads back. The product owner
// then revises the plan, within the same planning round, at most
// `steward.max_plan_revisions` times; after that the veto falls, and the
// beads named in revise items, with every bead that depends on one, are
// dropped. A review that cannot be made fails closed: the plan is not
// applied.
//
// The review is fired by the planner, inside the planning firing, so the
// planning slot the scheduler reserved for the product owner is held for the
// whole round and no new demand kind is needed. It goes through the
// supervisor like every other firing (SupervisorUXPlanReviewRunner): the
// rate-limit waits, the crash retries, the prompt and the transcript come
// with it. It never uses the reconciliation judge's own path.
//
// It applies in autopilot only, with the steward enabled and
// `steward.plan_review` on. Beads an audit files never pass through the
// planner, so they are never reviewed.

// ErrUXPlanReviewFailed wraps every planning round whose plan the UX steward
// could not review. The plan is not applied (S4); the planner counts the
// round as a failed plan.
var ErrUXPlanReviewFailed = errors.New("the UX steward could not review the plan, so it was not applied")

// UXPlanReviewRunner fires the UX steward to review one plan. It is the seam
// between the planner and the agent supervisor:
// [SupervisorUXPlanReviewRunner] is the production one; a test substitutes
// a function. The review it returns has passed [agents.UXPlanReviewCheck].
type UXPlanReviewRunner interface {
	// ReviewPlan runs the firing's agent with req and decodes its review.
	ReviewPlan(ctx context.Context, f Firing, req agents.UXPlanReviewRequest) (domain.UXPlanReview, agents.Transcript, error)
}

// UXPlanReviewRunnerFunc adapts a function to [UXPlanReviewRunner].
type UXPlanReviewRunnerFunc func(ctx context.Context, f Firing, req agents.UXPlanReviewRequest) (domain.UXPlanReview, agents.Transcript, error)

// ReviewPlan implements [UXPlanReviewRunner].
func (fn UXPlanReviewRunnerFunc) ReviewPlan(ctx context.Context, f Firing, req agents.UXPlanReviewRequest) (domain.UXPlanReview, agents.Transcript, error) {
	return fn(ctx, f, req)
}

// SupervisorUXPlanReviewRunner fires the steward's plan review through the
// agent supervisor, so it gets the crash retries, the rate-limit back-off,
// the credits handling, the cartridge selection of the steward's role and
// the filed prompt every firing gets. The firing has no worktree: like the
// planning product owner it reads the repository itself, read_only, with
// the read-only bd shim from its request. The supervisor records the agent
// itself, so it shows in `sc status` and on the Agents tab.
//
// usage, when set, hears what every session spent, the failed ones too.
func SupervisorUXPlanReviewRunner(s *Supervisor, usage func(cartridge.Usage)) UXPlanReviewRunner {
	spent := func(tr agents.Transcript) {
		if usage != nil && UsageReported(tr.Usage) {
			usage(tr.Usage)
		}
	}
	return UXPlanReviewRunnerFunc(func(ctx context.Context, f Firing, req agents.UXPlanReviewRequest) (domain.UXPlanReview, agents.Transcript, error) {
		if s == nil {
			return domain.UXPlanReview{}, agents.Transcript{}, ErrNoPlanRunner
		}
		review, tr, err := FireAgent[domain.UXPlanReview](ctx, s, AgentFiring{
			Agent:   f.Agent,
			Task:    events.TaskUXPlanReview,
			Update:  f.Update,
			NoLease: true,
			Spent:   spent,
			Build: func(_ context.Context, fc FiringContext) (agents.AgentRun, error) {
				return UXPlanReviewAgentRun(fc, f.Run, req)
			},
		})
		if err == nil {
			spent(tr)
		}
		return review, tr, err
	})
}

// UXPlanReviewAgentRun assembles the agent run of one review attempt: the
// review prompt, the read_only tool policy, and the `ux_plan_review`
// contract with [agents.UXPlanReviewCheck], so a reply whose outcome does not
// match its items, or that names a bead the plan does not have, is retried
// inside the firing with the reasons.
func UXPlanReviewAgentRun(fc FiringContext, r *Run, req agents.UXPlanReviewRequest) (agents.AgentRun, error) {
	req.AgentID = fc.Agent.ID
	if req.Timeout <= 0 {
		req.Timeout = fc.Timeout
	}
	req.Env = mergeEnv(req.Env, fc.Env)
	spec, _, err := agents.UXPlanReviewRunSpec(req)
	if err != nil && !errors.Is(err, agents.ErrPromptOverBudget) {
		return agents.AgentRun{}, err
	}
	runDir := ""
	if r != nil {
		if err != nil {
			r.Warn(SourceSteward, "the UX plan review prompt is over its token budget; firing it anyway", err)
		}
		runDir = r.Dir()
	}
	// The steward reads the repository; it has no worktree of its own.
	spec.Workdir = req.Workdir
	return agents.AgentRun{
		Cartridge: fc.Cartridge,
		Spec:      spec,
		Message:   domain.MessageUXPlanReview,
		Check:     agents.UXPlanReviewCheck(req),
		Agent:     fc.Agent,
		Task:      events.TaskUXPlanReview,
		Run:       fc.Run,
		RunDir:    runDir,
	}, nil
}

// UXPlanReviewStatus counts the steward's plan reviews in this run.
type UXPlanReviewStatus struct {
	// Reviews is how many reviews were made, Revisions how many times a
	// review sent a plan back to the product owner, and Vetoed how many
	// beads the veto dropped.
	Reviews   int
	Revisions int
	Vetoed    int
}

// UXPlanReviews reports the steward's plan reviews; ok is false when this
// run's plans are not reviewed.
func (p *Planner) UXPlanReviews() (UXPlanReviewStatus, bool) {
	if !p.uxReviewOn() {
		return UXPlanReviewStatus{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ux, true
}

// uxReviewOn reports whether the plans of this run are reviewed: a runner
// is wired, the run is autopilot, and the steward is enabled with
// `steward.plan_review` on. In brief mode, or with the steward off, the
// planner and the product owner's prompt are exactly what they were.
func (p *Planner) uxReviewOn() bool {
	if p.opts.UXReview == nil || p.cfg.Run.Mode != domain.RunModeAutopilot || p.cfg.Effective == nil {
		return false
	}
	st := p.cfg.Effective.Steward
	return st.Enabled && st.PlanReview
}

// uxMaxRevisions is `steward.max_plan_revisions`.
func (p *Planner) uxMaxRevisions() int {
	return max(p.cfg.Effective.Steward.MaxPlanRevisions, 0)
}

// planRoundOf is the number of a planning firing named "po-plan-<n>", or
// fallback.
func planRoundOf(id domain.AgentID, fallback int) int {
	if n, err := strconv.Atoi(strings.TrimPrefix(string(id), "po-plan-")); err == nil && n > 0 &&
		strings.HasPrefix(string(id), "po-plan-") {
		return n
	}
	return fallback
}

// uxAgentID names the steward's review of round's plan after its revisions
// (S1: steward-plan-<round>; a review after the nth revision adds -r<n>),
// and uxRevisionID the product owner's nth revision of it.
func uxAgentID(round, revision int) domain.AgentID {
	id := "steward-plan-" + strconv.Itoa(round)
	if revision > 0 {
		id += "-r" + strconv.Itoa(revision)
	}
	return domain.AgentID(id)
}

func uxRevisionID(round, revision int) domain.AgentID {
	return domain.AgentID("po-plan-" + strconv.Itoa(round) + "-r" + strconv.Itoa(revision))
}

// uxReviewed is one review made in a round.
type uxReviewed struct {
	agent    domain.AgentID
	revision int
	review   domain.UXPlanReview
}

// uxReviewResult is how a round's review ended: the plan to apply, with the
// notes appended and the vetoed beads gone; every review made; and the
// beads the veto dropped.
type uxReviewResult struct {
	plan    domain.Plan
	reviews []uxReviewed
	dropped []domain.PlanBead
}

// uxReview reviews plan, sends it back through revise while the steward
// asks for revisions and some are left, and lets the veto fall after the
// last. base is the product owner's request, for the repository it read,
// the directory it ran in and its read-only bd shim. raw is the plan as the
// product owner wrote it, which a revision is shown; plan is what would be
// created from it, already validated. revise fires the product owner to
// revise and returns the same pair for its new plan.
//
// Any review that fails — the session, every attempt's reply, or the
// request itself — fails the whole round with [ErrUXPlanReviewFailed]: the
// plan is not applied.
func (p *Planner) uxReview(ctx context.Context, f Firing, round int, base agents.PlanRequest,
	raw, plan domain.Plan, revise func(ctx context.Context, rev agents.PlanRevision) (raw, plan domain.Plan, err error),
) (uxReviewResult, error) {
	maxRev := p.uxMaxRevisions()
	var out uxReviewResult
	for revision := 0; ; revision++ {
		left := maxRev - revision
		agent := uxAgentID(round, revision)
		review, err := p.uxReviewOnce(ctx, f, agent, round, revision, left, base, plan)
		if err != nil {
			return out, fmt.Errorf("%w: %s: %w", ErrUXPlanReviewFailed, agent, err)
		}
		out.reviews = append(out.reviews, uxReviewed{agent: agent, revision: revision, review: review})
		notes, reviseItems := review.Count()
		ev := events.UXPlanReviewed{
			Round: round, Revision: revision, Agent: agent, Outcome: review.Outcome,
			Notes: notes, ReviseItems: reviseItems,
		}
		switch {
		case review.Outcome == domain.UXPlanApprove:
			out.plan = agents.WithUXPlanNotes(plan, review)
			p.uxCount(1, 0, 0)
			p.publishUXReview(ev)
			p.logger().Info("the UX steward approved the plan", slog.String("agent", agent.String()),
				slog.Int("notes", notes))
			return out, nil
		case left <= 0:
			kept, dropped := agents.VetoUXPlan(plan, review)
			out.plan, out.dropped = agents.WithUXPlanNotes(kept, review), dropped
			ev.Dropped = len(dropped)
			p.uxCount(1, 0, len(dropped))
			p.publishUXReview(ev)
			p.warn(uxVetoMessage(round, revision, review, dropped), nil)
			return out, nil
		}
		p.uxCount(1, 1, 0)
		p.publishUXReview(ev)
		p.logger().Info("the UX steward sent the plan back to the product owner",
			slog.String("agent", agent.String()), slog.Int("revise_items", reviseItems))
		nextRaw, next, err := revise(ctx, agents.PlanRevision{
			Number: revision + 1, Plan: raw, Objections: review.ReviseItems(), Last: left <= 1,
		})
		if err != nil {
			return out, err
		}
		if len(next.Beads) == 0 {
			// The revision proposes nothing new: an empty plan, which needs
			// no review.
			out.plan = next
			return out, nil
		}
		raw, plan = nextRaw, next
	}
}

// uxReviewOnce fires one review.
func (p *Planner) uxReviewOnce(ctx context.Context, f Firing, agent domain.AgentID, round, revision, left int,
	base agents.PlanRequest, plan domain.Plan,
) (domain.UXPlanReview, error) {
	req, err := p.uxReviewRequest(agent, round, revision, left, base, plan)
	if err != nil {
		return domain.UXPlanReview{}, err
	}
	firing := Firing{
		Agent:  domain.Agent{ID: agent, Role: domain.RoleSteward},
		Demand: f.Demand,
		Run:    f.Run,
	}
	review, _, err := p.opts.UXReview.ReviewPlan(ctx, firing, req)
	if err != nil {
		return domain.UXPlanReview{}, err
	}
	// sc checks every reply before acting on it, whatever runner made it.
	if err := agents.ValidateUXPlanReview(plan, review); err != nil {
		return domain.UXPlanReview{}, err
	}
	// A credential the steward read in the repository and repeated is
	// masked before its words reach a bead or the epic.
	if masked, ok := p.opts.Filter.Message(review).(domain.UXPlanReview); ok {
		review = masked
	}
	return review, nil
}

// uxReviewRequest assembles what the steward is given for one review: the
// candidate beads, the placement rules and the repository's principles read
// now, the last accepted audit's screens, and the repository the product
// owner read.
func (p *Planner) uxReviewRequest(agent domain.AgentID, round, revision, left int, base agents.PlanRequest,
	plan domain.Plan,
) (agents.UXPlanReviewRequest, error) {
	eff := p.cfg.Effective
	principles, err := prompt.LoadDocs(eff.Steward.Principles)
	if err != nil {
		return agents.UXPlanReviewRequest{}, fmt.Errorf("steward.principles: %w", err)
	}
	req := agents.UXPlanReviewRequest{
		Run: p.cfg.Run.ID, AgentID: agent, Round: round, Revision: revision, RevisionsLeft: max(left, 0),
		Plan: plan, Repo: base.Repo, Workdir: base.Dir(), Principles: principles,
		Model: p.cfg.Cartridge.Model, Timeout: base.Timeout,
		Env: cloneStringMap(base.Env),
	}
	if p.opts.PlacementRules != nil {
		req.PlacementRules = p.opts.PlacementRules()
	}
	path := p.opts.AuditStatePath
	if path == "" {
		path = AuditStatePath(config.StateDir(p.cfg.Run.RepoPath))
	}
	if st, err := LoadAuditState(path); err != nil {
		p.warn("could not read the UX steward's state; the plan is reviewed without the last audit's screens", err)
	} else if st.Last != nil {
		req.Screens, req.AuditedAt = append([]domain.UXScreen(nil), st.Last.Assessed...), st.Last.At
	}
	if err := req.Validate(); err != nil {
		return agents.UXPlanReviewRequest{}, err
	}
	return req, nil
}

// cloneStringMap copies m; nil stays nil.
func cloneStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// uxCount adds to the run's review counters.
func (p *Planner) uxCount(reviews, revisions, vetoed int) {
	p.mu.Lock()
	p.ux.Reviews += reviews
	p.ux.Revisions += revisions
	p.ux.Vetoed += vetoed
	r := p.run
	p.mu.Unlock()
	if r != nil {
		r.VitalsChanged()
	}
}

// publishUXReview announces one review.
func (p *Planner) publishUXReview(ev events.UXPlanReviewed) {
	r := p.host()
	if r == nil {
		return
	}
	ev.Meta = r.Meta()
	r.Publish(ev)
}

// postUXReviews records the round's reviews on the run epic, in the D-25
// form, once the epic exists: after the plan that created it, or on an
// earlier round's epic. A first round whose plan the veto emptied has no
// epic yet, and its reviews are in the run log only.
func (p *Planner) postUXReviews(ctx context.Context, reviews []uxReviewed) {
	r := p.host()
	if r == nil || p.opts.UXReviewPoster == nil || len(reviews) == 0 {
		return
	}
	epic := r.Epic()
	if epic == "" {
		return
	}
	for _, rv := range reviews {
		if _, err := p.opts.UXReviewPoster.PostMessage(ctx, epic, beads.ActorFor(rv.agent), rv.review); err != nil {
			p.warn("could not record the UX steward's plan review on the run epic "+string(epic), err)
			return
		}
	}
}

// uxVetoMessage is the warning that names what the veto dropped and why.
func uxVetoMessage(round, revision int, review domain.UXPlanReview, dropped []domain.PlanBead) string {
	why := make(map[string][]string)
	for _, it := range review.ReviseItems() {
		why[it.Bead] = append(why[it.Bead], fmt.Sprintf("%s: %s", it.Issue, strings.Join(strings.Fields(it.Detail), " ")))
	}
	parts := make([]string, 0, len(dropped))
	for _, b := range dropped {
		reason := "it depends on a vetoed bead"
		if w := why[b.Key]; len(w) > 0 {
			reason = strings.Join(w, "; ")
		}
		parts = append(parts, fmt.Sprintf("%s %q (%s)", b.Key, b.Title, reason))
	}
	return fmt.Sprintf("the UX steward vetoed %s of plan round %d after %s: %s",
		planCount(len(dropped), "bead"), round, planCount(revision, "revision"), strings.Join(parts, ", "))
}

// WithPlanReviews folds the steward's plan reviews into the vitals; a run
// whose plans are not reviewed is left as it was. Call it after
// [RunVitals.WithSteward], which replaces the steward's entry.
func (v RunVitals) WithPlanReviews(p *Planner) RunVitals {
	if p == nil {
		return v
	}
	st, ok := p.UXPlanReviews()
	if !ok {
		return v
	}
	s := StewardStatus{NoAudits: true}
	if v.Steward != nil {
		s = *v.Steward
	}
	s.PlanReviews, s.PlanRevisions, s.Vetoed = st.Reviews, st.Revisions, st.Vetoed
	v.Steward = &s
	return v
}
