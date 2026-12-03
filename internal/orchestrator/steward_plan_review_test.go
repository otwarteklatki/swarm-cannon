package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/beads"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/mock"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/events"
)

// Tests for the UX steward's review of product-owner plans (Phase 5): notes,
// a revision inside the planning round, the veto, failing closed, one
// review of a parallel round, and nothing at all in brief mode or with the
// steward off. Every helper here is prefixed "uxReview".

// uxReviewer is a fake [UXPlanReviewRunner]: it answers what the test
// scripted and records every request and firing it was given.
type uxReviewer struct {
	mu      sync.Mutex
	reqs    []agents.UXPlanReviewRequest
	firings []Firing
	next    func(n int, req agents.UXPlanReviewRequest) (domain.UXPlanReview, error)
}

func (r *uxReviewer) ReviewPlan(_ context.Context, f Firing, req agents.UXPlanReviewRequest) (domain.UXPlanReview, agents.Transcript, error) {
	r.mu.Lock()
	r.reqs = append(r.reqs, req)
	r.firings = append(r.firings, f)
	n, next := len(r.reqs), r.next
	r.mu.Unlock()
	if next == nil {
		return domain.UXPlanReview{Outcome: domain.UXPlanApprove}, agents.Transcript{}, nil
	}
	review, err := next(n, req)
	return review, agents.Transcript{}, err
}

func (r *uxReviewer) setNext(fn func(n int, req agents.UXPlanReviewRequest) (domain.UXPlanReview, error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next = fn
}

func (r *uxReviewer) requests() []agents.UXPlanReviewRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]agents.UXPlanReviewRequest(nil), r.reqs...)
}

func (r *uxReviewer) agents() []domain.Agent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]domain.Agent, len(r.firings))
	for i, f := range r.firings {
		out[i] = f.Agent
	}
	return out
}

// uxReviewFixture is a planning fixture whose plans the steward reviews.
type uxReviewFixture struct {
	*planningFixture
	Review    *uxReviewer
	Poster    *stewardPoster
	StatePath string
	firings   []Firing
	fmu       sync.Mutex
}

// uxReviewOn turns the steward and its plan reviews on in eff, with one
// revision allowed.
func uxReviewOn(eff *config.Effective) {
	st := config.DefaultSteward()
	st.Enabled, st.ServeCommand, st.Flows, st.UIPaths = true, "bin/serve", []string{"/flows.md"}, []string{"web/*"}
	st.PlanReview, st.MaxPlanRevisions = true, 1
	eff.Steward = st
}

// uxReviewSetup is planningSetup with the steward reviewing plans. brief is
// the -m text; empty means autopilot. The run is not started: tests call
// fire, which makes one planning firing the way the scheduler would.
func uxReviewSetup(t *testing.T, brief string, tune func(*PlannerOptions)) *uxReviewFixture {
	t.Helper()
	review, poster := &uxReviewer{}, &stewardPoster{}
	statePath := filepath.Join(t.TempDir(), UXDirName, AuditStateFileName)
	f := &uxReviewFixture{Review: review, Poster: poster, StatePath: statePath}
	f.planningFixture = planningSetup(t, brief, func(o *PlannerOptions) {
		o.UXReview, o.UXReviewPoster, o.AuditStatePath = review, poster, statePath
		if tune != nil {
			tune(o)
		}
	})
	uxReviewOn(f.Eff)
	return f
}

// fire makes one planning firing, as the scheduler would, numbered after
// the planner's attempts.
func (f *uxReviewFixture) fire(t *testing.T) (FireResult, error) {
	t.Helper()
	n := f.Planner.Status().Attempts + 1
	fi := Firing{
		Demand: planDemand(), Run: f.Run,
		Agent:  domain.Agent{ID: domain.AgentID(fmt.Sprintf("po-plan-%d", n)), Role: domain.RolePO},
		Update: func(domain.Agent) {},
	}
	f.fmu.Lock()
	f.firings = append(f.firings, fi)
	f.fmu.Unlock()
	return f.Planner.Fire(context.Background(), fi)
}

// uxReviewPlan is a plan of the keys given; a key with a colon names the
// keys it depends on after it ("c:a,b").
func uxReviewPlan(specs ...string) domain.Plan {
	p := domain.Plan{Brief: "the work worth doing"}
	for _, spec := range specs {
		key, deps, _ := strings.Cut(spec, ":")
		b := domain.PlanBead{
			Key: key, Title: "Do " + key, Acceptance: "it is done", Priority: domain.PriorityDefault,
			Description: "Add the " + key + " control.\nPlacement: the chat screen, in the More menu under a reply.",
		}
		if deps != "" {
			b.Deps = strings.Split(deps, ",")
		}
		p.Beads = append(p.Beads, b)
	}
	return p
}

// uxReviewKeys is a plan of independent beads whose keys are taken as they
// are, namespaced ones ("p1:export") included.
func uxReviewKeys(keys ...string) domain.Plan {
	p := uxReviewPlan(make([]string, len(keys))...)
	for i, k := range keys {
		p.Beads[i].Key, p.Beads[i].Title = k, "Do "+k
	}
	return p
}

// uxNote and uxRevise are review items.
func uxNote(bead, instruction string) domain.UXPlanReviewItem {
	return domain.UXPlanReviewItem{Bead: bead, Action: domain.UXPlanNote, Issue: domain.UXIssueBreaksPlacementRule,
		Detail: "The header already has eight buttons.", Instruction: instruction}
}

func uxRevise(bead string) domain.UXPlanReviewItem {
	return domain.UXPlanReviewItem{Bead: bead, Action: domain.UXPlanReviseBead, Issue: domain.UXIssueOverloadsSurface,
		Detail: "The reply row is overloaded (14 visible actions).", Instruction: "Put it in the More menu under the reply."}
}

// uxReviewEvents picks the plan review events, the plans produced and the
// planning warnings out of evs.
func uxReviewEvents(evs []events.Event) (reviews []events.UXPlanReviewed, plans []events.PlanProduced, warnings []events.Warning) {
	for _, ev := range evs {
		switch e := ev.(type) {
		case events.UXPlanReviewed:
			reviews = append(reviews, e)
		case events.PlanProduced:
			plans = append(plans, e)
		case events.Warning:
			if e.Source == SourcePlanning {
				warnings = append(warnings, e)
			}
		}
	}
	return reviews, plans, warnings
}

// appliedKeys are the keys of the nth plan the applier was given.
func (f *uxReviewFixture) appliedPlan(t *testing.T, n int) domain.Plan {
	t.Helper()
	f.Applier.mu.Lock()
	defer f.Applier.mu.Unlock()
	require.GreaterOrEqual(t, len(f.Applier.calls), n, "plan %d was never applied", n)
	return f.Applier.calls[n-1].Plan
}

func uxKeys(p domain.Plan) []string {
	out := make([]string, 0, len(p.Beads))
	for _, b := range p.Beads {
		out = append(out, b.Key)
	}
	return out
}

// TestStewardPlanReviewApprovesWithNotes: a plan the steward approves is
// applied with each note appended to the bead it names; the steward was
// given the candidate beads, the placement rules, the last audit's screens,
// the repository's principles and the repository; the product owner was
// asked for Placement lines; and the review is announced, posted on the epic
// and counted.
func TestStewardPlanReviewApprovesWithNotes(t *testing.T) {
	rules := []domain.UXRule{{Surface: "Object page header", Rule: "Copy and download go in one Export menu."}}
	f := uxReviewSetup(t, "", func(o *PlannerOptions) {
		o.PlacementRules = func() []domain.UXRule { return rules }
	})
	principles := filepath.Join(t.TempDir(), "principles.md")
	require.NoError(t, os.WriteFile(principles, []byte("Prices are always visible next to what they buy.\n"), 0o600))
	f.Eff.Steward.Principles = []string{principles}
	screens := []domain.UXScreen{{
		ID: "object-page", Title: "Table", Flow: "Read the table", URL: "/object.html",
		Purpose: "Read the table.", VisibleActions: 15, Assessment: domain.UXOverloaded,
		Screenshots: []string{"01-object-page-1280x800.png"},
	}}
	audited := planningEpoch.Add(-time.Hour)
	require.NoError(t, SaveAuditState(f.StatePath, AuditState{Last: &AuditStateLast{
		At: audited, Commit: stewardSHA, Outcome: events.UXAuditFiled, Screens: 1, Assessed: screens,
	}}))

	f.Runner.setPlan(uxReviewPlan("export", "docs:export"))
	f.Review.setNext(func(int, agents.UXPlanReviewRequest) (domain.UXPlanReview, error) {
		return domain.UXPlanReview{Outcome: domain.UXPlanApprove, Items: []domain.UXPlanReviewItem{
			uxNote("export", "Add Download CSV to the Export menu in the object page toolbar."),
		}}, nil
	})
	res, err := f.fire(t)
	require.NoError(t, err)
	assert.Equal(t, domain.MessagePlan, res.Produced)

	// The product owner was told its plan is reviewed.
	po, ok := f.Runner.last()
	require.True(t, ok)
	assert.True(t, po.UXReview)
	p, err := agents.PlanPrompt(po)
	require.NoError(t, err)
	assert.Contains(t, p.Text, agents.PlanPlacementParagraph)

	// One review, of the validated plan, before anything was created.
	reqs := f.Review.requests()
	require.Len(t, reqs, 1)
	req := reqs[0]
	assert.Equal(t, []string{"export", "docs"}, uxKeys(req.Plan))
	assert.Equal(t, "steward-plan-1", req.AgentID.String(), "S1: steward-plan-<round>")
	assert.Equal(t, 1, req.Round)
	assert.Zero(t, req.Revision)
	assert.Equal(t, 1, req.RevisionsLeft)
	assert.Equal(t, rules, req.PlacementRules)
	assert.Equal(t, screens, req.Screens)
	assert.True(t, req.AuditedAt.Equal(audited))
	require.Len(t, req.Principles, 1)
	assert.Contains(t, req.Principles[0].Content, "Prices are always visible")
	assert.Equal(t, f.Repo, req.Workdir, "it reads the repository, like the product owner")
	assert.Equal(t, f.Repo, req.Repo.Root)
	agentsFired := f.Review.agents()
	require.Len(t, agentsFired, 1)
	assert.Equal(t, domain.RoleSteward, agentsFired[0].Role)

	// The prompt it was given says all of that.
	rp, err := agents.UXPlanReviewPrompt(req)
	require.NoError(t, err)
	for _, want := range []string{
		"# UX steward — ux plan review", "## The plan", `"key": "export"`, "## The last audit",
		"| Table (`object-page`) | `/object.html` | overloaded | 15 |", "## This product's own principles",
		"## " + agents.PlacementRulesTitle, "Copy and download go in one Export menu.",
		"- Tool policy: read_only", "## Output contract (ux_plan_review)",
	} {
		assert.Contains(t, rp.Text, want)
	}

	// Applied with the note on the bead it names, and nothing else changed.
	applied := f.appliedPlan(t, 1)
	assert.Equal(t, []string{"export", "docs"}, uxKeys(applied))
	assert.Equal(t, uxReviewPlan("export").Beads[0].Description+"\n\n"+agents.UXPlanNotePrefix+
		"Add Download CSV to the Export menu in the object page toolbar.", applied.Beads[0].Description)
	assert.Equal(t, uxReviewPlan("docs").Beads[0].Description, applied.Beads[1].Description)
	assert.Equal(t, []string{"export"}, applied.Beads[1].Deps)

	st := f.Planner.Status()
	assert.Equal(t, 1, st.Plans)
	assert.Equal(t, 2, st.Beads)
	assert.Zero(t, st.Rejections)
	assert.Zero(t, st.Failures)

	reviews, plans, warnings := uxReviewEvents(f.events())
	require.Len(t, reviews, 1)
	assert.Equal(t, events.UXPlanReviewed{Meta: reviews[0].Meta, Round: 1, Agent: "steward-plan-1",
		Outcome: domain.UXPlanApprove, Notes: 1}, reviews[0])
	require.Len(t, plans, 1)
	assert.Contains(t, plans[0].Plan.Beads[0].Description, agents.UXPlanNotePrefix, "the plan announced is the plan applied")
	assert.Empty(t, warnings)

	// Posted on the epic the plan created, in the D-25 form.
	require.Len(t, f.Poster.posts, 1)
	assert.Equal(t, domain.BeadID("sc-epic"), f.Poster.posts[0].Bead)
	assert.Equal(t, beads.ActorFor("steward-plan-1"), f.Poster.posts[0].Actor)
	posted, ok := f.Poster.posts[0].Msg.(domain.UXPlanReview)
	require.True(t, ok, "%T", f.Poster.posts[0].Msg)
	assert.Equal(t, domain.UXPlanApprove, posted.Outcome)

	// Counted in the steward's vitals, which exist for the reviews alone
	// when the run makes no audits.
	counts, on := f.Planner.UXPlanReviews()
	require.True(t, on)
	assert.Equal(t, UXPlanReviewStatus{Reviews: 1}, counts)
	v := Vitals(f.Clock.Now(), f.Planner, nil, nil).WithPlanReviews(f.Planner)
	require.NotNil(t, v.Steward)
	assert.True(t, v.Steward.NoAudits)
	assert.Equal(t, "steward: 1 plan review, 0 plans sent back, 0 beads vetoed", v.StewardLine())
}

// TestStewardPlanReviewRevisionRound: the steward asks for a revision, the
// product owner is fired again with its plan and the objections and its new
// plan is reviewed again, all inside the one planning firing: the planning
// slot stays held, and the revision is not a rejected plan, even with
// max_plan_rejections at 1.
func TestStewardPlanReviewRevisionRound(t *testing.T) {
	f := uxReviewSetup(t, "", func(o *PlannerOptions) { o.RejectionLimit = 1 })
	first := uxReviewPlan("translate", "settings")
	first.Beads[0].Description = "Add a Translate link under every reply."
	revised := uxReviewPlan("translate", "settings")
	f.Runner.setNext(func(n int) (domain.Plan, error) {
		if n == 1 {
			return first, nil
		}
		return revised, nil
	})
	inReview := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	f.Review.setNext(func(n int, _ agents.UXPlanReviewRequest) (domain.UXPlanReview, error) {
		if n == 1 {
			return domain.UXPlanReview{Outcome: domain.UXPlanRevise, Items: []domain.UXPlanReviewItem{
				uxRevise("translate"), uxNote("settings", "Use the Appearance group."),
			}}, nil
		}
		once.Do(func() { close(inReview) })
		<-release
		return domain.UXPlanReview{Outcome: domain.UXPlanApprove}, nil
	})

	// Through the scheduler, so the slot it reserved can be watched.
	f.start()
	select {
	case <-inReview:
	case <-time.After(schedWait(schedPollBudget)):
		t.Fatal("the revised plan was never reviewed")
	}
	st := f.Sched.Status()
	assert.Equal(t, 1, st.Live, "the planning slot is still held while the revised plan is reviewed")
	assert.Equal(t, 1, st.ByRole[domain.RolePO])
	assert.Equal(t, 1, f.Planner.Status().Attempts, "one planning round")
	assert.True(t, f.Planner.Status().Running)
	assert.Zero(t, f.Applier.count(), "nothing is created before the review")
	close(release)
	planningEventually(t, "the revised plan", func() bool { return f.Applier.count() == 1 })

	// The product owner's revision: its own agent, its plan, the objections.
	require.Equal(t, 2, f.Runner.count())
	f.Runner.mu.Lock()
	again := f.Runner.reqs[1]
	f.Runner.mu.Unlock()
	assert.Equal(t, "po-plan-1-r1", again.AgentID.String())
	require.NotNil(t, again.Revision)
	assert.Equal(t, 1, again.Revision.Number)
	assert.Equal(t, first, again.Revision.Plan)
	assert.Equal(t, []domain.UXPlanReviewItem{uxRevise("translate")}, again.Revision.Objections, "the revise items, not the notes")
	assert.True(t, again.Revision.Last, "max_plan_revisions is 1")
	p, err := agents.PlanPrompt(again)
	require.NoError(t, err)
	objections := fbSection(t, p.Text, "UX steward's objections")
	assert.Contains(t, objections, "- `translate` (overloads_surface): The reply row is overloaded (14 visible actions).")
	assert.Contains(t, objections, "What to do: Put it in the More menu under the reply.")
	assert.Contains(t, objections, "This is the last revision.")
	assert.Contains(t, fbSection(t, p.Text, "Your plan, as the UX steward reviewed it"), "Add a Translate link under every reply.")

	// The second review is of the revised plan, and the last one.
	reqs := f.Review.requests()
	require.Len(t, reqs, 2)
	assert.Equal(t, "steward-plan-1-r1", reqs[1].AgentID.String())
	assert.Equal(t, 1, reqs[1].Revision)
	assert.Zero(t, reqs[1].RevisionsLeft)
	assert.Equal(t, revised, reqs[1].Plan)
	assert.Equal(t, revised, f.appliedPlan(t, 1), "the revised plan, approved with no notes, is what was created")

	// A revision is part of the round, not a rejected plan.
	ps := f.Planner.Status()
	assert.Equal(t, 1, ps.Plans)
	assert.Zero(t, ps.Rejections)
	assert.Zero(t, ps.GaveUp)
	assert.Zero(t, ps.Failures)
	counts, _ := f.Planner.UXPlanReviews()
	assert.Equal(t, UXPlanReviewStatus{Reviews: 2, Revisions: 1}, counts)

	reviews, _, warnings := uxReviewEvents(f.events())
	require.Len(t, reviews, 2)
	assert.Equal(t, domain.UXPlanRevise, reviews[0].Outcome)
	assert.Equal(t, 1, reviews[0].ReviseItems)
	assert.Equal(t, 1, reviews[0].Notes)
	assert.Zero(t, reviews[0].Dropped, "sent back, not vetoed")
	assert.Equal(t, domain.UXPlanApprove, reviews[1].Outcome)
	assert.Equal(t, 1, reviews[1].Revision)
	assert.Empty(t, warnings)
	assert.Len(t, f.Poster.posts, 2, "both reviews are on the epic")
}

// TestStewardPlanReviewVetoDropsBeadAndDependents: once the revisions are
// spent, the beads named in revise items and every bead that depends on one
// are dropped, the rest is applied with its notes, and a warning names what
// was dropped and why. A plan the veto empties is an empty plan.
func TestStewardPlanReviewVetoDropsBeadAndDependents(t *testing.T) {
	t.Run("the vetoed beads and their dependents go, the rest is applied", func(t *testing.T) {
		f := uxReviewSetup(t, "", nil)
		plan := uxReviewPlan("reply-translate", "reply-tone:reply-translate", "reply-docs:reply-tone", "theme", "csv")
		f.Runner.setPlan(plan)
		f.Review.setNext(func(int, agents.UXPlanReviewRequest) (domain.UXPlanReview, error) {
			return domain.UXPlanReview{Outcome: domain.UXPlanRevise, Items: []domain.UXPlanReviewItem{
				uxRevise("reply-translate"), uxNote("theme", "Use the Appearance group."),
			}}, nil
		})
		_, err := f.fire(t)
		require.NoError(t, err)

		assert.Equal(t, 2, f.Runner.count(), "the product owner revised once")
		assert.Len(t, f.Review.requests(), 2, "and the revision was reviewed")
		applied := f.appliedPlan(t, 1)
		assert.Equal(t, []string{"theme", "csv"}, uxKeys(applied))
		assert.True(t, strings.HasSuffix(applied.Beads[0].Description, "\n\n"+agents.UXPlanNotePrefix+"Use the Appearance group."))
		assert.Equal(t, plan.Beads[4].Description, applied.Beads[1].Description)
		assert.Equal(t, 2, f.Planner.Status().Beads)

		reviews, plans, warnings := uxReviewEvents(f.events())
		require.Len(t, reviews, 2)
		assert.Zero(t, reviews[0].Dropped)
		assert.Equal(t, 3, reviews[1].Dropped)
		assert.True(t, reviews[1].Vetoed())
		require.Len(t, plans, 1)
		assert.Equal(t, []string{"theme", "csv"}, uxKeys(plans[0].Plan))
		require.Len(t, warnings, 1)
		w := warnings[0].Message
		assert.Contains(t, w, "the UX steward vetoed 3 beads of plan round 1 after 1 revision: ")
		assert.Contains(t, w, `reply-translate "Do reply-translate" (overloads_surface: The reply row is overloaded (14 visible actions).)`)
		assert.Contains(t, w, `reply-tone "Do reply-tone" (it depends on a vetoed bead)`)
		assert.Contains(t, w, `reply-docs "Do reply-docs" (it depends on a vetoed bead)`)
		assert.NotContains(t, w, "theme")

		counts, _ := f.Planner.UXPlanReviews()
		assert.Equal(t, UXPlanReviewStatus{Reviews: 2, Revisions: 1, Vetoed: 3}, counts)
		assert.Contains(t, Vitals(f.Clock.Now(), f.Planner, nil, nil).WithPlanReviews(f.Planner).StewardLine(),
			"2 plan reviews, 1 plan sent back, 3 beads vetoed")
	})

	t.Run("with no revisions allowed the first review is the last", func(t *testing.T) {
		f := uxReviewSetup(t, "", nil)
		f.Eff.Steward.MaxPlanRevisions = 0
		f.Runner.setPlan(uxReviewPlan("a", "b"))
		f.Review.setNext(func(_ int, req agents.UXPlanReviewRequest) (domain.UXPlanReview, error) {
			assert.Zero(t, req.RevisionsLeft)
			return domain.UXPlanReview{Outcome: domain.UXPlanRevise, Items: []domain.UXPlanReviewItem{uxRevise("a")}}, nil
		})
		_, err := f.fire(t)
		require.NoError(t, err)
		assert.Equal(t, 1, f.Runner.count())
		assert.Equal(t, []string{"b"}, uxKeys(f.appliedPlan(t, 1)))
	})

	t.Run("a plan the veto empties is an empty plan", func(t *testing.T) {
		f := uxReviewSetup(t, "", nil)
		f.Eff.Steward.MaxPlanRevisions = 0
		f.Runner.setPlan(uxReviewPlan("a", "b:a"))
		f.Review.setNext(func(int, agents.UXPlanReviewRequest) (domain.UXPlanReview, error) {
			return domain.UXPlanReview{Outcome: domain.UXPlanRevise, Items: []domain.UXPlanReviewItem{uxRevise("a")}}, nil
		})
		res, err := f.fire(t)
		require.NoError(t, err, "nothing worth adding is a real answer, not a failed agent")
		assert.Equal(t, domain.MessagePlan, res.Produced)
		assert.Zero(t, f.Applier.count(), "nothing was created")
		st := f.Planner.Status()
		assert.Equal(t, 1, st.Empty)
		assert.Equal(t, 1, st.Plans)
		assert.Zero(t, st.Failures)
		assert.Zero(t, st.Rejections)
		assert.Equal(t, f.Clock.Now().Add(f.Planner.IdleReplanInterval()), st.NextAt, "the run idles as after any empty plan")
		_, plans, warnings := uxReviewEvents(f.events())
		require.Len(t, plans, 1)
		assert.Empty(t, plans[0].Plan.Beads)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0].Message, "the UX steward vetoed 2 beads of plan round 1 after 0 revisions")
		assert.Empty(t, f.Poster.posts, "a first plan the veto emptied made no epic to post on")
	})
}

// TestStewardPlanReviewFailsClosed: a review that cannot be made — the
// session fails after the supervisor's retries, or every reply breaks the
// rules — and the plan is not applied (S4). The planner counts it as a
// failed plan, with the same counter and back-off, and says so once.
func TestStewardPlanReviewFailsClosed(t *testing.T) {
	t.Run("a failed review applies nothing and counts as a failed plan", func(t *testing.T) {
		f := uxReviewSetup(t, "", func(o *PlannerOptions) { o.FailureLimit = 2 })
		f.Runner.setPlan(uxReviewPlan("a"))
		f.Review.setNext(func(int, agents.UXPlanReviewRequest) (domain.UXPlanReview, error) {
			return domain.UXPlanReview{}, errors.New("claude crashed three times")
		})
		_, err := f.fire(t)
		require.ErrorIs(t, err, ErrUXPlanReviewFailed)
		assert.Contains(t, err.Error(), "steward-plan-1: claude crashed three times")
		assert.Zero(t, f.Applier.count(), "the plan was not applied")
		st := f.Planner.Status()
		assert.Equal(t, 1, st.Failures)
		assert.Zero(t, st.Rejections)
		assert.Zero(t, st.Plans)
		assert.Equal(t, f.Clock.Now().Add(f.Planner.IdleReplanInterval()), st.NextAt, "the back-off of a failed plan")

		reviews, plans, warnings := uxReviewEvents(f.events())
		assert.Empty(t, reviews)
		assert.Empty(t, plans, "no plan was produced")
		require.Len(t, warnings, 1, "one warning")
		assert.Equal(t, "the UX steward could not review the plan, so it was not applied (1 failure in a row)", warnings[0].Message)
		assert.Contains(t, warnings[0].Err, "claude crashed three times")
		assert.Empty(t, f.Poster.posts)

		// The second in a row gives the round up, exactly as for any plan.
		f.Clock.Advance(f.Planner.IdleReplanInterval())
		_, err = f.fire(t)
		require.ErrorIs(t, err, ErrUXPlanReviewFailed)
		st = f.Planner.Status()
		assert.Equal(t, 1, st.GaveUp)
		assert.Equal(t, f.Clock.Now().Add(planBackoff(f.Planner.IdleReplanInterval(), 1, DefaultMaxPlanBackoff)), st.NextAt)
		assert.Zero(t, f.Applier.count())
	})

	t.Run("a reply sc cannot trust is a failed review", func(t *testing.T) {
		f := uxReviewSetup(t, "", nil)
		f.Runner.setPlan(uxReviewPlan("a"))
		for _, bad := range []domain.UXPlanReview{
			{Outcome: domain.UXPlanApprove, Items: []domain.UXPlanReviewItem{uxNote("no-such-bead", "x")}},
			{Outcome: domain.UXPlanRevise, Items: []domain.UXPlanReviewItem{uxNote("a", "x")}},
			{Outcome: domain.UXPlanApprove, Items: []domain.UXPlanReviewItem{uxRevise("a")}},
		} {
			f.Review.setNext(func(int, agents.UXPlanReviewRequest) (domain.UXPlanReview, error) { return bad, nil })
			f.Clock.Advance(DefaultMaxPlanBackoff)
			_, err := f.fire(t)
			require.ErrorIs(t, err, ErrUXPlanReviewFailed, "%+v", bad)
			require.ErrorIs(t, err, agents.ErrUXPlanReviewRejected)
		}
		assert.Zero(t, f.Applier.count())
	})

	t.Run("through the supervisor, after its retries", func(t *testing.T) {
		f := uxReviewSetup(t, "", nil)
		f.Runner.setPlan(uxReviewPlan("a"))
		script := mock.NewScenario("the steward crashes")
		script.Rule("steward", mock.Match{Role: string(domain.RoleSteward), Task: string(events.TaskUXPlanReview)}).
			Say("reviewing").Fail(mock.FailCrash, "the steward's session crashed")
		script.Otherwise("never").Say("should not run")
		cart, err := mock.NewAdapter("mock", script)
		require.NoError(t, err)
		cfg := f.Eff.Config
		cfg.ActiveCartridge = "mock"
		cfg.Cartridges = map[string]config.Cartridge{"mock": {}}
		sel, err := cartridge.NewSelector(cfg, map[string]cartridge.Cartridge{"mock": cart}, cartridge.WithClock(f.Clock.Now))
		require.NoError(t, err)
		sup, err := NewSupervisor(SupervisorOptions{
			Cartridges: sel, Bus: f.Bus, Timeout: time.Minute, Now: f.Clock.Now, NoShims: true,
			Sleep: func(context.Context, time.Duration) error { return nil },
		})
		require.NoError(t, err)
		sup.Attach(f.Run)
		t.Cleanup(func() { _ = sup.Close() })
		var spent int
		f.Planner.opts.UXReview = SupervisorUXPlanReviewRunner(sup, func(cartridge.Usage) { spent++ })

		_, err = f.fire(t)
		require.ErrorIs(t, err, ErrUXPlanReviewFailed)
		assert.Len(t, cart.Calls(), 1+DefaultCrashRetries, "the supervisor's crash retries were spent first")
		assert.Zero(t, f.Applier.count(), "the plan was not applied")
		assert.Equal(t, 1, f.Planner.Status().Failures)
		_, statErr := os.Stat(filepath.Join(f.Run.Dir(), "prompts", "steward-plan-1.md"))
		assert.NoError(t, statErr, "the firing path filed the prompt it sent")
		for _, call := range cart.Calls() {
			assert.Equal(t, cartridge.ToolReadOnly, call.Spec.ToolPolicy, "the review is read_only")
			assert.Equal(t, f.Repo, call.Spec.Workdir)
		}

		var failed int
		for _, ev := range f.events() {
			if e, ok := ev.(events.AgentFailed); ok && e.Agent == "steward-plan-1" {
				failed++
			}
		}
		assert.Positive(t, failed, "the failed sessions are announced like any agent's")
	})
}

// TestStewardPlanReviewParallelPlanners: with parallel planners the steward
// reviews once, the reconciled plan, after the reconciliation judge; it
// never sees the producers' candidates.
func TestStewardPlanReviewParallelPlanners(t *testing.T) {
	var mu sync.Mutex
	var order []string
	note := func(s string) {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, s)
	}
	runner := PlanRunnerFunc(func(_ context.Context, _ Firing, req agents.PlanRequest) (domain.Plan, agents.Transcript, error) {
		note("produce " + req.AgentID.String())
		assert.True(t, req.UXReview, "every producer is asked for Placement lines")
		switch req.AgentID {
		case "po-plan-1-p1":
			return uxReviewPlan("export"), agents.Transcript{}, nil
		case "po-plan-1-p2":
			p := uxReviewPlan("theme")
			p.Beads[0].Title = "Choose a theme"
			return p, agents.Transcript{}, nil
		}
		return domain.Plan{}, agents.Transcript{}, fmt.Errorf("unexpected planner %s", req.AgentID)
	})
	judge := planningIndependentJudge()
	f := uxReviewSetup(t, "", func(o *PlannerOptions) {
		o.PlannerCount = 2
		o.Runner = runner
		o.Reviewer = PlanReviewRunnerFunc(func(ctx context.Context, req agents.PlanReconciliationRequest) ([]domain.PlanReview, error) {
			note("reconcile")
			return judge.ReviewPlans(ctx, req)
		})
	})
	f.Review.setNext(func(_ int, req agents.UXPlanReviewRequest) (domain.UXPlanReview, error) {
		note("ux review")
		return domain.UXPlanReview{Outcome: domain.UXPlanApprove, Items: []domain.UXPlanReviewItem{
			uxNote(req.Plan.Beads[0].Key, "Put it in the Export menu."),
		}}, nil
	})
	_, err := f.Planner.Fire(context.Background(), planningParallelFire(f.planningFixture))
	require.NoError(t, err)

	reqs := f.Review.requests()
	require.Len(t, reqs, 1, "exactly one review")
	assert.Equal(t, []string{"p1:export", "p2:theme"}, uxKeys(reqs[0].Plan), "of the reconciled plan")
	assert.Equal(t, "steward-plan-1", reqs[0].AgentID.String())
	mu.Lock()
	got := append([]string(nil), order...)
	mu.Unlock()
	require.Len(t, got, 4)
	assert.ElementsMatch(t, []string{"produce po-plan-1-p1", "produce po-plan-1-p2"}, got[:2])
	assert.Equal(t, []string{"reconcile", "ux review"}, got[2:], "after reconciliation")

	applied := f.appliedPlan(t, 1)
	assert.Equal(t, []string{"p1:export", "p2:theme"}, uxKeys(applied))
	assert.Contains(t, applied.Beads[0].Description, agents.UXPlanNotePrefix+"Put it in the Export menu.")
	reviewed, plans := planningReviewEvents(f.events())
	assert.NotEmpty(t, reviewed, "the reconciliation's own records")
	require.Len(t, plans, 1)
	assert.Contains(t, plans[0].Plan.Beads[0].Description, agents.UXPlanNotePrefix)
	assert.Len(t, f.Poster.posts, 1)

	t.Run("a revision is one product owner, and the veto keeps the edges of the beads that stay", func(t *testing.T) {
		in := domain.CombinedPlan{
			Plan: uxReviewKeys("p1:a", "p2:b"),
			ExternalDeps: []domain.PlanExternalDependency{
				{FromKey: "p1:a", ToID: "sc-old1"}, {FromKey: "p2:b", ToID: "sc-old2"},
			},
		}
		out := uxReviewedCombinedPlan(in, uxReviewKeys("p2:b"))
		assert.Equal(t, []domain.PlanExternalDependency{{FromKey: "p2:b", ToID: "sc-old2"}}, out.ExternalDeps)

		f := uxReviewSetup(t, "", func(o *PlannerOptions) {
			o.PlannerCount = 2
			o.Reviewer = judge
			o.Runner = PlanRunnerFunc(func(_ context.Context, fi Firing, req agents.PlanRequest) (domain.Plan, agents.Transcript, error) {
				switch req.AgentID {
				case "po-plan-1-p1":
					return uxReviewPlan("export"), agents.Transcript{}, nil
				case "po-plan-1-p2":
					p := uxReviewPlan("theme")
					p.Beads[0].Title = "Choose a theme"
					return p, agents.Transcript{}, nil
				case "po-plan-1-r1":
					assert.Nil(t, fi.Update, "the supervisor records the revising product owner")
					require.NotNil(t, req.Revision)
					assert.Equal(t, []string{"p1:export", "p2:theme"}, uxKeys(req.Revision.Plan))
					assert.Equal(t, 2*config.DefaultMaxBeadsPerPlan, req.BeadLimit(), "held to the combined cap of two producers")
					p := uxReviewKeys("p2:theme")
					p.Beads[0].Title = "Choose a theme"
					return p, agents.Transcript{}, nil
				}
				return domain.Plan{}, agents.Transcript{}, fmt.Errorf("unexpected planner %s", req.AgentID)
			})
		})
		f.Review.setNext(func(n int, _ agents.UXPlanReviewRequest) (domain.UXPlanReview, error) {
			if n == 1 {
				return domain.UXPlanReview{Outcome: domain.UXPlanRevise, Items: []domain.UXPlanReviewItem{uxRevise("p1:export")}}, nil
			}
			return domain.UXPlanReview{Outcome: domain.UXPlanApprove}, nil
		})
		_, err := f.Planner.Fire(context.Background(), planningParallelFire(f.planningFixture))
		require.NoError(t, err)
		assert.Len(t, f.Review.requests(), 2)
		assert.Equal(t, []string{"p2:theme"}, uxKeys(f.appliedPlan(t, 1)))
	})
}

// TestStewardPlanReviewOffInBriefMode: in brief mode, with the steward off,
// or with plan_review off, no review is fired and planning is exactly what
// it was, the product owner's prompt included, byte for byte.
func TestStewardPlanReviewOffInBriefMode(t *testing.T) {
	for _, tc := range []struct {
		name  string
		brief string
		tune  func(*config.Steward)
	}{
		{name: "brief mode", brief: "make it work"},
		{name: "the steward off", tune: func(st *config.Steward) { st.Enabled = false }},
		{name: "plan_review off", tune: func(st *config.Steward) { st.PlanReview = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := uxReviewSetup(t, tc.brief, nil)
			if tc.tune != nil {
				tc.tune(&f.Eff.Steward)
			}
			// What the same planner asks the product owner with no steward
			// wired at all.
			runner := f.Planner.opts.UXReview
			f.Planner.opts.UXReview = nil
			want, err := f.Planner.request(context.Background(), Firing{Agent: domain.Agent{ID: "po-plan-1", Role: domain.RolePO}})
			require.NoError(t, err)
			f.Planner.opts.UXReview = runner

			f.Runner.setPlan(uxReviewPlan("a", "b"))
			_, err = f.fire(t)
			require.NoError(t, err)
			assert.Empty(t, f.Review.requests(), "no review was fired")
			assert.Equal(t, uxReviewPlan("a", "b"), f.appliedPlan(t, 1), "the plan is applied as the product owner wrote it")
			_, on := f.Planner.UXPlanReviews()
			assert.False(t, on)
			assert.Nil(t, Vitals(f.Clock.Now(), f.Planner, nil, nil).WithPlanReviews(f.Planner).Steward)
			reviews, _, _ := uxReviewEvents(f.events())
			assert.Empty(t, reviews)
			assert.Empty(t, f.Poster.posts)

			// The product owner's prompt is the one a planner with no
			// steward at all builds.
			got, ok := f.Runner.last()
			require.True(t, ok)
			assert.False(t, got.UXReview)
			assert.Nil(t, got.Revision)
			assert.Equal(t, want, got)
			gotPrompt, err := agents.PlanPrompt(got)
			require.NoError(t, err)
			wantPrompt, err := agents.PlanPrompt(want)
			require.NoError(t, err)
			assert.Equal(t, wantPrompt.Text, gotPrompt.Text)
			assert.NotContains(t, gotPrompt.Text, "Placement:")
		})
	}
}
