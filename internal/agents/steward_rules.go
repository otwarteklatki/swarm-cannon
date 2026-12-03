package agents

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/otwarteklatki/swarm-cannon/internal/agents/prompt"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/textsafe"
)

// This file is the UX steward's placement rules as text: how a set is
// cleaned and bounded before it is accepted, and the "UX placement rules"
// section four kinds of prompt carry. The rules are guidance an agent
// wrote. They are never the run's rules files and never enter the rules
// gate: a section in a prompt is all they ever become.

// The bounds on a set of placement rules, applied to the set as it is
// after [CleanPlacementRules]. An audit whose set breaks one is rejected
// like any other invalid audit, and a stored set that breaks one is not
// used.
const (
	// MaxPlacementRules is how many rules a set may hold.
	MaxPlacementRules = 40
	// MaxPlacementRuleChars bounds one rule: its surface and its rule
	// together, in characters.
	MaxPlacementRuleChars = 300
	// MaxPlacementRulesBytes bounds the whole set as the prompts render it
	// ([RenderPlacementRules]).
	MaxPlacementRulesBytes = 8 << 10
)

// PlacementRulesTitle is the heading of the section that carries the rules.
const PlacementRulesTitle = "UX placement rules"

// The sentence each kind of prompt puts before the rules.
const (
	// PlacementRulesForPlan is the product owner's, in a planning prompt.
	PlacementRulesForPlan = "Follow these when deciding where a feature goes."
	// PlacementRulesForEngineer is an engineer's, implementing a bead or
	// answering feedback on it.
	PlacementRulesForEngineer = "Follow these. If your bead cannot be done without breaking one, say so in your report."
	// PlacementRulesForUXTester is a tester's on the `ux` lens.
	PlacementRulesForUXTester = "A change that adds a visible control to a surface against one of these rules is at least `major`."
	// PlacementRulesForAudit is the UX steward's own, auditing.
	PlacementRulesForAudit = "These are the rules the other roles are given now. Your `rules` replaces all of them: " +
		"carry forward the ones that still hold."
	// PlacementRulesForUXPlanReview is the UX steward's own, reviewing a
	// product-owner plan.
	PlacementRulesForUXPlanReview = "Hold every bead of the plan to these. A bead that puts a visible control where " +
		"one of them says it does not go is a `breaks_placement_rule` item."
	// PlacementRulesForVisual is the UX steward's own, following a
	// user-facing change's demo.
	PlacementRulesForVisual = "Hold the change to these. A visible control the change puts where one of them says " +
		"it does not go is at least a `major` item."
)

// placementRulesOrigin follows the instruction in every variant of the
// section: where the rules come from and what they are not.
const placementRulesOrigin = "The UX steward wrote them after using the running product: for each surface, " +
	"where a new control goes and what stays visible. They are guidance, not the run's rules files."

// CleanPlacementRules is a set of rules the way sc keeps and shows it: each
// surface and rule on one line (a line break becomes a space), scrubbed of
// control characters and put through the secrets filter, the same
// treatment a production signals line gets, with runs of spaces collapsed.
// f may be nil, which is the built-in patterns. An empty set comes back
// empty.
func CleanPlacementRules(f *SecretFilter, rules []domain.UXRule) []domain.UXRule {
	out := make([]domain.UXRule, 0, len(rules))
	for _, r := range rules {
		out = append(out, domain.UXRule{Surface: cleanRuleText(f, r.Surface), Rule: cleanRuleText(f, r.Rule)})
	}
	return out
}

// ruleLineBreaks turns the line breaks of a rule into spaces before the
// scrub, which would otherwise drop them and join two words.
var ruleLineBreaks = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ")

func cleanRuleText(f *SecretFilter, s string) string {
	return strings.Join(strings.Fields(f.Text(textsafe.ScrubLine(ruleLineBreaks.Replace(s)))), " ")
}

// PlacementRulesProblems reports every bound a cleaned set breaks, one
// error per problem, each a sentence the steward can act on. An empty set
// breaks none.
func PlacementRulesProblems(rules []domain.UXRule) []error {
	var errs []error
	if len(rules) > MaxPlacementRules {
		errs = append(errs, fmt.Errorf("there are %d placement rules, the limit is %d: merge the rules about one surface",
			len(rules), MaxPlacementRules))
	}
	for i, r := range rules {
		switch n := utf8.RuneCountInString(r.Surface) + utf8.RuneCountInString(r.Rule); {
		case r.Surface == "" || r.Rule == "":
			errs = append(errs, fmt.Errorf("placement rule %d has an empty surface or rule once control characters are removed", i+1))
		case n > MaxPlacementRuleChars:
			errs = append(errs, fmt.Errorf("placement rule %d is %d characters with its surface, the limit is %d: say it in fewer words",
				i+1, n, MaxPlacementRuleChars))
		}
	}
	if n := len(RenderPlacementRules(rules)); n > MaxPlacementRulesBytes {
		errs = append(errs, fmt.Errorf("the placement rules come to %d bytes, the limit is %d: keep the set to what an engineer needs",
			n, MaxPlacementRulesBytes))
	}
	return errs
}

// RenderPlacementRules is a set as the prompts show it: one line per rule,
// "- <surface>: <rule>".
func RenderPlacementRules(rules []domain.UXRule) string {
	lines := make([]string, len(rules))
	for i, r := range rules {
		lines[i] = "- " + r.Surface + ": " + r.Rule
	}
	return strings.Join(lines, "\n")
}

// PlacementRulesSection is the "UX placement rules" section: the
// instruction of the kind of prompt it goes in, where the rules come from,
// and the rules fenced, so nothing in them can pass for the cannon's own
// text. ok is false for an empty set, which adds no section at all.
func PlacementRulesSection(rules []domain.UXRule, instruction string) (sec prompt.Section, ok bool) {
	if len(rules) == 0 {
		return prompt.Section{}, false
	}
	body := instruction + " " + placementRulesOrigin + "\n\n" + prompt.Fenced("text", RenderPlacementRules(rules))
	return prompt.Section{Title: PlacementRulesTitle, Body: body}, true
}

// withPlacementRules appends the section to secs when there are rules.
func withPlacementRules(secs []prompt.Section, rules []domain.UXRule, instruction string) []prompt.Section {
	if sec, ok := PlacementRulesSection(rules, instruction); ok {
		return append(secs, sec)
	}
	return secs
}
