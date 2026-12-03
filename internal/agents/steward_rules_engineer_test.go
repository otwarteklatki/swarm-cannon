package agents

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/domain"
)

// TestStewardPlacementRulesEngineerGoldens pins the section in the two
// engineer prompts that carry it, implementing and answering feedback, and
// checks that resolving a conflict does not: a rebase is no time to move
// controls. Each golden is its existing variant with the set added.
func TestStewardPlacementRulesEngineerGoldens(t *testing.T) {
	rules := []domain.UXRule{
		{Surface: "Actions under a chat message", Rule: "At most four controls visible; tone rewrites go in Rewrite, checks in Check, the rest in More."},
		{Surface: "Object page header", Rule: "A title, one primary action and a compact toolbar; sharing and versions go in the side panel."},
	}
	for mode, name := range map[EngineerMode]string{
		EngineerImplement:       "engineer-implement-placement",
		EngineerAddressFeedback: "engineer-address-feedback-placement",
	} {
		t.Run(name, func(t *testing.T) {
			req := engRequest(mode)
			req.PlacementRules = rules
			p, err := req.Prompt()
			require.NoError(t, err)
			assert.False(t, p.OverBudget)
			engRequireContract(t, p, mode)
			body := engBody(t, p, mode)
			assert.Contains(t, body, "## "+PlacementRulesTitle+"\n\n"+PlacementRulesForEngineer)

			path := filepath.Join("testdata", "steward", name+".golden.md")
			if os.Getenv("UPDATE_GOLDEN") != "" {
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(body), 0o644)) //nolint:gosec // test fixture
				return
			}
			want, err := os.ReadFile(path) //nolint:gosec // a checked-in test fixture
			require.NoError(t, err, "missing golden %s; run `make update-golden`", path)
			require.Equal(t, string(want), body, "prompt differs from %s; run `make update-golden` if the change is intended", path)
		})
	}

	t.Run("resolving a conflict carries none", func(t *testing.T) {
		req := engRequest(EngineerResolveConflict)
		req.PlacementRules = rules
		p, err := req.Prompt()
		require.NoError(t, err)
		assert.NotContains(t, p.Text, PlacementRulesTitle)
	})
}
