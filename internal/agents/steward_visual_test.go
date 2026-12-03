package agents_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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

// vsShots are the screenshots a visual verdict in these tests names.
var vsShots = []string{"01-1280x800.png", "01-390x844.png"}

// vsDemo is the engineer's demo the steward follows.
func vsDemo() *domain.Demo {
	return &domain.Demo{
		Steps: []domain.DemoStep{
			{Open: "/stats", LookFor: "The median beside the mean, in the same row."},
			{Open: "/stats", Do: "Open the More menu above the table.", LookFor: "Export and Copy for Sheets, each once."},
		},
		Notes: "No sign-in: the seeded data set is three samples.",
	}
}

// vsItems are the steward's own items of round 1.
func vsItems() []domain.FeedbackItem {
	return []domain.FeedbackItem{{
		ID: "visual-r1-1", Severity: domain.SeverityMajor, Title: "The median pushes the table below the first viewport",
		Detail: "Step 1 at 390x844: the summary row wraps to three lines (content_first).", Status: domain.ItemOpen,
	}}
}

// vsRequest is a complete visual review request for mode; shots is the
// screenshot directory.
func vsRequest(mode agents.TesterMode, shots string) agents.VisualRequest {
	r := agents.VisualRequest{
		Mode:    mode,
		Run:     "20260902-101500-1a2b",
		AgentID: "steward-visual-sc-7a1-r1",
		Round:   1,
		Bead:    tsBead(),
		Repo:    tsRepo(),
		Rules:   tsRules(),
		Vibes:   tsVibes(),
		Principles: []prompt.Doc{{Name: "principles.md",
			Content: "Numbers a person compares sit side by side, never in a menu."}},
		Flows: []prompt.Doc{{Name: "flows.md",
			Content: "1. Open /stats and read the summary row.\n2. Export the table."}},
		Report:           tsReport(),
		Demo:             vsDemo(),
		Diff:             tsDiff(),
		BaseURL:          "http://127.0.0.1:41234",
		Viewports:        []string{"1280x800", "390x844"},
		ShotsDir:         shots,
		BrowserCommand:   []string{"npx", "-y", "@playwright/mcp@0.0.84"},
		BrowserConfigDir: filepath.Dir(shots),
	}
	switch mode {
	case agents.TesterModeReReview:
		r.AgentID, r.Round = "steward-visual-sc-7a1-r2", 2
		r.Items = vsItems()
		r.Responses = []domain.Response{{ItemID: "visual-r1-1", Action: domain.ActionFixed, Rationale: "The row is one line now."}}
	case agents.TesterModeEvaluatePushback:
		r.AgentID, r.Round = "steward-visual-sc-7a1-r2-pushback", 2
		r.Items = vsItems()
		r.Responses = []domain.Response{{ItemID: "visual-r1-1", Action: domain.ActionPushback,
			Rationale: "The median belongs beside the mean; the table still starts in the first viewport at 1280x800."}}
		r.Diff, r.Report = nil, nil
	}
	return r
}

// vsOutput wraps a verdict as an agent's reply.
func vsOutput(t *testing.T, v domain.Verdict) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return "I followed the demo at both sizes.\n\n```" + structured.Fence + "\n" + string(b) + "\n```\n"
}

// vsSave writes the named screenshots into dir.
func vsSave(t *testing.T, dir string, names ...string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	for _, n := range names {
		require.NoError(t, os.WriteFile(filepath.Join(dir, n), []byte("\x89PNG\r\n\x1a\n"), 0o600))
	}
}

// TestStewardVisualPromptGoldens pins the steward's three visual review
// prompts, one per mode, and the things every one of them carries.
func TestStewardVisualPromptGoldens(t *testing.T) {
	t.Parallel()
	for _, mode := range agents.TesterModes() {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			req := vsRequest(mode, "/state/runs/r1/ux/visual/sc-7a1/r1/shots")
			req.PlacementRules = stewardPlacementRules()
			p, err := agents.VisualPrompt(req)
			require.NoError(t, err)
			assert.True(t, p.Fits(), "prompt over budget: %d/%d tokens", p.Tokens, p.MaxTokens)
			assert.Equal(t, domain.RoleSteward, p.Role)
			assert.Equal(t, domain.LensVisual, p.Lens)
			assert.Equal(t, events.TaskVisualReview, p.Task)
			body := stewardBodyBefore(t, p.Text, domain.MessageVerdict)
			assert.Contains(t, body, "The UX steward", "the steward's own template")
			assert.Contains(t, body, "Your lens here is **visual**")
			assert.Contains(t, body, "## The demo\n")
			assert.Contains(t, body, "2. Open `/stats`. Open the More menu above the table.\n   Look for: Export and Copy for Sheets, each once.")
			assert.Contains(t, body, "## "+agents.PlacementRulesTitle+"\n\n"+agents.PlacementRulesForVisual)
			assert.Contains(t, body, "List every screenshot you took in `screenshots`")
			if mode == agents.TesterModeEvaluatePushback {
				assert.NotContains(t, body, "## The change under review")
			} else {
				assert.Contains(t, body, "## The change under review")
				assert.Contains(t, body, "If the steps do not lead to the change")
				assert.Contains(t, body, "did this one push the surface over?")
			}
			stewardGolden(t, "steward-visual_review-"+mode.String(), body)
		})
	}
}

// TestStewardVisualRunSpec: the firing runs under browse in the bead's
// worktree, with the one browser held to the served app.
func TestStewardVisualRunSpec(t *testing.T) {
	t.Parallel()
	shots := filepath.Join(t.TempDir(), "r1", "shots")
	req := vsRequest(agents.TesterModeReview, shots)
	spec, _, err := agents.VisualRunSpec(req)
	require.NoError(t, err)
	assert.Equal(t, cartridge.ToolBrowse, spec.ToolPolicy)
	assert.Equal(t, req.Bead.Worktree, spec.Workdir)
	require.NotNil(t, spec.Browser)
	assert.Equal(t, req.BaseURL, spec.Browser.Origin)
	assert.Equal(t, shots, spec.Browser.ScreenshotDir)
	assert.Equal(t, req.Viewports, spec.Browser.Viewports)
	assert.Equal(t, "steward", spec.Labels.Get(cartridge.LabelRole))
	assert.Equal(t, events.TaskVisualReview.String(), spec.Labels.Get(cartridge.LabelTask))
}

// TestStewardVisualVerdictChecks: a visual verdict is held to the tester
// rules of its mode and to the screenshots: at least one, each a plain file
// the steward saved in this firing, and one at each viewport.
func TestStewardVisualVerdictChecks(t *testing.T) {
	t.Parallel()
	approve := domain.Verdict{Outcome: domain.VerdictApprove, Summary: "the median sits beside the mean",
		Screenshots: append([]string(nil), vsShots...)}

	t.Run("a good verdict", func(t *testing.T) {
		t.Parallel()
		shots := filepath.Join(t.TempDir(), "shots")
		vsSave(t, shots, vsShots...)
		req := vsRequest(agents.TesterModeReview, shots)
		req.Since = time.Now().Add(-time.Minute)
		v, _, err := agents.ParseVisualVerdict(req, vsOutput(t, approve))
		require.NoError(t, err)
		assert.Equal(t, domain.LensVisual, v.Lens, "the lens is filled in")
		assert.Equal(t, 1, v.Round)
		assert.Equal(t, vsShots, v.Screenshots)
		require.NoError(t, agents.VisualCheck(req)(structured.Parsed{}, vsOutput(t, approve)))
	})

	for _, tc := range []struct {
		name  string
		mode  agents.TesterMode
		saved []string
		old   bool
		edit  func(v *domain.Verdict)
		want  string
	}{
		{name: "no screenshot named", saved: vsShots, edit: func(v *domain.Verdict) { v.Screenshots = nil },
			want: "the verdict names no screenshot"},
		{name: "a screenshot never saved", saved: vsShots[:1], want: "screenshot 01-390x844.png was never saved"},
		{name: "a screenshot from before the firing", saved: vsShots, old: true, want: "is older than this review"},
		{name: "a viewport with no screenshot", saved: []string{"01-1280x800.png", "02-1280x800.png"},
			edit: func(v *domain.Verdict) { v.Screenshots = []string{"01-1280x800.png", "02-1280x800.png"} },
			want: "there is no screenshot at viewport 390x844"},
		{name: "another lens", saved: vsShots, edit: func(v *domain.Verdict) { v.Lens = domain.LensUX },
			want: `you are the "visual" tester`},
		{name: "an approval with an open item", saved: vsShots, edit: func(v *domain.Verdict) {
			v.Items = []domain.FeedbackItem{{ID: "visual-r1-1", Severity: domain.SeverityMajor, Title: "x", Status: domain.ItemOpen}}
		}, want: "the outcome is approve but 1 item(s) are still open"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mode := tc.mode
			if mode == "" {
				mode = agents.TesterModeReview
			}
			shots := filepath.Join(t.TempDir(), "shots")
			vsSave(t, shots, tc.saved...)
			req := vsRequest(mode, shots)
			req.Since = time.Now().Add(-time.Minute)
			if tc.old {
				req.Since = time.Now().Add(time.Hour)
			}
			v := approve
			v.Screenshots = append([]string(nil), approve.Screenshots...)
			if tc.edit != nil {
				tc.edit(&v)
			}
			_, _, err := agents.ParseVisualVerdict(req, vsOutput(t, v))
			require.Error(t, err)
			var pe *structured.ParseError
			require.True(t, errors.As(err, &pe), "a retryable parse error, got %T: %v", err, err)
			assert.Contains(t, strings.Join(pe.Problems, "\n"), tc.want)
		})
	}

	t.Run("a pushback evaluation needs a screenshot but not every viewport", func(t *testing.T) {
		t.Parallel()
		shots := filepath.Join(t.TempDir(), "shots")
		vsSave(t, shots, "01-390x844.png")
		req := vsRequest(agents.TesterModeEvaluatePushback, shots)
		held := vsItems()[0]
		held.Status, held.Detail = domain.ItemHeld, "At 390x844 the table still starts below the fold."
		v := domain.Verdict{Outcome: domain.VerdictChanges, Items: []domain.FeedbackItem{held},
			Screenshots: []string{"01-390x844.png"}}
		_, _, err := agents.ParseVisualVerdict(req, vsOutput(t, v))
		require.NoError(t, err)
		v.Screenshots = nil
		_, _, err = agents.ParseVisualVerdict(req, vsOutput(t, v))
		require.Error(t, err)
	})

	t.Run("a screenshot named by a path is refused by the schema", func(t *testing.T) {
		t.Parallel()
		shots := filepath.Join(t.TempDir(), "shots")
		vsSave(t, shots, vsShots...)
		v := approve
		v.Screenshots = []string{"../" + vsShots[0]}
		_, _, err := agents.ParseVisualVerdict(vsRequest(agents.TesterModeReview, shots), vsOutput(t, v))
		require.ErrorIs(t, err, structured.ErrSchema)
	})
}

// TestStewardVisualRequestValidate: sc never fires a visual review it
// could not have served or that has nothing to follow.
func TestStewardVisualRequestValidate(t *testing.T) {
	t.Parallel()
	good := vsRequest(agents.TesterModeReview, "/state/runs/r1/ux/visual/sc-7a1/r1/shots")
	require.NoError(t, good.Validate())
	for name, edit := range map[string]func(r *agents.VisualRequest){
		"no demo":              func(r *agents.VisualRequest) { r.Demo = nil },
		"a demo with no steps": func(r *agents.VisualRequest) { r.Demo = &domain.Demo{Notes: "look around"} },
		"no base URL":          func(r *agents.VisualRequest) { r.BaseURL = "" },
		"no viewport":          func(r *agents.VisualRequest) { r.Viewports = nil },
		"relative shots":       func(r *agents.VisualRequest) { r.ShotsDir = "shots" },
		"no worktree":          func(r *agents.VisualRequest) { r.Bead.Worktree = "" },
		"round zero":           func(r *agents.VisualRequest) { r.Round = 0 },
		"re-review, no items":  func(r *agents.VisualRequest) { r.Mode, r.Items = agents.TesterModeReReview, nil },
	} {
		r := good
		edit(&r)
		assert.ErrorIs(t, r.Validate(), agents.ErrInvalidVisualRequest, name)
	}
	// A tester is never given the visual lens.
	tr := tsRequest(domain.LensUX, agents.TesterModeReview)
	tr.Lens = domain.LensVisual
	assert.ErrorIs(t, tr.Validate(), domain.ErrUnknownValue)
}

// TestStewardDemoSchemas: the demo an engineer gives travels in its report
// or beside its answers, and is read back from either.
func TestStewardDemoSchemas(t *testing.T) {
	t.Parallel()
	rep := domain.ImplReport{Summary: "added the median", Demo: vsDemo()}
	raw, err := json.Marshal(rep)
	require.NoError(t, err)
	got, err := agents.DecodeJSON(domain.MessageImplReport, raw)
	require.NoError(t, err)
	assert.Equal(t, rep, got)

	set := agents.ResponseSet{
		Responses: []domain.Response{{ItemID: "visual-r1-demo", Action: domain.ActionFixed, Rationale: "steps below"}},
		Demo:      vsDemo(),
	}
	raw, err = json.Marshal(set)
	require.NoError(t, err)
	decoded, err := agents.DecodeJSON(domain.MessageResponse, raw)
	require.NoError(t, err)
	assert.Equal(t, set.Responses, decoded, "the decoded payload is still the list")
	assert.Equal(t, vsDemo(), agents.ResponseDemo(raw))
	assert.Nil(t, agents.ResponseDemo(json.RawMessage(`{"responses":[]}`)))

	tooMany := &domain.Demo{}
	for range domain.MaxDemoSteps + 1 {
		tooMany.Steps = append(tooMany.Steps, domain.DemoStep{Open: "/", LookFor: "it"})
	}
	raw, err = json.Marshal(domain.ImplReport{Summary: "x", Demo: tooMany})
	require.NoError(t, err)
	assert.ErrorIs(t, agents.ValidateJSON(domain.MessageImplReport, raw), structured.ErrSchema)
}
