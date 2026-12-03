package agents

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/otwarteklatki/swarm-cannon/internal/agents/prompt"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/structured"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/events"
	"github.com/otwarteklatki/swarm-cannon/internal/gitx"
)

// This file is the UX steward's visual review of a user-facing change: the
// engineer's side of it (the "Demo environment" section that asks for a
// visual demo) and the steward's (a firing in a browser, held to the app sc
// serves from the bead's own worktree, answering with an ordinary
// `verdict` on the visual lens). sc decides which beads are user-facing,
// serves the app and records the verdict; the steward is asked, never
// trusted: its verdict is checked like a tester's, and every screenshot it
// names must be a file it really saved.

// DemoEnvironmentTitle is the heading of the engineer's section about the
// visual demo.
const DemoEnvironmentTitle = "Demo environment"

// The instruction each engineer mode puts at the top of its "Demo
// environment" section.
const (
	// DemoInstructionImplement is the engineer's, implementing a bead.
	DemoInstructionImplement = "The UX steward looks at every change a user can see in a running copy of the " +
		"product, served from your worktree with its own seeded demo data, and follows your steps to find it. " +
		"If your change is visible to users, make it showable in that demo environment (extend the repository's " +
		"seeded demo data when the feature needs state to be seen) and list the steps in `demo`: for each, the " +
		"page to `open` (a path such as `/settings`), what to `do` there if anything, and what to `look_for`. " +
		"Show the screen before and after any menu is opened. You do not need a browser: write the steps, " +
		"sc and the steward do the rest. If nothing you changed is visible, leave `demo` out."
	// DemoInstructionAddressFeedback is the engineer's, answering feedback.
	DemoInstructionAddressFeedback = "The UX steward looks at every change a user can see in a running copy of " +
		"the product, served from your worktree with its own seeded demo data, and follows the steps of your " +
		"visual demo to find it. If your change is visible to users, keep it showable in that demo environment " +
		"(extend the repository's seeded demo data when the feature needs state to be seen). When this round " +
		"changes how to see it, or you were asked for demo steps, put the whole demo as it now stands in `demo` " +
		"next to `responses`: for each step, the page to `open` (a path such as `/settings`), what to `do` there " +
		"if anything, and what to `look_for`. It replaces the demo you gave before. You do not need a browser."
)

// withDemoEnvironment appends the "Demo environment" section when the run
// reviews user-facing changes visually (flows is not empty); otherwise it
// returns secs unchanged, so a run without the steward's visual review
// builds exactly the prompt it always did.
func withDemoEnvironment(secs []prompt.Section, flows []prompt.Doc, instruction string) []prompt.Section {
	if len(flows) == 0 {
		return secs
	}
	body := instruction + "\n\nThe journeys through the product, as the repository describes them " +
		"(sign-in, the demo data, the screens):\n\n" + auditDocs(flows)
	return append(secs, prompt.Section{Title: DemoEnvironmentTitle, Body: body})
}

var (
	// ErrInvalidVisualRequest is wrapped by every VisualRequest.Validate
	// failure: the firing was refused before anything started.
	ErrInvalidVisualRequest = errors.New("agents: invalid visual review request")
	// ErrVisualScreenshots is wrapped when a visual verdict names no
	// screenshot, or one that is not a file the steward saved in this
	// firing.
	ErrVisualScreenshots = errors.New("agents: visual review screenshots")
)

// VisualRequest is one firing of the UX steward's visual review of a
// user-facing bead: a review, a re-review, or the evaluation of the
// engineer's pushback on the steward's own items, each with the app served
// from the bead's worktree.
type VisualRequest struct {
	// Mode is what the firing does, in the testers' terms.
	Mode TesterMode
	// Run and AgentID identify the firing ("steward-visual-sc-1a2-r2").
	Run     domain.RunID
	AgentID domain.AgentID
	// Round is the review round, 1-based.
	Round int
	// Bead is the bead under review, with its worktree (the steward's
	// working directory, and what the app is served from) and branch.
	Bead prompt.BeadContext
	// Repo is the repository context.
	Repo prompt.RepoContext
	// Brief is the human's -m text, when the run has one.
	Brief string
	// Rules and Vibes are the run's constraint and style documents.
	Rules []prompt.Doc
	Vibes []prompt.Doc
	// Principles are the repository's own UX principles; Flows describe
	// sign-in and the journeys through the product.
	Principles []prompt.Doc
	Flows      []prompt.Doc
	// PlacementRules are the UX placement rules in force, read for this
	// firing; empty adds no section.
	PlacementRules []domain.UXRule
	// History is the feedback loop so far, oldest round first.
	History []prompt.Round
	// Report is the engineer's latest implementation report.
	Report *domain.ImplReport
	// Demo is the demo in force: the steps the steward follows. Required.
	Demo *domain.Demo
	// Diff is the change set the testers review; ignored when evaluating
	// pushback.
	Diff *gitx.Diff
	// Items and Responses are what a re-review carries forward and a
	// pushback evaluation judges, as for a tester.
	Items     []domain.FeedbackItem
	Responses []domain.Response
	// Notes are extra lines from the orchestrator.
	Notes []string
	// BaseURL is where the app answers: http://127.0.0.1:<port>. Required.
	BaseURL string
	// Viewports are the sizes to follow the demo at, WIDTHxHEIGHT. At least
	// one.
	Viewports []string
	// ShotsDir is where the browser saves screenshots. Required, absolute.
	ShotsDir string
	// Since is when the firing started; a screenshot whose file is older was
	// not taken by it. Zero skips that check.
	Since time.Time
	// BrowserCommand starts the browser server; BrowserConfigDir is where
	// the adapter may write the file that hands it to the CLI. Both required.
	BrowserCommand   []string
	BrowserConfigDir string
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
// ErrInvalidVisualRequest.
func (r VisualRequest) Validate() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w: %s", ErrInvalidVisualRequest, fmt.Sprintf(format, a...))
	}
	switch {
	case !r.Mode.Valid():
		return bad("mode %q (want one of %s)", string(r.Mode), joinTesterModes())
	case r.Bead.Bead.ID == "":
		return bad("no bead")
	case r.Round < 1:
		return bad("round %d; rounds are 1-based", r.Round)
	case strings.TrimSpace(r.Bead.Worktree) == "" || !filepath.IsAbs(r.Bead.Worktree):
		return bad("the bead's worktree %q is not an absolute directory", r.Bead.Worktree)
	case strings.TrimSpace(r.ShotsDir) == "" || !filepath.IsAbs(r.ShotsDir):
		return bad("the screenshot directory %q is not an absolute directory", r.ShotsDir)
	case strings.TrimSpace(r.BaseURL) == "":
		return bad("no base URL: the app is not being served")
	case len(r.Viewports) == 0:
		return bad("no viewport to follow the demo at")
	case r.Demo.Empty():
		return bad("no demo steps to follow")
	}
	switch r.Mode {
	case TesterModeReReview:
		if len(r.Items) == 0 {
			return bad("a re-review needs the items raised before")
		}
	case TesterModeEvaluatePushback:
		if len(TesterPushbackItems(r.Items, r.Responses)) == 0 {
			return bad("a pushback evaluation needs at least one pushback or wontfix response")
		}
	}
	return nil
}

// verdictView is the request as the tester verdict rules see it: the same
// mode, round, items and answers, on the visual lens.
func (r VisualRequest) verdictView() TesterRequest {
	return TesterRequest{
		Mode: r.Mode, Lens: domain.LensVisual, RunID: r.Run, AgentID: r.AgentID,
		Workdir: r.Bead.Worktree, Round: r.Round, Bead: r.Bead, Diff: r.Diff,
		Items: r.Items, Responses: r.Responses,
	}
}

// Agent describes the firing for labels and events.
func (r VisualRequest) Agent() domain.Agent {
	return domain.Agent{
		ID: r.AgentID, Role: domain.RoleSteward, Lens: domain.LensVisual, Model: r.Model, Bead: r.Bead.Bead.ID,
	}
}

// VisualPrompt assembles the visual review prompt: the steward's template
// and principles with the visual lens, the rules and vibes, the repository
// and the bead, the round history, the app and the demo, the engineer's
// report and the change set, the items under judgement, the method, the
// flows, the product's own principles and the placement rules, ending with
// the `verdict` contract.
func VisualPrompt(r VisualRequest) (prompt.Prompt, error) {
	if err := r.Validate(); err != nil {
		return prompt.Prompt{}, err
	}
	view := r.verdictView()
	steps := testerDiffLadder(view)
	for i, keep := range steps {
		p, err := buildVisualPrompt(r, keep)
		if err != nil {
			return prompt.Prompt{}, err
		}
		if p.Fits() || i == len(steps)-1 {
			if note := testerDiffTruncation(r.Diff, keep); note != "" && r.Mode != TesterModeEvaluatePushback {
				p.Truncations = append(p.Truncations, note)
			}
			return p, nil
		}
	}
	return prompt.Prompt{}, errors.New("agents: visual review diff ladder is empty")
}

// buildVisualPrompt assembles one candidate prompt, keeping at most keep
// characters of the unified diff.
func buildVisualPrompt(r VisualRequest, keep int) (prompt.Prompt, error) {
	policy, err := Policy(domain.RoleSteward, events.TaskVisualReview)
	if err != nil {
		return prompt.Prompt{}, err
	}
	contract, err := ContractFor(domain.MessageVerdict)
	if err != nil {
		return prompt.Prompt{}, err
	}
	bead := r.Bead
	if bead.Round == 0 {
		bead.Round = r.Round
	}
	return prompt.Build(prompt.Request{
		Role:         domain.RoleSteward,
		Lens:         domain.LensVisual,
		Task:         events.TaskVisualReview,
		AgentID:      r.AgentID,
		RunID:        r.Run,
		ToolPolicy:   policy,
		Objective:    visualObjective(r),
		Brief:        r.Brief,
		Rules:        r.Rules,
		Vibes:        r.Vibes,
		Repo:         r.Repo,
		Bead:         &bead,
		History:      r.History,
		Instructions: visualSections(r, keep),
		Contract:     contract,
		Budget:       r.Budget,
	})
}

// visualObjective is the assignment's opening line for the mode.
func visualObjective(r VisualRequest) string {
	round := strconv.Itoa(r.Round)
	switch r.Mode {
	case TesterModeReReview:
		return "Look again at round " + round + " of this user-facing change in the running app: follow the demo, " +
			"check what the engineer did about the items you raised, and give one updated verdict."
	case TesterModeEvaluatePushback:
		return "The engineer pushed back on items you raised in round " + round + ". Look at the running app again, " +
			"judge each argument against what you see, and give one verdict that accepts or holds every one of them."
	default:
		return "Follow the engineer's demo of round " + round + " of this user-facing change in the running app, " +
			"at every viewport, and give one verdict on the change and on the screen it sits on."
	}
}

// visualSections are the firing's own sections of the prompt.
func visualSections(r VisualRequest, keep int) []prompt.Section {
	var out []prompt.Section
	if body := renderTesterNotes(r.Notes); body != "" {
		out = append(out, prompt.Section{Title: "Notes from the orchestrator", Body: body})
	}
	out = append(out,
		prompt.Section{Title: "The app", Body: visualApp(r)},
		prompt.Section{Title: "The demo", Body: visualDemo(r.Demo)},
	)
	if r.Report != nil {
		out = append(out, prompt.Section{Title: "The engineer's report for this round", Body: renderTesterReport(*r.Report)})
	}
	if r.Mode != TesterModeEvaluatePushback {
		out = append(out, prompt.Section{Title: "The change under review", Body: renderTesterDiff(r.Diff, keep)})
	}
	if len(r.Items) > 0 {
		out = append(out, prompt.Section{Title: testerItemsTitle(r.Mode), Body: renderTesterItems(r.Items, r.Responses)})
	}
	out = append(out, prompt.Section{Title: "What to do now", Body: visualInstructions(r)})
	if len(r.Flows) > 0 {
		out = append(out, prompt.Section{
			Title: "Flows",
			Body:  "How to sign in and what the demo data holds, as the repository describes it.\n\n" + auditDocs(r.Flows),
		})
	}
	if len(r.Principles) > 0 {
		out = append(out, prompt.Section{
			Title: "This product's own principles",
			Body: "These come after the principles above and are specific to this product. " +
				"Where one is stricter, it wins.\n\n" + auditDocs(r.Principles),
		})
	}
	return withPlacementRules(out, r.PlacementRules, PlacementRulesForVisual)
}

// visualApp says where the app is and how to photograph it.
func visualApp(r VisualRequest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The product is running at %s, served from this bead's worktree (your working directory) "+
		"with its own seeded demo data, and it is stopped when you finish, so nothing you do in it reaches a real user. "+
		"Your browser can reach that address and no other: a link or a redirect to anywhere else fails, "+
		"and that is not a finding.\n\n", r.BaseURL)
	fmt.Fprintf(&b, "Follow the demo at each of these viewport sizes: %s. Resize the browser to switch.\n\n",
		strings.Join(r.Viewports, ", "))
	b.WriteString("Name every screenshot `<two-digit step>-<viewport>.png`, for example `01-" + r.Viewports[0] +
		".png` for the first demo step at that size; a second picture of one step adds a word, `01-menu-" +
		r.Viewports[0] + ".png`. Give the screenshot tool that file name and nothing else; the file is saved where sc " +
		"can check it. List every screenshot you took in `screenshots`: sc checks that each one exists and was taken " +
		"in this review")
	if r.Mode != TesterModeEvaluatePushback {
		b.WriteString(", and that there is at least one for each viewport")
	}
	b.WriteString(".")
	return b.String()
}

// visualDemo renders the demo in force.
func visualDemo(d *domain.Demo) string {
	return "The engineer wrote these steps. Each `open` is a path on the app above.\n\n" + d.Markdown()
}

// visualInstructions is the method, then the mode's own rules.
func visualInstructions(r VisualRequest) string {
	idHint := fmt.Sprintf("`visual-r%d-1`, `visual-r%d-2`, …", r.Round, r.Round)
	look := []string{
		"Follow every demo step, in order, at every viewport. At each step take an accessibility snapshot " +
			"and count the controls from it, and take a screenshot.",
		"If the steps do not lead to the change — a page that is not there, a control the step names that you cannot " +
			"find, nothing to see where it says to look — that is a `changes` item: say which step failed and what you saw.",
		"Check the change against the bead's acceptance criteria and against its Preserves list when it has one: " +
			"an unmet criterion, or a capability that is no longer reachable as described, is at least `major`.",
		"Hold it to the depth rule and to the placement rules: nothing a person could do before may be gone, or more " +
			"than one interaction further away (two for management actions).",
		"Then look at the whole screen the change sits on. Each addition was reasonable alone: did this one push the " +
			"surface over? Name the principle you rely on in the item's `detail`, with the step and the viewport.",
		"Judge this change and the screen it sits on, not the rest of the product: overload this change did not cause " +
			"belongs to an audit, not to this verdict.",
		"If the product opens a confirmation dialog, dismiss it unless the demo says to accept it. If a navigation " +
			"fails straight after one that was refused, try it once more before you call a step broken.",
		"You must not edit a single file: you look, sc and the engineer change things.",
	}
	var lines []string
	switch r.Mode {
	case TesterModeReReview:
		lines = append(look,
			"Carry every item listed above into your `items` list with its **original id**, `severity` and `category`, "+
				"unchanged, and set its `status`: `resolved` when what you see is fixed, `accepted` when you accept the "+
				"engineer's pushback, `held` when the pushback does not hold (say why in `detail`), `open` when it is still wrong.",
			"New problems this round get new ids ("+idHint+") and status `open`.",
			"Set `outcome` to `changes` while any item is `open` or `held`, and to `approve` only when none is.",
		)
	case TesterModeEvaluatePushback:
		lines = []string{
			"Look at the running app again before you judge: follow the demo to each item's screen and see whether " +
				"the engineer's argument holds there.",
			"Set the item's `status` to `accepted` when the reasoning is sound — say so in `detail` — and to `held` " +
				"when it is not, with the reason. That reason is what the product owner reads when it arbitrates, so make it specific.",
			"Answer every item listed above, with its **original id** and its original `severity` and `category`. " +
				"Do not raise new items in this mode and do not renumber anything.",
			"Set `outcome` to `changes` while any item is `held` or `open`, and to `approve` when every one is `accepted`.",
			"If the product opens a confirmation dialog, dismiss it unless the demo says to accept it.",
			"You must not edit a single file.",
		}
	default:
		lines = append(look,
			"Give each item a stable id of the form `visual-r<round>-<n>` ("+idHint+"), a severity, a title and enough "+
				"`detail` for the engineer to act without asking you a question, and a `suggestion` when you know the fix.",
			"Leave every item's `status` as `open`: this is the first look at this round.",
			"Set `outcome` to `changes` when you raised anything that must be addressed, and to `approve` when the change "+
				"is right and the screen it sits on is no heavier than it needs to be. Do not raise items just to look thorough.",
		)
	}
	lines = append(lines, "List every screenshot you took in `screenshots`, by file name.")
	var b strings.Builder
	for _, l := range lines {
		b.WriteString("- " + l + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// VisualRunSpec builds the cartridge invocation of a visual review firing
// and returns the prompt it was built from. The spec runs under browse in
// the bead's worktree, with the one browser the steward is given: held to
// BaseURL, saving into ShotsDir.
func VisualRunSpec(r VisualRequest) (cartridge.RunSpec, prompt.Prompt, error) {
	if r.AgentID == "" {
		return cartridge.RunSpec{}, prompt.Prompt{}, fmt.Errorf("%w: no agent id", ErrInvalidVisualRequest)
	}
	p, err := VisualPrompt(r)
	if err != nil {
		return cartridge.RunSpec{}, prompt.Prompt{}, err
	}
	spec := cartridge.RunSpec{
		Prompt:     p.Text,
		Workdir:    r.Bead.Worktree,
		Model:      r.Model,
		MaxTurns:   r.MaxTurns,
		Timeout:    r.Timeout,
		Env:        cloneEngineerEnv(r.Env),
		InheritEnv: append([]string(nil), r.InheritEnv...),
		Labels:     cartridge.LabelsFor(r.Run, r.Agent(), events.TaskVisualReview, r.Round),
		Browser: &cartridge.Browser{
			Command:       append([]string(nil), r.BrowserCommand...),
			Origin:        r.BaseURL,
			ScreenshotDir: r.ShotsDir,
			Viewports:     append([]string(nil), r.Viewports...),
			ConfigDir:     r.BrowserConfigDir,
		},
	}
	if err := ApplyPolicy(&spec, domain.RoleSteward, events.TaskVisualReview); err != nil {
		return cartridge.RunSpec{}, p, err
	}
	if err := spec.Validate(); err != nil {
		return cartridge.RunSpec{}, p, err
	}
	if p.OverBudget {
		return spec, p, promptBudgetError("visual review", p)
	}
	return spec, p, nil
}

// ParseVisualVerdict reads the steward's `verdict` out of its output, fills
// in the lens, the round and the default item statuses, and checks it the
// way a tester's verdict of the same mode is checked, plus the screenshots:
// at least one, each a plain file name in ShotsDir that is not empty and
// not older than the firing, and, outside a pushback evaluation, at least
// one for each viewport. Every failure is a *structured.ParseError, so the
// firing is retried with the reasons.
func ParseVisualVerdict(r VisualRequest, output string) (domain.Verdict, structured.Parsed, error) {
	v, p, err := ParseVerdict(output)
	if err != nil {
		return v, p, err
	}
	view := r.verdictView()
	v = NormaliseTesterVerdict(view, v)
	if err := ValidateTesterVerdict(view, v); err != nil {
		return v, p, err
	}
	if errs := VisualScreenshotProblems(r, v); len(errs) > 0 {
		problems := make([]string, len(errs))
		for i, e := range errs {
			problems[i] = e.Error()
		}
		return v, p, &structured.ParseError{
			Reason:   structured.ReasonSchema,
			Contract: domain.MessageVerdict.String(),
			Detail:   "the visual review's screenshots are not the ones sc can find",
			Problems: problems,
			Cause:    fmt.Errorf("%w: %w", ErrVisualScreenshots, errors.Join(errs...)),
		}
	}
	return v, p, nil
}

// VisualCheck is the visual review's result check: [ParseVisualVerdict].
func VisualCheck(r VisualRequest) structured.ResultCheck {
	return func(_ structured.Parsed, output string) error {
		_, _, err := ParseVisualVerdict(r, output)
		return err
	}
}

// VisualScreenshotProblems checks the files behind the screenshot names of
// a visual verdict; nil means every rule holds.
func VisualScreenshotProblems(r VisualRequest, v domain.Verdict) []error {
	if len(v.Screenshots) == 0 {
		return []error{errors.New("the verdict names no screenshot: take one at each demo step and list them in `screenshots`")}
	}
	var errs []error
	since := r.Since.Truncate(time.Second)
	good := make(map[string]bool, len(v.Screenshots))
	for _, name := range v.Screenshots {
		if name != filepath.Base(name) || name == "." || name == ".." {
			errs = append(errs, fmt.Errorf("screenshot %q is not a plain file name", name))
			continue
		}
		info, err := os.Stat(filepath.Join(r.ShotsDir, name))
		switch {
		case err != nil || !info.Mode().IsRegular():
			errs = append(errs, fmt.Errorf("screenshot %s was never saved: take it with the screenshot tool under exactly that name, or do not name it", name))
		case info.Size() == 0:
			errs = append(errs, fmt.Errorf("screenshot %s is an empty file: take it again", name))
		case !r.Since.IsZero() && info.ModTime().Before(since):
			errs = append(errs, fmt.Errorf("screenshot %s is older than this review: take it again", name))
		default:
			good[name] = true
		}
	}
	if r.Mode == TesterModeEvaluatePushback {
		return errs
	}
	for _, vp := range r.Viewports {
		covered := false
		for name := range good {
			if strings.HasSuffix(name, "-"+vp+".png") {
				covered = true
				break
			}
		}
		if !covered {
			errs = append(errs, fmt.Errorf("there is no screenshot at viewport %s: follow the demo at every viewport, naming each shot <step>-%s.png", vp, vp))
		}
	}
	return errs
}
