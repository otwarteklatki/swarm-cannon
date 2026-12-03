package agents

import (
	"context"
	"errors"
	"fmt"
	"os"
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

// This file is the UX steward's audit as an agent firing: what it is given,
// what it is told to do, and the checks sc runs on its reply before it acts
// on any of it. The steward looks at the running product in a browser
// (tool policy browse); sc serves the product, and never trusts the report.

const (
	// DefaultMaxBeadsPerAudit is the cap on the beads one audit may
	// propose when the request names none (`steward.max_beads_per_audit`).
	DefaultMaxBeadsPerAudit = 3
	// MaxAuditScreenshots is how many screenshots an audit is told it may
	// take.
	MaxAuditScreenshots = 40
)

// The two acceptance criteria sc appends to every bead an audit files. The
// first holds the engineer to the depth rule; the second is what lets the
// steward look at the change afterwards.
const (
	AuditCriterionPreserves = "Every capability listed under Preserves is still reachable as described, " +
		"and its existing tests still pass with selectors updated, none deleted or skipped."
	AuditCriterionDemo = "The implementation report includes a visual demo showing the surface " +
		"before and after any menu is opened."
)

var (
	// ErrInvalidAuditRequest is wrapped by every AuditRequest.Validate
	// failure: the firing was refused before anything started.
	ErrInvalidAuditRequest = errors.New("agents: invalid audit request")
	// ErrAuditRejected is wrapped when a schema-valid audit breaks one of
	// the rules sc checks it against (ValidateAudit). Nothing of a rejected
	// audit is acted on.
	ErrAuditRejected = errors.New("agents: audit rejected")
)

// AuditRequest is everything one audit firing is built from.
type AuditRequest struct {
	// Run is the run the audit belongs to; an on-demand audit names its
	// own. Required.
	Run domain.RunID
	// AgentID identifies the firing ("steward-audit-3").
	AgentID domain.AgentID
	// Audit is the audit's number in its run; zero for an on-demand one.
	Audit int
	// Repo is the scan of the copy being audited.
	Repo prompt.RepoContext
	// Workdir is that copy: a detached worktree of the default branch,
	// which the app is being served from. Required, absolute.
	Workdir string
	// Commit is the commit it is checked out at.
	Commit string
	// Rules and Vibes are the run's constraint and style documents.
	Rules []prompt.Doc
	Vibes []prompt.Doc
	// Principles are the repository's own UX principles, after the
	// built-in ones; Flows describe sign-in and the journeys to walk. At
	// least one flows document is required.
	Principles []prompt.Doc
	Flows      []prompt.Doc
	// PlacementRules are the rules in force now, read for this firing. The
	// audit returns the complete replacement set.
	PlacementRules []domain.UXRule
	// Filter is the run's secrets filter. The audit's own rules are
	// cleaned with it before their bounds are checked
	// ([CleanPlacementRules]); nil means the built-in patterns.
	Filter *SecretFilter
	// ClosedSince are the titles of the beads closed since the last audit.
	ClosedSince []string
	// OpenBeads are the beads the audit must not duplicate.
	OpenBeads []domain.Bead
	// Previous is a summary of the previous audit's findings; empty when
	// there was none.
	Previous string
	// BaseURL is where the app answers: http://127.0.0.1:<port>. Required.
	BaseURL string
	// Viewports are the sizes to look at every screen in, WIDTHxHEIGHT.
	// At least one.
	Viewports []string
	// ShotsDir is where the browser saves screenshots. Required, absolute.
	ShotsDir string
	// MaxBeads caps the beads the audit may propose; zero means
	// DefaultMaxBeadsPerAudit.
	MaxBeads int
	// Since is when the firing started. A screenshot whose file is older
	// was not taken by this audit. Zero skips the check.
	Since time.Time
	// BrowserCommand starts the browser server (`steward.browser_command`),
	// and BrowserConfigDir is where the adapter may write the file that
	// hands it to the CLI. Both required.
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

// BeadLimit is the cap on proposed beads.
func (r AuditRequest) BeadLimit() int {
	if r.MaxBeads > 0 {
		return r.MaxBeads
	}
	return DefaultMaxBeadsPerAudit
}

// Validate reports the first problem with the request. Errors wrap
// ErrInvalidAuditRequest.
func (r AuditRequest) Validate() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w: %s", ErrInvalidAuditRequest, fmt.Sprintf(format, a...))
	}
	switch {
	case strings.TrimSpace(string(r.Run)) == "":
		return bad("empty run id")
	case strings.TrimSpace(r.Workdir) == "" || !filepath.IsAbs(r.Workdir):
		return bad("the audited copy %q is not an absolute directory", r.Workdir)
	case strings.TrimSpace(r.ShotsDir) == "" || !filepath.IsAbs(r.ShotsDir):
		return bad("the screenshot directory %q is not an absolute directory", r.ShotsDir)
	case strings.TrimSpace(r.BaseURL) == "":
		return bad("no base URL: the app is not being served")
	case len(r.Viewports) == 0:
		return bad("no viewport to look at the app in")
	case len(r.Flows) == 0:
		return bad("no flows document: the audit has no journey to walk")
	case r.MaxBeads < 0:
		return bad("max beads per audit %d is negative", r.MaxBeads)
	}
	return nil
}

// UseShim puts the read-only bd shim in front of the environment the firing
// hands the cartridge (D-21). The steward's shell is the read-only
// allow-list, and that list lets it run `bd`: the shim is what makes every
// write refuse.
func (r *AuditRequest) UseShim(s beads.Shim) {
	if r.Env == nil {
		r.Env = make(map[string]string, 1)
	}
	s.Apply(r.Env)
}

// AuditPrompt assembles the audit prompt: the steward's template and
// principles, the rules and vibes, the repository, the open beads, and the
// audit's own sections, ending with the `ux_audit` output contract.
func AuditPrompt(req AuditRequest) (prompt.Prompt, error) {
	if err := req.Validate(); err != nil {
		return prompt.Prompt{}, err
	}
	contract, err := ContractFor(domain.MessageUXAudit)
	if err != nil {
		return prompt.Prompt{}, err
	}
	policy, err := Policy(domain.RoleSteward, events.TaskAudit)
	if err != nil {
		return prompt.Prompt{}, err
	}
	return prompt.Build(prompt.Request{
		Role:       domain.RoleSteward,
		Task:       events.TaskAudit,
		AgentID:    req.AgentID,
		RunID:      req.Run,
		ToolPolicy: policy,
		Objective: "Walk this product the way a first-time user would, in the browser you have been given, " +
			"and report what you find: which screens are overloaded, why, and the smallest changes that fix the load. " +
			"You change nothing yourself.",
		Rules:        req.Rules,
		Vibes:        req.Vibes,
		Repo:         req.Repo,
		OpenBeads:    req.OpenBeads,
		Instructions: auditInstructions(req),
		Contract:     contract,
		Budget:       req.Budget,
	})
}

// AuditRunSpec builds the cartridge invocation of an audit firing and
// returns the prompt it was built from. The spec runs under browse, with
// the one browser the steward is given: held to BaseURL, saving into
// ShotsDir.
func AuditRunSpec(req AuditRequest) (cartridge.RunSpec, prompt.Prompt, error) {
	p, err := AuditPrompt(req)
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
			events.TaskAudit, 0),
		Browser: &cartridge.Browser{
			Command:       append([]string(nil), req.BrowserCommand...),
			Origin:        req.BaseURL,
			ScreenshotDir: req.ShotsDir,
			Viewports:     append([]string(nil), req.Viewports...),
			ConfigDir:     req.BrowserConfigDir,
		},
	}
	if err := ApplyPolicy(&spec, domain.RoleSteward, events.TaskAudit); err != nil {
		return cartridge.RunSpec{}, p, err
	}
	if err := spec.Validate(); err != nil {
		return cartridge.RunSpec{}, p, err
	}
	if p.OverBudget {
		return spec, p, promptBudgetError("audit", p)
	}
	return spec, p, nil
}

// auditInstructions are the audit's own sections of the prompt.
func auditInstructions(req AuditRequest) []prompt.Section {
	out := []prompt.Section{
		{Title: "The app", Body: auditApp(req)},
		{Title: "What to do", Body: auditWhatToDo(req)},
		{Title: "What to propose", Body: auditWhatToPropose(req)},
	}
	out = append(out, prompt.Section{Title: "Flows to walk", Body: auditDocs(req.Flows)})
	if len(req.Principles) > 0 {
		out = append(out, prompt.Section{
			Title: "This product's own principles",
			Body: "These come after the principles above and are specific to this product. " +
				"Where one is stricter, it wins.\n\n" + auditDocs(req.Principles),
		})
	}
	// The repository's principles were written by people; the placement
	// rules by an earlier audit. The people's come first.
	out = withPlacementRules(out, req.PlacementRules, PlacementRulesForAudit)
	if since := auditSince(req); since != "" {
		out = append(out, prompt.Section{Title: "Since the last audit", Body: since})
	}
	return out
}

// auditApp says where the app is and how to photograph it.
func auditApp(req AuditRequest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The product is running at %s", req.BaseURL)
	if req.Commit != "" {
		fmt.Fprintf(&b, ", served from your working directory, which is commit %s of the default branch", req.Commit)
	}
	b.WriteString(". It was started for this audit with its own demo data and is stopped when you finish, " +
		"so nothing you do in it reaches a real user. Your browser can reach that address and no other: " +
		"a link or a redirect to anywhere else fails, and that is not a finding.\n\n")
	fmt.Fprintf(&b, "Look at every screen at each of these viewport sizes: %s. Resize the browser to switch.\n\n",
		strings.Join(req.Viewports, ", "))
	b.WriteString("Name every screenshot `<two-digit step>-<screen id>-<viewport>.png`, for example `03-chat-reply-" +
		req.Viewports[0] + ".png`: the step counts your screenshots from 01, the screen id is the `id` you give " +
		"that screen in your report (lower-case words joined by hyphens), and the viewport is the size the browser " +
		"had. Give the screenshot tool that file name and nothing else; the file is saved where sc can check it. " +
		"sc checks that every screenshot your report names exists, and that there is at least one for each viewport.")
	return b.String()
}

// auditWhatToDo is the method, step by step.
func auditWhatToDo(req AuditRequest) string {
	return strings.Join([]string{
		"1. Walk every journey in the flows below at every viewport, as someone using the product for the first time.",
		"2. At each step take an accessibility snapshot, and take a screenshot where a person would pause. " +
			"Count controls from the snapshot, not from the picture. Take at most " +
			fmt.Sprint(MaxAuditScreenshots) + " screenshots in all.",
		"3. For each screen, state its purpose in one sentence, count the actions visible before any menu is opened, " +
			"and assess it as `clear`, `busy` or `overloaded`.",
		"4. Read the code that renders any surface you mean to change, and say in the bead whether its controls " +
			"come from one place or are duplicated.",
		"5. Propose at most " + plural(req.BeadLimit(), "bead") + ", most valuable first, each obeying the depth rule. " +
			"Propose none if nothing is overloaded.",
		"6. Return the complete replacement set of placement rules: for each surface you looked at, where new " +
			"controls go and what stays visible.",
		"",
		"If the product opens a confirmation dialog (\"Delete this?\", \"Leave without saving?\"), dismiss it, " +
			"unless the flow you are walking says to accept it: the demo data has to last the whole audit.",
		"",
		"If a navigation fails straight after one that was refused, try it once more before you report the screen " +
			"as unreachable. If a journey cannot be walked at all, say so in the summary rather than guessing " +
			"what its screens look like.",
	}, "\n")
}

// auditWhatToPropose is the shape of a bead and of the rules.
func auditWhatToPropose(req AuditRequest) string {
	return strings.Join([]string{
		"Each bead is one change an engineer can make and a reviewer can check. It needs:",
		"",
		"- `findings`: the ids of the findings it answers. A bead that answers no finding is not proposed.",
		"- `preserves`: every capability the change moves, with where it is now and where it will be after. " +
			"This list is how the depth rule is enforced: the engineer must keep each one reachable as you describe, " +
			"and nothing may be missing from it. Never propose removing a capability.",
		"- `acceptance`: what a reviewer checks, one criterion per entry, each something that can be seen in the " +
			"running product or in its tests.",
		"- `description`: what to change, and the files that render the surface.",
		"",
		"Do not repeat a bead that is already open (they are listed below). " +
			"An audit that proposes more than " + plural(req.BeadLimit(), "bead") + " is rejected whole, not trimmed, " +
			"so choose.",
		"",
		"`rules` replaces every placement rule in force. Carry forward the ones that still hold, reword the ones " +
			"that do not, and add one for each surface you looked at. A rule names a surface and says where a new " +
			"control goes on it and what stays visible, in a sentence an engineer adding a feature can follow.",
	}, "\n")
}

// auditDocs renders documents one after another under their names.
func auditDocs(docs []prompt.Doc) string {
	var b strings.Builder
	for i, d := range docs {
		if i > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "### %s\n\n%s", d.Name, strings.TrimSpace(d.Content))
	}
	return b.String()
}

// auditSince says what changed since the last audit and what that audit
// found; empty for a first audit with nothing closed.
func auditSince(req AuditRequest) string {
	var parts []string
	if prev := strings.TrimSpace(req.Previous); prev != "" {
		parts = append(parts, "The previous audit found:\n\n"+prev)
	}
	if len(req.ClosedSince) > 0 {
		var b strings.Builder
		b.WriteString("Work that has shipped since then, and may have changed what you see:\n")
		for _, t := range req.ClosedSince {
			b.WriteString("\n- " + strings.TrimSpace(t))
		}
		parts = append(parts, b.String())
	}
	return strings.Join(parts, "\n\n")
}

// ParseAuditOutput reads a `ux_audit` result out of an agent's output and
// checks it against the rules the schema cannot express (ValidateAudit).
// Every failure is a *structured.ParseError, so the firing is retried with
// the broken rules quoted back; a rule failure also wraps ErrAuditRejected.
func ParseAuditOutput(req AuditRequest, output string) (domain.UXAudit, structured.Parsed, error) {
	audit, parsed, err := ParseUXAudit(output)
	if err != nil {
		return audit, parsed, err
	}
	if err := ValidateAudit(req, audit); err != nil {
		return audit, parsed, &structured.ParseError{
			Reason:   structured.ReasonSchema,
			Contract: domain.MessageUXAudit.String(),
			Detail:   "the audit breaks a rule sc checks every audit against",
			Problems: auditProblems(err),
			Cause:    err,
		}
	}
	return audit, parsed, nil
}

// AuditCheck is the steward's audit check: it runs ParseAuditOutput, so an
// audit that names a screenshot it did not take, skips a viewport, cites an
// unknown screen or finding, proposes too many beads or repeats an open one
// is retried with the reasons.
func AuditCheck(req AuditRequest) structured.ResultCheck {
	return func(_ structured.Parsed, output string) error {
		_, _, err := ParseAuditOutput(req, output)
		return err
	}
}

// auditProblems renders a rejection as one line per broken rule.
func auditProblems(err error) []string {
	var out []string
	for _, line := range planProblems(err) {
		if line == ErrAuditRejected.Error() {
			continue
		}
		out = append(out, line)
	}
	if len(out) == 0 {
		return []string{err.Error()}
	}
	return out
}

// ValidateAudit checks a schema-valid audit against everything sc refuses
// to take on trust:
//
//   - every screen and finding has its own id, a finding names a screen of
//     the audit, and a bead names findings of the audit;
//   - there are no more beads than the cap;
//   - the beads pass the checks a product owner's plan gets
//     (domain.Plan.Validate, no repeated title, no duplicate of an open
//     bead);
//   - every screenshot the audit names is a file in the shots directory
//     that is not empty and not older than the firing;
//   - there is a screenshot for each configured viewport;
//   - its placement rules, cleaned the way they would be stored
//     ([CleanPlacementRules] with req.Filter), keep the bounds
//     ([PlacementRulesProblems]).
//
// Errors wrap ErrAuditRejected.
func ValidateAudit(req AuditRequest, a domain.UXAudit) error {
	var errs []error
	screens := make(map[string]bool, len(a.Screens))
	for _, s := range a.Screens {
		if screens[s.ID] {
			errs = append(errs, fmt.Errorf("two screens are called %q; every screen needs its own id", s.ID))
		}
		screens[s.ID] = true
	}
	findings := make(map[string]bool, len(a.Findings))
	for _, f := range a.Findings {
		if findings[f.ID] {
			errs = append(errs, fmt.Errorf("two findings are called %q; every finding needs its own id", f.ID))
		}
		findings[f.ID] = true
		if !screens[f.Screen] {
			errs = append(errs, fmt.Errorf("finding %s names screen %q, which is not in screens", f.ID, f.Screen))
		}
	}
	if limit := req.BeadLimit(); len(a.Beads) > limit {
		errs = append(errs, fmt.Errorf("the audit proposes %s, the limit is %d: keep the most valuable",
			plural(len(a.Beads), "bead"), limit))
	}
	for _, b := range a.Beads {
		for _, id := range b.Findings {
			if !findings[id] {
				errs = append(errs, fmt.Errorf("bead %q names finding %q, which is not in findings", b.Key, id))
			}
		}
	}
	plan := AuditPlan(a)
	if err := ValidatePlan(PlanRequest{
		Mode: domain.RunModeAutopilot, OpenBeads: req.OpenBeads, MaxBeads: max(len(plan.Beads), 1),
	}, plan); err != nil {
		errs = append(errs, err)
	}
	errs = append(errs, auditScreenshotProblems(req, a)...)
	errs = append(errs, PlacementRulesProblems(CleanPlacementRules(req.Filter, a.Rules))...)
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrAuditRejected, errors.Join(errs...))
}

// auditScreenshotProblems checks the files behind the names: sc saved them
// itself, through the browser, so a name with no file behind it is a
// screenshot the steward did not take.
func auditScreenshotProblems(req AuditRequest, a domain.UXAudit) []error {
	var errs []error
	since := req.Since.Truncate(time.Second)
	good := make(map[string]bool)
	for _, name := range a.ScreenshotNames() {
		if name != filepath.Base(name) {
			errs = append(errs, fmt.Errorf("screenshot %q is not a plain file name", name))
			continue
		}
		info, err := os.Stat(filepath.Join(req.ShotsDir, name))
		switch {
		case err != nil || !info.Mode().IsRegular():
			errs = append(errs, fmt.Errorf("screenshot %s was never saved: take it with the screenshot tool under exactly that name, or do not name it", name))
		case info.Size() == 0:
			errs = append(errs, fmt.Errorf("screenshot %s is an empty file: take it again", name))
		case !req.Since.IsZero() && info.ModTime().Before(since):
			errs = append(errs, fmt.Errorf("screenshot %s is older than this audit: take it again", name))
		default:
			good[name] = true
		}
	}
	for _, v := range req.Viewports {
		covered := false
		for name := range good {
			if strings.HasSuffix(name, "-"+v+".png") {
				covered = true
				break
			}
		}
		if !covered {
			errs = append(errs, fmt.Errorf("there is no screenshot at viewport %s: every configured viewport needs at least one, named <step>-<screen id>-%s.png", v, v))
		}
	}
	return errs
}

// AuditPlan is the audit's beads as a plan, the form every check and
// beads.ApplyPlan take. Each bead's description gains the capabilities it
// must preserve and the evidence of the findings it answers, and its
// acceptance criteria gain the two sc holds every steward bead to.
func AuditPlan(a domain.UXAudit) domain.Plan {
	plan := domain.Plan{Brief: a.Summary, Beads: make([]domain.PlanBead, 0, len(a.Beads))}
	for _, b := range a.Beads {
		criteria := append(append([]string(nil), b.Acceptance...), AuditCriterionPreserves, AuditCriterionDemo)
		plan.Beads = append(plan.Beads, domain.PlanBead{
			Key:         b.Key,
			Title:       b.Title,
			Description: auditBeadDescription(a, b),
			Acceptance:  domain.AcceptanceText(criteria),
			Type:        b.Type,
			Priority:    b.Priority,
			Size:        b.Size,
			Deps:        append([]string(nil), b.Deps...),
		})
	}
	return plan
}

// auditBeadDescription is what the engineer reads: the steward's own
// description, then what must stay reachable, then why.
func auditBeadDescription(a domain.UXAudit, b domain.UXAuditBead) string {
	var out strings.Builder
	if d := strings.TrimSpace(b.Description); d != "" {
		out.WriteString(d + "\n\n")
	}
	out.WriteString("Preserves (nothing here may be removed, and each must stay reachable as described):\n")
	for _, p := range b.Preserves {
		fmt.Fprintf(&out, "\n- %s. Now: %s. After: %s.", auditClause(p.Capability), auditClause(p.Now), auditClause(p.After))
	}
	var cited []domain.UXFinding
	for _, id := range b.Findings {
		if f, ok := a.Finding(id); ok {
			cited = append(cited, f)
		}
	}
	if len(cited) > 0 {
		out.WriteString("\n\nFound by the UX audit:\n")
		for _, f := range cited {
			where := f.Screen
			if s, ok := a.Screen(f.Screen); ok && strings.TrimSpace(s.Title) != "" {
				where = strings.TrimSpace(s.Title) + " (" + s.URL + ")"
			}
			fmt.Fprintf(&out, "\n- %s, %s, %s, on %s: %s", f.ID, f.Severity, f.Principle, where, strings.TrimSpace(f.Evidence))
		}
	}
	return out.String()
}

// auditClause trims a phrase for use inside a sentence that supplies its
// own full stop.
func auditClause(s string) string {
	return strings.TrimRight(strings.TrimSpace(s), ".")
}

// AuditBeadsRequest is the beads request that files an audit's beads: under
// the run's epic, with the steward's origin label and the audit's number
// in every bead's metadata.
func AuditBeadsRequest(req AuditRequest, a domain.UXAudit, epic domain.BeadID) beads.PlanRequest {
	plan := AuditPlan(a)
	return beads.PlanRequest{
		Run:             req.Run,
		Plan:            plan,
		Epic:            epic,
		EpicDescription: plan.Brief,
		Roles:           []domain.Role{domain.RoleSteward},
		Metadata:        map[string]any{beads.MetaAudit: req.Audit},
		CommitMessage: fmt.Sprintf("sc(steward): audit %d files %s for run %s",
			req.Audit, plural(len(plan.Beads), "bead"), req.Run),
	}
}

// CreateAuditBeads files the beads of an audit through beads.ApplyPlan. It
// validates the audit again, so one that reached this point by another
// route is still checked. An audit that proposes nothing creates nothing
// and returns ErrEmptyPlan: every screen being fine is a real answer.
func CreateAuditBeads(ctx context.Context, ap PlanApplier, req AuditRequest, a domain.UXAudit, epic domain.BeadID) (beads.PlanResult, error) {
	if ap == nil {
		return beads.PlanResult{}, fmt.Errorf("%w: nil plan applier", ErrInvalidAuditRequest)
	}
	if err := ValidateAudit(req, a); err != nil {
		return beads.PlanResult{}, err
	}
	if len(a.Beads) == 0 {
		return beads.PlanResult{}, fmt.Errorf("%w (audit %d of run %s)", ErrEmptyPlan, req.Audit, req.Run)
	}
	res, err := ap.ApplyPlan(ctx, AuditBeadsRequest(req, a, epic), false)
	if err != nil {
		return res, fmt.Errorf("agents: filing the beads of audit %d for run %s: %w", req.Audit, req.Run, err)
	}
	return res, nil
}
