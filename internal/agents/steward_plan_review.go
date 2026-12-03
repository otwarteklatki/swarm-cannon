package agents

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/otwarteklatki/swarm-cannon/internal/agents/prompt"
	"github.com/otwarteklatki/swarm-cannon/internal/beads"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/structured"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/events"
)

// This file is the UX steward's review of a product-owner plan, before any
// of its beads is created (task ux_plan_review, autopilot only): what the
// steward is given, what it is told, the checks sc runs on its reply, and
// what sc does with an accepted one. It also holds the two things the
// product owner is told because its plans are reviewed: the Placement line
// every visible bead ends with, and, after a review that asked for one, the
// steward's objections to answer in a revised plan.

var (
	// ErrInvalidUXPlanReviewRequest is wrapped by every
	// UXPlanReviewRequest.Validate failure.
	ErrInvalidUXPlanReviewRequest = errors.New("agents: invalid UX plan review request")
	// ErrUXPlanReviewRejected is wrapped when a schema-valid review breaks
	// a rule sc checks every review against (ValidateUXPlanReview). Nothing
	// of a rejected review is acted on.
	ErrUXPlanReviewRejected = errors.New("agents: UX plan review rejected")
)

// PlanPlacementParagraph is the paragraph the product owner's "How to shape
// each bead" section gains when its plans are reviewed by the UX steward.
const PlanPlacementParagraph = "The UX steward reviews this plan before any bead is created. For every bead that " +
	"adds or changes something a person sees, end its `description` with one line " +
	"`Placement: <which screen, which existing group or menu it goes in, and what it sits beside or replaces>`. " +
	"A bead with no visible effect has no such line.\n"

// UXPlanNotePrefix starts the line sc appends to a bead's description for
// each note the steward made on it.
const UXPlanNotePrefix = "UX steward's placement note: "

// PlanRevision is what a product owner revising its plan is shown: the plan
// it made and the steward's revise items on it.
type PlanRevision struct {
	// Number counts the revisions of this round, from 1.
	Number int
	// Plan is the plan as the product owner returned it.
	Plan domain.Plan
	// Objections are the review's revise items.
	Objections []domain.UXPlanReviewItem
	// Last says the plan this revision returns is reviewed for the last
	// time: a bead the steward still objects to is dropped.
	Last bool
}

func (r *PlanRevision) validate() error {
	switch {
	case r == nil:
		return nil
	case r.Number < 1:
		return fmt.Errorf("%w: revision %d (they count from 1)", ErrInvalidPlanRequest, r.Number)
	case len(r.Plan.Beads) == 0:
		return fmt.Errorf("%w: a revision needs the plan it revises", ErrInvalidPlanRequest)
	case len(r.Objections) == 0:
		return fmt.Errorf("%w: a revision needs the steward's objections", ErrInvalidPlanRequest)
	}
	return nil
}

// planRevisionSections are the two sections of a revising product owner's
// prompt: its own plan, and the objections to answer. None for a first plan.
func planRevisionSections(r *PlanRevision) []prompt.Section {
	if r == nil {
		return nil
	}
	data, err := json.MarshalIndent(r.Plan, "", "  ")
	if err != nil {
		data = []byte(fmt.Sprintf("%+v", r.Plan)) // a plan always marshals; never reached
	}
	var b strings.Builder
	b.WriteString("Before any bead of your plan was created, the UX steward reviewed it and objected to the beads " +
		"below. Return a whole new plan in the same output format. Answer every objection: give the bead the " +
		"placement the steward asks for and say so in its Placement line, fold it into a bead that already fits, " +
		"or leave it out. Keep the beads nobody objected to as they are unless an answer needs them changed, and " +
		"keep their keys. Never answer by removing something the product can already do.\n\n")
	if r.Last {
		b.WriteString("This is the last revision. The plan you return is reviewed once more, and a bead the steward " +
			"still objects to is dropped, with every bead that depends on it.\n\n")
	} else {
		b.WriteString("The plan you return is reviewed again.\n\n")
	}
	for _, it := range r.Objections {
		fmt.Fprintf(&b, "- `%s` (%s): %s\n  What to do: %s\n", it.Bead, it.Issue,
			oneLine(it.Detail), oneLine(it.Instruction))
	}
	return []prompt.Section{
		{Title: "Your plan, as the UX steward reviewed it", Body: prompt.Fenced("json", string(data))},
		{Title: "UX steward's objections", Body: strings.TrimRight(b.String(), "\n")},
	}
}

// oneLine folds a piece of agent text onto one line.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// UXPlanReviewRequest is everything one plan review firing is built from.
type UXPlanReviewRequest struct {
	// Run is the run the plan belongs to. Required.
	Run domain.RunID
	// AgentID identifies the firing ("steward-plan-3", "steward-plan-3-r1").
	AgentID domain.AgentID
	// Round is the planning round; Revision how many times the product
	// owner has revised the plan in it.
	Round    int
	Revision int
	// RevisionsLeft is how many more times the product owner may revise:
	// zero makes this review the last, and a revise item then drops its
	// bead.
	RevisionsLeft int
	// Plan is the candidate plan: the beads that are to be created. At
	// least one.
	Plan domain.Plan
	// Repo is the repository the steward reads, Workdir the directory it
	// runs in (the repository itself; it edits nothing). Workdir is
	// required, absolute.
	Repo    prompt.RepoContext
	Workdir string
	// Principles are the repository's own UX principles, after the
	// built-in ones.
	Principles []prompt.Doc
	// PlacementRules are the rules in force, read for this firing.
	PlacementRules []domain.UXRule
	// Screens are the last accepted audit's screens with their counts and
	// assessments, and AuditedAt when it finished; none before the first.
	Screens   []domain.UXScreen
	AuditedAt time.Time
	// Model, MaxTurns, Timeout, Env and InheritEnv go to the cartridge.
	Model      string
	MaxTurns   int
	Timeout    time.Duration
	Env        map[string]string
	InheritEnv []string
	// Budget bounds the prompt; the zero value is the default budget.
	Budget prompt.Budget
}

// Validate reports the first problem with the request. Errors wrap
// ErrInvalidUXPlanReviewRequest.
func (r UXPlanReviewRequest) Validate() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w: %s", ErrInvalidUXPlanReviewRequest, fmt.Sprintf(format, a...))
	}
	switch {
	case strings.TrimSpace(string(r.Run)) == "":
		return bad("empty run id")
	case strings.TrimSpace(r.Workdir) == "" || !filepath.IsAbs(r.Workdir):
		return bad("workdir %q is not an absolute directory", r.Workdir)
	case len(r.Plan.Beads) == 0:
		return bad("no beads to review")
	case r.Revision < 0 || r.RevisionsLeft < 0:
		return bad("revision %d with %d left", r.Revision, r.RevisionsLeft)
	}
	return nil
}

// UseShim puts the read-only bd shim in front of the environment the firing
// hands the cartridge (D-21).
func (r *UXPlanReviewRequest) UseShim(s beads.Shim) {
	if r.Env == nil {
		r.Env = make(map[string]string, 1)
	}
	s.Apply(r.Env)
}

// UXPlanReviewPrompt assembles the review prompt: the steward's template and
// principles, the repository, the review's own sections and the
// `ux_plan_review` output contract.
func UXPlanReviewPrompt(req UXPlanReviewRequest) (prompt.Prompt, error) {
	if err := req.Validate(); err != nil {
		return prompt.Prompt{}, err
	}
	contract, err := ContractFor(domain.MessageUXPlanReview)
	if err != nil {
		return prompt.Prompt{}, err
	}
	policy, err := Policy(domain.RoleSteward, events.TaskUXPlanReview)
	if err != nil {
		return prompt.Prompt{}, err
	}
	return prompt.Build(prompt.Request{
		Role:       domain.RoleSteward,
		Task:       events.TaskUXPlanReview,
		AgentID:    req.AgentID,
		RunID:      req.Run,
		ToolPolicy: policy,
		Objective: "Review the product owner's plan below before any of its beads is created: for every bead that " +
			"changes what a person sees, decide whether it lands in the right place. You change nothing yourself.",
		Repo:         req.Repo,
		Instructions: uxPlanReviewInstructions(req),
		Contract:     contract,
		Budget:       req.Budget,
	})
}

// UXPlanReviewRunSpec builds the cartridge invocation of a review firing and
// returns the prompt it was built from. The steward reads the repository and
// edits nothing: the spec runs read_only, with no browser.
func UXPlanReviewRunSpec(req UXPlanReviewRequest) (cartridge.RunSpec, prompt.Prompt, error) {
	p, err := UXPlanReviewPrompt(req)
	if err != nil {
		return cartridge.RunSpec{}, prompt.Prompt{}, err
	}
	spec := cartridge.RunSpec{
		Prompt:     p.Text,
		Workdir:    req.Workdir,
		Model:      req.Model,
		MaxTurns:   req.MaxTurns,
		Timeout:    req.Timeout,
		Env:        cloneEngineerEnv(req.Env),
		InheritEnv: append([]string(nil), req.InheritEnv...),
		Labels: cartridge.LabelsFor(req.Run, domain.Agent{ID: req.AgentID, Role: domain.RoleSteward},
			events.TaskUXPlanReview, 0),
	}
	if err := ApplyPolicy(&spec, domain.RoleSteward, events.TaskUXPlanReview); err != nil {
		return cartridge.RunSpec{}, p, err
	}
	if err := spec.Validate(); err != nil {
		return cartridge.RunSpec{}, p, err
	}
	if p.OverBudget {
		return spec, p, promptBudgetError("UX plan review", p)
	}
	return spec, p, nil
}

// uxPlanReviewInstructions are the review's own sections of the prompt.
func uxPlanReviewInstructions(req UXPlanReviewRequest) []prompt.Section {
	out := []prompt.Section{
		{Title: "The plan", Body: uxPlanReviewPlan(req)},
		{Title: "What to do", Body: uxPlanReviewWhatToDo(req)},
		{Title: "The last audit", Body: uxPlanReviewScreens(req)},
	}
	if len(req.Principles) > 0 {
		out = append(out, prompt.Section{
			Title: "This product's own principles",
			Body: "These come after the principles above and are specific to this product. " +
				"Where one is stricter, it wins.\n\n" + auditDocs(req.Principles),
		})
	}
	// The repository's principles were written by people; the placement
	// rules by an audit. The people's come first.
	return withPlacementRules(out, req.PlacementRules, PlacementRulesForUXPlanReview)
}

// uxPlanReviewPlan renders the candidate beads as the plan JSON the product
// owner wrote, fenced, so a key can be copied exactly and nothing in a
// description can pass for sc's own text.
func uxPlanReviewPlan(req UXPlanReviewRequest) string {
	data, err := json.MarshalIndent(req.Plan, "", "  ")
	if err != nil {
		data = []byte(fmt.Sprintf("%+v", req.Plan)) // a plan always marshals; never reached
	}
	head := "These are the beads the product owner wants to create"
	if req.Revision > 0 {
		head += fmt.Sprintf(", after revising its plan %s to answer your earlier objections", times(req.Revision))
	}
	return head + ". A bead's `key` is how you name it in your reply.\n\n" + prompt.Fenced("json", string(data))
}

// times renders "once", "twice", "3 times".
func times(n int) string {
	switch n {
	case 1:
		return "once"
	case 2:
		return "twice"
	}
	return fmt.Sprintf("%d times", n)
}

// uxPlanReviewWhatToDo is the method, and what becomes of the answer.
func uxPlanReviewWhatToDo(req UXPlanReviewRequest) string {
	var b strings.Builder
	b.WriteString(strings.Join([]string{
		"1. For each bead, decide whether it adds or changes something a person sees. A bead with no visible " +
			"effect (a fix behind the scenes, a test, a chore) gets no item.",
		"2. A visible bead's description should end with a line `Placement: <screen, existing group or menu, " +
			"and what it sits beside or replaces>`. If it has none, or the line does not say where the control goes, " +
			"that is `no_placement`.",
		"3. Read the code that renders the screen it names, and check the placement against the principles above, " +
			"the placement rules and the last audit: a new control on a screen the audit found busy or overloaded is " +
			"`overloads_surface` unless it goes into an existing group or menu; a control for something the product " +
			"can already do elsewhere is `duplicates_existing_ui`; a control where a placement rule says it does not " +
			"go is `breaks_placement_rule`.",
		"4. Write one item per bead and issue. Use `revise` only when the bead as planned would make a screen " +
			"harder to use; use `note` when it can be built as planned and the engineer only needs to know where it " +
			"goes. `instruction` says what to do instead, in a sentence that can be acted on.",
		"5. `outcome` is `revise` when at least one item is `revise`, and `approve` otherwise. A plan whose " +
			"beads are all fine is approved with no items: inventing work is a failure too.",
	}, "\n"))
	b.WriteString("\n\nNever ask for a capability to be removed (the depth rule). Do not review what the beads do, " +
		"only where they put it: whether a feature is worth building is the product owner's call.\n\n")
	b.WriteString("A `note` is added to its bead's description, for the engineer. ")
	if req.RevisionsLeft > 0 {
		b.WriteString("On `revise`, the beads named in revise items go back to the product owner with your " +
			"instructions, and the plan it returns is reviewed again.")
	} else {
		b.WriteString("This is the last review of this plan: on `revise`, every bead named in a revise item is " +
			"dropped, with every bead that depends on it, and the rest is created.")
	}
	return b.String()
}

// uxPlanReviewScreens renders the last audit's screens, or says there are
// none yet.
func uxPlanReviewScreens(req UXPlanReviewRequest) string {
	if len(req.Screens) == 0 {
		return "No audit of the running product has been accepted yet. Judge the screens from the code that renders them."
	}
	var b strings.Builder
	b.WriteString("The screens the last accepted audit looked at")
	if !req.AuditedAt.IsZero() {
		b.WriteString(", on " + req.AuditedAt.UTC().Format("2006-01-02"))
	}
	b.WriteString(". Work that shipped since may have changed them.\n\n")
	b.WriteString("| Screen | Path | Assessment | Visible actions | Purpose |\n|---|---|---|---|---|\n")
	for _, s := range req.Screens {
		fmt.Fprintf(&b, "| %s (`%s`) | `%s` | %s | %d | %s |\n",
			uxCell(s.Title), uxCell(s.ID), uxCell(s.URL), s.Assessment, s.VisibleActions, uxCell(s.Purpose))
	}
	return strings.TrimRight(b.String(), "\n")
}

// uxCell keeps one value inside one table cell.
func uxCell(s string) string {
	return strings.ReplaceAll(strings.Join(strings.Fields(s), " "), "|", "\\|")
}

// ValidateUXPlanReview checks a schema-valid review against the plan it
// reviewed: the outcome is revise exactly when an item is a revise item,
// and every item names a bead of the plan. Errors wrap
// ErrUXPlanReviewRejected.
func ValidateUXPlanReview(plan domain.Plan, r domain.UXPlanReview) error {
	var errs []error
	keys := make(map[string]bool, len(plan.Beads))
	for _, b := range plan.Beads {
		keys[b.Key] = true
	}
	for i, it := range r.Items {
		if !keys[it.Bead] {
			errs = append(errs, fmt.Errorf("item %d names bead %q, which is not a key of the plan: copy the key exactly", i+1, it.Bead))
		}
	}
	_, revise := r.Count()
	switch {
	case r.Outcome == domain.UXPlanRevise && revise == 0:
		errs = append(errs, errors.New("the outcome is revise but no item is a revise item: approve, or mark the item that blocks its bead revise"))
	case r.Outcome == domain.UXPlanApprove && revise > 0:
		verb := "are"
		if revise == 1 {
			verb = "is"
		}
		errs = append(errs, fmt.Errorf("the outcome is approve but %s %s revise: the outcome is revise when any item is",
			plural(revise, "item"), verb))
	case !r.Outcome.Valid():
		errs = append(errs, fmt.Errorf("the outcome %q is neither approve nor revise", r.Outcome))
	}
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrUXPlanReviewRejected, errors.Join(errs...))
}

// ParseUXPlanReviewOutput reads a `ux_plan_review` result out of an agent's
// output and checks it against the plan it reviewed. Every failure is a
// *structured.ParseError, so the firing is retried with the broken rules
// quoted back; a rule failure also wraps ErrUXPlanReviewRejected.
func ParseUXPlanReviewOutput(req UXPlanReviewRequest, output string) (domain.UXPlanReview, structured.Parsed, error) {
	review, parsed, err := ParseUXPlanReview(output)
	if err != nil {
		return review, parsed, err
	}
	if err := ValidateUXPlanReview(req.Plan, review); err != nil {
		return review, parsed, &structured.ParseError{
			Reason:   structured.ReasonSchema,
			Contract: domain.MessageUXPlanReview.String(),
			Detail:   "the review breaks a rule sc checks every plan review against",
			Problems: uxPlanReviewProblems(err),
			Cause:    err,
		}
	}
	return review, parsed, nil
}

// UXPlanReviewCheck is the review's check: a reply whose outcome does not
// match its items, or that names a bead the plan does not have, is retried
// with the reasons.
func UXPlanReviewCheck(req UXPlanReviewRequest) structured.ResultCheck {
	return func(_ structured.Parsed, output string) error {
		_, _, err := ParseUXPlanReviewOutput(req, output)
		return err
	}
}

// uxPlanReviewProblems renders a rejection as one line per broken rule.
func uxPlanReviewProblems(err error) []string {
	var out []string
	for _, line := range planProblems(err) {
		if line == ErrUXPlanReviewRejected.Error() {
			continue
		}
		out = append(out, line)
	}
	if len(out) == 0 {
		return []string{err.Error()}
	}
	return out
}

// WithUXPlanNotes returns plan with every note of r appended to the
// description of the bead it names, one line each, after a blank line. The
// plan passed in is not changed.
func WithUXPlanNotes(plan domain.Plan, r domain.UXPlanReview) domain.Plan {
	out := plan
	out.Beads = append([]domain.PlanBead(nil), plan.Beads...)
	for i, b := range out.Beads {
		var lines []string
		for _, it := range r.Items {
			if it.Bead == b.Key && it.Action == domain.UXPlanNote {
				lines = append(lines, UXPlanNotePrefix+oneLine(it.Instruction))
			}
		}
		if len(lines) == 0 {
			continue
		}
		desc := strings.TrimRight(b.Description, "\n")
		if desc != "" {
			desc += "\n\n"
		}
		out.Beads[i].Description = desc + strings.Join(lines, "\n")
	}
	return out
}

// VetoUXPlan is the steward's veto: it drops every bead named in a revise
// item of r and every bead that depends on one, directly or not, and
// returns the plan that is left and the beads dropped, in plan order. The
// plan passed in is not changed.
func VetoUXPlan(plan domain.Plan, r domain.UXPlanReview) (kept domain.Plan, dropped []domain.PlanBead) {
	gone := make(map[string]bool)
	for _, it := range r.ReviseItems() {
		gone[it.Bead] = true
	}
	for changed := true; changed; {
		changed = false
		for _, b := range plan.Beads {
			if gone[b.Key] {
				continue
			}
			for _, d := range b.Deps {
				if gone[d] {
					gone[b.Key], changed = true, true
					break
				}
			}
		}
	}
	kept = plan
	kept.Beads = nil
	for _, b := range plan.Beads {
		if gone[b.Key] {
			dropped = append(dropped, b)
			continue
		}
		kept.Beads = append(kept.Beads, b)
	}
	return kept, dropped
}
