package agents

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/agents/prompt"
)

// TestStewardVisualEngineerGoldens pins the "Demo environment" section in
// the two engineer prompts that carry it when the UX steward reviews
// user-facing changes visually, and checks that resolving a conflict does
// not, and that with the visual review off the prompt is the existing one,
// byte for byte. Each golden is its existing variant with the section
// added.
func TestStewardVisualEngineerGoldens(t *testing.T) {
	flows := []prompt.Doc{{Name: "flows.md", Content: "1. Open /stats and read the summary row.\n" +
		"2. Sign in as demo@example.com to export."}}
	for mode, name := range map[EngineerMode]string{
		EngineerImplement:       "engineer-implement-demo",
		EngineerAddressFeedback: "engineer-address-feedback-demo",
	} {
		t.Run(name, func(t *testing.T) {
			req := engRequest(mode)
			req.DemoFlows = flows
			p, err := req.Prompt()
			require.NoError(t, err)
			assert.False(t, p.OverBudget)
			engRequireContract(t, p, mode)
			body := engBody(t, p, mode)
			assert.Contains(t, body, "## "+DemoEnvironmentTitle+"\n\n")
			assert.Contains(t, body, "Sign in as demo@example.com to export.")
			assert.Contains(t, body, "You do not need a browser")

			bare, err := engRequest(mode).Prompt()
			require.NoError(t, err)
			assert.NotContains(t, bare.Text, DemoEnvironmentTitle)
			i := strings.Index(p.Text, "\n## "+DemoEnvironmentTitle+"\n")
			require.Positive(t, i)
			j := strings.Index(p.Text[i+1:], "\n## ")
			require.Positive(t, j)
			assert.Equal(t, bare.Text, p.Text[:i]+p.Text[i+1+j:], "the section is the only difference")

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
		req.DemoFlows = flows
		p, err := req.Prompt()
		require.NoError(t, err)
		assert.NotContains(t, p.Text, DemoEnvironmentTitle)
	})
}
