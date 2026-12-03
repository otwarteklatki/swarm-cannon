package agents_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/agents/prompt"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/structured"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/events"
)

// uxpPlan is the plan the review tests look at: a reply action, a bead that
// depends on it, one that depends on that, and an unrelated one.
func uxpPlan() domain.Plan {
	bead := func(key, title, desc string, deps ...string) domain.PlanBead {
		return domain.PlanBead{Key: key, Title: title, Description: desc, Acceptance: "it works",
			Priority: domain.PriorityDefault, Deps: deps}
	}
	return domain.Plan{Brief: "next", Beads: []domain.PlanBead{
		bead("reply-translate", "Translate a reply", "Add Translate.\nPlacement: chat screen, a link under the reply."),
		bead("reply-tone", "Change a reply's tone", "Tone variations.", "reply-translate"),
		bead("reply-docs", "Document the reply actions", "Docs.", "reply-tone"),
		bead("export-csv", "Download the table as CSV", "CSV export.\nPlacement: object page, the Export menu."),
	}}
}

func uxpItem(bead string, action domain.UXPlanReviewAction, instruction string) domain.UXPlanReviewItem {
	return domain.UXPlanReviewItem{Bead: bead, Action: action, Issue: domain.UXIssueOverloadsSurface,
		Detail: "The reply row is overloaded.", Instruction: instruction}
}

// uxpRequest is a review request for the plan.
func uxpRequest() agents.UXPlanReviewRequest {
	return agents.UXPlanReviewRequest{
		Run: "20261116-120000-abcd", AgentID: "steward-plan-3", Round: 3, RevisionsLeft: 1,
		Plan: uxpPlan(), Workdir: "/work/fixture",
		Repo: prompt.RepoContext{
			Root: "/work/fixture", DefaultBranch: "main", Stack: []string{"Go"},
			Tree: []string{"web/", "web/chat.html", "web/object.html"}, TreeTotal: 3, TreeDepth: prompt.DefaultTreeDepth,
		},
		Principles: []prompt.Doc{{Name: "principles.md", Content: "Prices are always visible next to what they buy."}},
		Screens: []domain.UXScreen{
			{ID: "chat-reply", Title: "Chat", URL: "/chat.html", Purpose: "Read the reply and act on it.",
				VisibleActions: 14, Assessment: domain.UXOverloaded},
			{ID: "settings", Title: "Settings", URL: "/clear.html", Purpose: "Change a setting.",
				VisibleActions: 1, Assessment: domain.UXClear},
		},
		AuditedAt:      time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC),
		PlacementRules: stewardPlacementRules(),
	}
}

// TestStewardUXPlanReviewChecks: what sc refuses to take on trust in a
// review (an outcome that disagrees with its items, an unknown bead key),
// the retry a refused reply gets inside its firing, and what an accepted
// one does to the plan: notes appended, the veto dropping its beads and
// every bead that depends on one.
func TestStewardUXPlanReviewChecks(t *testing.T) {
	t.Parallel()
	plan := uxpPlan()
	revise := uxpItem("reply-translate", domain.UXPlanReviseBead, "Put it in the More menu.")
	note := uxpItem("export-csv", domain.UXPlanNote, "Add it to the Export menu.")

	for name, tc := range map[string]struct {
		review domain.UXPlanReview
		want   string
	}{
		"approve with notes":   {review: domain.UXPlanReview{Outcome: domain.UXPlanApprove, Items: []domain.UXPlanReviewItem{note}}},
		"approve with nothing": {review: domain.UXPlanReview{Outcome: domain.UXPlanApprove}},
		"revise":               {review: domain.UXPlanReview{Outcome: domain.UXPlanRevise, Items: []domain.UXPlanReviewItem{revise, note}}},
		"revise with no revise item": {
			review: domain.UXPlanReview{Outcome: domain.UXPlanRevise, Items: []domain.UXPlanReviewItem{note}},
			want:   "the outcome is revise but no item is a revise item",
		},
		"approve with a revise item": {
			review: domain.UXPlanReview{Outcome: domain.UXPlanApprove, Items: []domain.UXPlanReviewItem{revise, note}},
			want:   "the outcome is approve but 1 item is revise",
		},
		"an unknown bead": {
			review: domain.UXPlanReview{Outcome: domain.UXPlanApprove, Items: []domain.UXPlanReviewItem{
				uxpItem("reply_translate", domain.UXPlanNote, "x"),
			}},
			want: `item 1 names bead "reply_translate", which is not a key of the plan`,
		},
	} {
		err := agents.ValidateUXPlanReview(plan, tc.review)
		if tc.want == "" {
			assert.NoError(t, err, name)
			continue
		}
		require.ErrorIs(t, err, agents.ErrUXPlanReviewRejected, name)
		assert.Contains(t, err.Error(), tc.want, name)
	}

	// A reply that breaks a rule is a retryable parse error with the rule
	// quoted back, the shape the firing's retry feeds to the model.
	req := uxpRequest()
	reply := "Reviewed.\n\n```" + structured.Fence + "\n" +
		`{"outcome":"approve","items":[{"bead":"nope","action":"note","issue":"other","detail":"d","instruction":"i"}]}` +
		"\n```\n"
	_, _, err := agents.ParseUXPlanReviewOutput(req, reply)
	pe, ok := structured.AsParseError(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, domain.MessageUXPlanReview.String(), pe.Contract)
	assert.Equal(t, []string{`item 1 names bead "nope", which is not a key of the plan: copy the key exactly`}, pe.Problems)
	assert.True(t, errors.Is(err, agents.ErrUXPlanReviewRejected))
	require.Error(t, agents.UXPlanReviewCheck(req)(structured.Parsed{}, reply))
	good := strings.Replace(reply, `"nope"`, `"export-csv"`, 1)
	review, _, err := agents.ParseUXPlanReviewOutput(req, good)
	require.NoError(t, err)
	assert.Equal(t, domain.UXPlanApprove, review.Outcome)
	require.NoError(t, agents.UXPlanReviewCheck(req)(structured.Parsed{}, good))

	// Notes go on their bead's description, one line each; the plan given
	// is left alone.
	twoNotes := domain.UXPlanReview{Outcome: domain.UXPlanApprove, Items: []domain.UXPlanReviewItem{
		note, uxpItem("export-csv", domain.UXPlanNote, "Label it\n  Download CSV."),
	}}
	noted := agents.WithUXPlanNotes(plan, twoNotes)
	assert.Equal(t, "CSV export.\nPlacement: object page, the Export menu.\n\n"+
		agents.UXPlanNotePrefix+"Add it to the Export menu.\n"+agents.UXPlanNotePrefix+"Label it Download CSV.",
		noted.Beads[3].Description)
	assert.Equal(t, plan.Beads[:3], noted.Beads[:3])
	assert.Equal(t, uxpPlan(), plan, "the plan passed in is not changed")

	// The veto: the named bead, and its dependents however deep.
	kept, dropped := agents.VetoUXPlan(plan, domain.UXPlanReview{Outcome: domain.UXPlanRevise,
		Items: []domain.UXPlanReviewItem{revise, note}})
	assert.Equal(t, []domain.PlanBead{plan.Beads[3]}, kept.Beads)
	assert.Equal(t, "next", kept.Brief)
	require.Len(t, dropped, 3)
	for i, key := range []string{"reply-translate", "reply-tone", "reply-docs"} {
		assert.Equal(t, key, dropped[i].Key)
	}
	assert.NoError(t, kept.Validate(), "what is left is a whole plan")
	assert.Equal(t, uxpPlan(), plan)
	kept, dropped = agents.VetoUXPlan(plan, domain.UXPlanReview{Outcome: domain.UXPlanRevise,
		Items: []domain.UXPlanReviewItem{uxpItem("reply-docs", domain.UXPlanReviseBead, "x")}})
	assert.Len(t, kept.Beads, 3, "a bead nothing depends on goes alone")
	assert.Len(t, dropped, 1)
}

// TestStewardUXPlanReviewRequests: what a review request and a revising
// product owner's request must hold, and the read_only spec a review is
// fired with.
func TestStewardUXPlanReviewRequests(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*agents.UXPlanReviewRequest){
		"no run":           func(r *agents.UXPlanReviewRequest) { r.Run = "" },
		"relative workdir": func(r *agents.UXPlanReviewRequest) { r.Workdir = "repo" },
		"no beads":         func(r *agents.UXPlanReviewRequest) { r.Plan = domain.Plan{} },
	} {
		req := uxpRequest()
		mutate(&req)
		assert.ErrorIs(t, req.Validate(), agents.ErrInvalidUXPlanReviewRequest, name)
	}

	spec, p, err := agents.UXPlanReviewRunSpec(uxpRequest())
	require.NoError(t, err)
	assert.Equal(t, cartridge.ToolReadOnly, spec.ToolPolicy)
	assert.Nil(t, spec.Browser, "a plan review needs no browser")
	assert.Equal(t, "/work/fixture", spec.Workdir)
	assert.Equal(t, events.TaskUXPlanReview, p.Task)
	assert.True(t, agents.MustContractFor(domain.MessageUXPlanReview).HasPromptSuffix(p.Text))

	last := uxpRequest()
	last.RevisionsLeft, last.Revision, last.AgentID = 0, 1, "steward-plan-3-r1"
	lp, err := agents.UXPlanReviewPrompt(last)
	require.NoError(t, err)
	assert.Contains(t, lp.Text, "This is the last review of this plan")
	assert.Contains(t, lp.Text, "after revising its plan once")
	none := uxpRequest()
	none.Screens = nil
	np, err := agents.UXPlanReviewPrompt(none)
	require.NoError(t, err)
	assert.Contains(t, np.Text, "No audit of the running product has been accepted yet.")

	// The product owner's side.
	po := poGoldenRequest(domain.RunModeAutopilot)
	rev := &agents.PlanRevision{Number: 1, Plan: uxpPlan(), Objections: []domain.UXPlanReviewItem{
		uxpItem("reply-translate", domain.UXPlanReviseBead, "x"),
	}}
	for name, tc := range map[string]struct {
		mutate func(*agents.PlanRequest)
		ok     bool
	}{
		"reviewed":                {mutate: func(r *agents.PlanRequest) { r.UXReview = true }, ok: true},
		"revising":                {mutate: func(r *agents.PlanRequest) { r.UXReview, r.Revision = true, rev }, ok: true},
		"a revision not reviewed": {mutate: func(r *agents.PlanRequest) { r.Revision = rev }},
		"brief mode reviewed": {mutate: func(r *agents.PlanRequest) {
			*r = poGoldenRequest(domain.RunModeBrief)
			r.UXReview = true
		}},
		"a revision with no objections": {mutate: func(r *agents.PlanRequest) {
			r.UXReview, r.Revision = true, &agents.PlanRevision{Number: 1, Plan: uxpPlan()}
		}},
	} {
		req := po
		tc.mutate(&req)
		if tc.ok {
			assert.NoError(t, req.Validate(), name)
		} else {
			assert.ErrorIs(t, req.Validate(), agents.ErrInvalidPlanRequest, name)
		}
	}
}

// TestStewardPlanReviewPromptGoldens pins the three prompts plan review
// adds: the product owner's plan with the Placement paragraph, its revision
// with the steward's objections, and the steward's review. Without plan
// review the product owner's prompt is its existing golden, byte for byte.
func TestStewardPlanReviewPromptGoldens(t *testing.T) {
	t.Parallel()

	t.Run("po-plan-autopilot-ux-review", func(t *testing.T) {
		t.Parallel()
		req := poGoldenRequest(domain.RunModeAutopilot)
		req.UXReview = true
		p, err := agents.PlanPrompt(req)
		require.NoError(t, err)
		body := poPlanBody(t, p)
		assert.Contains(t, body, agents.PlanPlacementParagraph)
		bare, err := agents.PlanPrompt(poGoldenRequest(domain.RunModeAutopilot))
		require.NoError(t, err)
		assert.NotContains(t, bare.Text, "Placement:")
		assert.Equal(t, strings.Replace(p.Text, "\n"+agents.PlanPlacementParagraph, "", 1), bare.Text,
			"the paragraph is the only difference")
		stewardGolden(t, "po-plan-autopilot-ux-review", body)
	})

	t.Run("po-plan-autopilot-revision", func(t *testing.T) {
		t.Parallel()
		req := poGoldenRequest(domain.RunModeAutopilot)
		req.AgentID = "po-plan-3-r1"
		req.UXReview = true
		req.Revision = &agents.PlanRevision{Number: 1, Plan: uxpPlan(), Last: true, Objections: []domain.UXPlanReviewItem{
			{Bead: "reply-translate", Action: domain.UXPlanReviseBead, Issue: domain.UXIssueOverloadsSurface,
				Detail:      "The last audit found 14 visible actions under every reply; this adds a fifteenth.",
				Instruction: "Put Translate in the More menu under the reply, beside Listen."},
		}}
		p, err := agents.PlanPrompt(req)
		require.NoError(t, err)
		assert.True(t, p.Fits(), "prompt over budget: %d/%d tokens", p.Tokens, p.MaxTokens)
		stewardGolden(t, "po-plan-autopilot-revision", poPlanBody(t, p))
	})

	t.Run("steward-ux_plan_review", func(t *testing.T) {
		t.Parallel()
		p, err := agents.UXPlanReviewPrompt(uxpRequest())
		require.NoError(t, err)
		assert.True(t, p.Fits(), "prompt over budget: %d/%d tokens", p.Tokens, p.MaxTokens)
		body := stewardBodyBefore(t, p.Text, domain.MessageUXPlanReview)
		principles := strings.Index(body, "## This product's own principles")
		placement := strings.Index(body, "## "+agents.PlacementRulesTitle)
		require.Positive(t, principles)
		assert.Greater(t, placement, principles, "the repository's own principles, written by people, come first")
		assert.Contains(t, body, agents.PlacementRulesForUXPlanReview)
		stewardGolden(t, "steward-ux_plan_review", body)
	})
}
