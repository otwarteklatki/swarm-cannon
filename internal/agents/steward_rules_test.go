package agents_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/agents/prompt"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
)

// stewardGoldenDir holds the prompt goldens of the variants that carry the
// UX steward's placement rules. They are new files beside the existing
// goldens, which do not change: a prompt carries the section only when
// there are rules.
const stewardGoldenDir = "testdata/steward"

// stewardGolden compares got with testdata/steward/<name>.golden.md. Set
// UPDATE_GOLDEN=1 (make update-golden) to rewrite the file instead.
func stewardGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join(stewardGoldenDir, name+".golden.md")
	if os.Getenv("UPDATE_GOLDEN") != "" {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(got), 0o644)) //nolint:gosec // test fixture
		return
	}
	want, err := os.ReadFile(path) //nolint:gosec // a checked-in test fixture
	require.NoError(t, err, "missing golden %s; run `make update-golden`", path)
	require.Equal(t, string(want), got, "prompt differs from %s; run `make update-golden` if the change is intended", path)
}

// stewardPlacementRules is the set every golden variant carries.
func stewardPlacementRules() []domain.UXRule {
	return []domain.UXRule{
		{Surface: "Actions under a chat message", Rule: "At most four controls visible; tone rewrites go in Rewrite, checks in Check, the rest in More."},
		{Surface: "Object page header", Rule: "A title, one primary action and a compact toolbar; sharing and versions go in the side panel."},
	}
}

// stewardBodyBefore returns the prompt text before its output contract.
func stewardBodyBefore(t *testing.T, text string, contract domain.MessageType) string {
	t.Helper()
	marker := "## Output contract (" + contract.String() + ")"
	i := strings.Index(text, marker)
	require.GreaterOrEqual(t, i, 0, "prompt has no output contract section")
	return strings.TrimRight(text[:i], "\n") + "\n"
}

// TestStewardPlacementRulesPromptGoldens pins the section in the planning
// prompt, the three `ux` tester prompts and the steward's audit prompt.
// Each golden is its existing variant with the set added, so the only
// difference a reviewer reads is the section.
func TestStewardPlacementRulesPromptGoldens(t *testing.T) {
	t.Parallel()
	rules := stewardPlacementRules()

	t.Run("po-plan-autopilot", func(t *testing.T) {
		t.Parallel()
		req := poGoldenRequest(domain.RunModeAutopilot)
		req.PlacementRules = rules
		p, err := agents.PlanPrompt(req)
		require.NoError(t, err)
		body := poPlanBody(t, p)
		assert.Contains(t, body, "## "+agents.PlacementRulesTitle+"\n\n"+agents.PlacementRulesForPlan)

		// Without the set it is the existing golden, byte for byte.
		bare, err := agents.PlanPrompt(poGoldenRequest(domain.RunModeAutopilot))
		require.NoError(t, err)
		assert.NotContains(t, bare.Text, agents.PlacementRulesTitle)
		stewardGolden(t, "po-plan-autopilot-placement", body)
	})

	for _, mode := range agents.TesterModes() {
		t.Run("ux-"+mode.String(), func(t *testing.T) {
			t.Parallel()
			req := tsRequest(domain.LensUX, mode)
			req.PlacementRules = rules
			p, err := agents.BuildTesterPrompt(req)
			require.NoError(t, err)
			assert.True(t, p.Fits(), "prompt over budget: %d/%d tokens", p.Tokens, p.MaxTokens)
			text := tsWithoutContract(t, p.Text)
			assert.Contains(t, text, agents.PlacementRulesForUXTester)
			stewardGolden(t, "tester-ux-"+mode.String()+"-placement", text)
		})
	}

	t.Run("steward-audit", func(t *testing.T) {
		t.Parallel()
		req := agents.AuditRequest{
			Run: "20261116-120000-abcd", AgentID: "steward-audit-2", Audit: 2,
			Workdir: "/state/runs/20261116-120000-abcd/ux/audits/2/wt", Commit: "3f2c9a1b7d0e",
			Principles: []prompt.Doc{{Name: "principles.md", Content: "Prices are always visible next to what they buy."}},
			Flows: []prompt.Doc{{Name: "flows.md", Content: "1. Open the chat and act on the reply.\n" +
				"2. Open a table and read it full page."}},
			PlacementRules: rules,
			BaseURL:        "http://127.0.0.1:41234",
			Viewports:      []string{"1280x800", "390x844"},
			ShotsDir:       "/state/runs/20261116-120000-abcd/ux/audits/2/shots",
			MaxBeads:       3,
		}
		p, err := agents.AuditPrompt(req)
		require.NoError(t, err)
		body := stewardBodyBefore(t, p.Text, domain.MessageUXAudit)
		principles := strings.Index(body, "## This product's own principles")
		placement := strings.Index(body, "## "+agents.PlacementRulesTitle)
		require.Positive(t, principles)
		assert.Greater(t, placement, principles, "the repository's own principles, written by people, come first")
		stewardGolden(t, "steward-audit-placement", body)
	})
}
