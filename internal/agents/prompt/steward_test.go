package prompt

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/events"
)

// TestStewardTemplateKeepsEveryPrinciple pins what the steward's base prompt
// must never lose when its wording is tightened: all thirteen principles in
// order, the depth rule, the two working rules and both calibration cases.
func TestStewardTemplateKeepsEveryPrinciple(t *testing.T) {
	t.Parallel()
	body, err := RoleTemplate(domain.RoleSteward)
	require.NoError(t, err)

	principles := []string{
		"1. **Purpose.**",
		"2. **Choice overload (Hick's law).**",
		"3. **Progressive disclosure.**",
		"4. **Hierarchy.**",
		"5. **Grouping (proximity, similarity, chunking).**",
		"6. **Placement by frequency and context.**",
		"7. **Content first.**",
		"8. **Consistency and recognition (Jakob's law).**",
		"9. **Conservation of complexity (Tesler's law).**",
		"10. **Minimalism (Nielsen's eighth heuristic).**",
		"11. **Targets and touch (Fitts's law).**",
		"12. **Accessibility.**",
		"13. **First use and empty states**",
	}
	at := -1
	for _, p := range principles {
		i := strings.Index(body, p)
		require.GreaterOrEqualf(t, i, 0, "the steward template lost %q", p)
		assert.Greaterf(t, i, at, "%q is out of order", p)
		at = i
	}
	assert.NotContains(t, body, "14. ", "a fourteenth principle needs a name in the audit schema too")

	flat := strings.Join(strings.Fields(body), " ")
	for _, keep := range []string{
		"You never remove what the product can do.",
		"**The depth rule.** Never propose removing a capability.",
		"in at most one more interaction (two for management actions)",
		"**Fix the pattern, not the instance.**",
		"Read the code that renders a surface before you propose anything",
		"**Propose the smallest change that fixes the load.**",
		"**Calibration case A: actions under a message.**",
		"12 text actions in two rows under each reply",
		"**Calibration case B: an object page buried by its chrome.**",
		"starts the table in the first viewport at full width",
		"Touch targets are at least 44 by 44 CSS pixels",
		"If a screen is fine, say so. Inventing work is a failure too.",
	} {
		assert.Containsf(t, flat, keep, "the steward template lost %q", keep)
	}
	assert.Equal(t, 2, strings.Count(flat, "Every action is still there."), "each calibration case ends on what was kept")

	// The base prompt is prose under the title: a heading of its own would
	// read as one of the builder's sections.
	for _, line := range strings.Split(body, "\n") {
		assert.Falsef(t, strings.HasPrefix(line, "#"), "the steward template has a heading: %q", line)
	}
}

// TestStewardPromptNamesTheRoleTaskAndPolicy builds the steward's prompt the
// way a firing will: the heading names the role and the task, and the
// assignment says what browse allows in the agent's own terms.
func TestStewardPromptNamesTheRoleTaskAndPolicy(t *testing.T) {
	t.Parallel()
	for task, wantTitle := range map[events.Task]string{
		events.TaskAudit:        "# UX steward — audit",
		events.TaskVisualReview: "# UX steward — visual review",
		events.TaskUXPlanReview: "# UX steward — ux plan review",
	} {
		req := Request{Role: domain.RoleSteward, Task: task, AgentID: "steward-1", RunID: "run-1", ToolPolicy: cartridge.ToolBrowse}
		p, err := Build(req)
		require.NoError(t, err, task)
		assert.True(t, strings.HasPrefix(p.Text, wantTitle+"\n\nYou are the UX steward of this run."), "%s:\n%.200s", task, p.Text)
		assert.Contains(t, p.Text, "- Role: steward\n")
		assert.Contains(t, p.Text, "- Task: "+task.String()+"\n")
		assert.Contains(t, p.Text, "- Tool policy: browse — you may read and search files, and you have a browser that can open the app being served for you and nothing else.")
		assert.Contains(t, p.Text, "you cannot run commands")
		assert.True(t, p.Fits(), task)
	}

	// Every policy has a line, so no firing is told nothing about its tools.
	for _, policy := range cartridge.ToolPolicies() {
		assert.NotEmpty(t, policyLines[policy], policy)
		assert.True(t, strings.HasPrefix(policyLines[policy], policy.String()+" — "), policy)
	}
	for _, r := range domain.Roles() {
		assert.NotEmpty(t, roleTitles[r], r)
	}
}
