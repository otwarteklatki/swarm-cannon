package agents_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/agents/prompt"
	"github.com/otwarteklatki/swarm-cannon/internal/beads"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/mock"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/structured"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
)

// stewardViewports are the two sizes the audit tests look at the app in.
var stewardViewports = []string{"1280x800", "390x844"}

// stewardAudit is an audit sc accepts: two screens photographed at both
// viewports, two findings, two beads that cite them.
func stewardAudit() domain.UXAudit {
	return domain.UXAudit{
		Commit:  "3f2c9a1b7d0e",
		Summary: "Walked the two journeys at both viewports. The chat reply is overloaded.",
		Screens: []domain.UXScreen{
			{
				ID: "chat-reply", Title: "Chat", Flow: "Act on a reply", URL: "/chat.html",
				Purpose: "Read the reply and act on it.", VisibleActions: 14, Assessment: domain.UXOverloaded,
				Screenshots: []string{"01-chat-reply-1280x800.png", "02-chat-reply-390x844.png"},
			},
			{
				ID: "settings", Title: "Settings", Flow: "Change a setting", URL: "/clear.html",
				Purpose: "Change one setting.", VisibleActions: 1, Assessment: domain.UXClear,
				Screenshots: []string{"03-settings-1280x800.png"},
			},
		},
		Findings: []domain.UXFinding{
			{
				ID: "F1", Screen: "chat-reply", Principle: domain.UXPrincipleChoiceOverload, Severity: domain.UXMajor,
				Evidence:    "12 text actions in two rows under every reply.",
				Screenshots: []string{"01-chat-reply-1280x800.png"},
			},
			{
				ID: "F2", Screen: "chat-reply", Principle: domain.UXPrincipleTargets, Severity: domain.UXMinor,
				Evidence:    "The action row wraps to three lines at 390 px.",
				Screenshots: []string{"02-chat-reply-390x844.png"},
			},
		},
		Beads: []domain.UXAuditBead{
			{
				Key: "reply-menus", Title: "Group the actions under a reply into three menus",
				Description: "The actions come from one component, the .actions block of chat.html.",
				Acceptance:  []string{"A reply shows at most four controls before a menu is opened"},
				Type:        domain.BeadTypeTask, Priority: 1, Size: domain.SizeM,
				Findings: []string{"F1"},
				Preserves: []domain.UXPreserve{
					{Capability: "Translate a reply", Now: "a link under every reply", After: "in the More menu under every reply"},
				},
			},
			{
				Key: "reply-row", Title: "Keep the reply actions on one line on a phone",
				Acceptance: []string{"The row fits one line at 390 px."},
				Priority:   domain.PriorityDefault, Deps: []string{"reply-menus"},
				Findings: []string{"F2"},
				Preserves: []domain.UXPreserve{
					{Capability: "Copy a reply", Now: "the first link under a reply", After: "the first control under a reply"},
				},
			},
		},
		Rules: []domain.UXRule{{Surface: "Actions under a chat message", Rule: "At most four controls visible."}},
	}
}

// stewardRequest is an audit request whose shots directory holds every
// screenshot stewardAudit names, taken after the firing started.
func stewardRequest(t *testing.T) agents.AuditRequest {
	t.Helper()
	shots := t.TempDir()
	req := agents.AuditRequest{
		Run: "20261116-120000-abcd", AgentID: "steward-audit-1", Audit: 1,
		Workdir: t.TempDir(), Commit: "3f2c9a1b7d0e",
		Flows:     []prompt.Doc{{Name: "flows.md", Content: "1. Open the chat and act on the reply."}},
		BaseURL:   "http://127.0.0.1:41234",
		Viewports: stewardViewports,
		ShotsDir:  shots, MaxBeads: 3,
		Since:            time.Now().Add(-time.Minute),
		BrowserCommand:   []string{"npx", "-y", "@playwright/mcp@0.0.84"},
		BrowserConfigDir: t.TempDir(),
	}
	for _, name := range stewardAudit().ScreenshotNames() {
		require.NoError(t, os.WriteFile(filepath.Join(shots, name), []byte("\x89PNG fake"), 0o600))
	}
	return req
}

// stewardOutput wraps an audit in the sc-result block a session ends with.
func stewardOutput(t *testing.T, a any) string {
	t.Helper()
	raw, err := json.Marshal(a)
	require.NoError(t, err)
	block, err := mock.ResultBlock(raw)
	require.NoError(t, err)
	return "I walked both journeys.\n\n" + block
}

// stewardItem is the object at index i of the array under key, in an audit
// decoded into maps.
func stewardItem(t *testing.T, m map[string]any, key string, i int) map[string]any {
	t.Helper()
	list, ok := m[key].([]any)
	require.True(t, ok, "%s is not an array", key)
	require.Greater(t, len(list), i, "%s has no item %d", key, i)
	item, ok := list[i].(map[string]any)
	require.True(t, ok, "%s[%d] is not an object", key, i)
	return item
}

// TestStewardAuditValidation has one case per reason sc rejects an audit
// for. The steward's report is checked against the files sc saved and the
// beads sc holds before any of it is acted on, and each rejection carries a
// sentence the steward can act on when the firing is retried.
func TestStewardAuditValidation(t *testing.T) {
	t.Run("an audit that keeps every rule is accepted", func(t *testing.T) {
		req := stewardRequest(t)
		require.NoError(t, agents.ValidateAudit(req, stewardAudit()))
		got, _, err := agents.ParseAuditOutput(req, stewardOutput(t, stewardAudit()))
		require.NoError(t, err)
		assert.Equal(t, stewardAudit(), got)
		require.NoError(t, agents.AuditCheck(req)(structured.Parsed{}, stewardOutput(t, stewardAudit())))

		// No finding and no bead is a real answer.
		clean := stewardAudit()
		clean.Findings, clean.Beads = []domain.UXFinding{}, []domain.UXAuditBead{}
		require.NoError(t, agents.ValidateAudit(req, clean))
	})

	t.Run("it fails the schema", func(t *testing.T) {
		req := stewardRequest(t)
		for name, change := range map[string]func(t *testing.T, m map[string]any){
			"no screens":         func(_ *testing.T, m map[string]any) { m["screens"] = []any{} },
			"no rules field":     func(_ *testing.T, m map[string]any) { delete(m, "rules") },
			"an unknown field":   func(_ *testing.T, m map[string]any) { m["verdict"] = "fine" },
			"a commit not a sha": func(_ *testing.T, m map[string]any) { m["commit"] = "the latest one" },
			"an unknown severity": func(t *testing.T, m map[string]any) {
				stewardItem(t, m, "findings", 0)["severity"] = "blocker"
			},
			"a bead with no preserves": func(t *testing.T, m map[string]any) {
				delete(stewardItem(t, m, "beads", 0), "preserves")
			},
			"a bead with no findings": func(t *testing.T, m map[string]any) {
				stewardItem(t, m, "beads", 0)["findings"] = []any{}
			},
			"a screen with no screenshot": func(t *testing.T, m map[string]any) {
				stewardItem(t, m, "screens", 1)["screenshots"] = []any{}
			},
			"a screenshot not named by the rule": func(t *testing.T, m map[string]any) {
				stewardItem(t, m, "screens", 1)["screenshots"] = []any{"../../settings.png"}
			},
		} {
			t.Run(name, func(t *testing.T) {
				raw, err := json.Marshal(stewardAudit())
				require.NoError(t, err)
				var m map[string]any
				require.NoError(t, json.Unmarshal(raw, &m))
				change(t, m)
				_, _, err = agents.ParseAuditOutput(req, stewardOutput(t, m))
				var pe *structured.ParseError
				require.ErrorAs(t, err, &pe)
				require.ErrorIs(t, err, structured.ErrSchema)
				assert.NotErrorIs(t, err, agents.ErrAuditRejected, "the schema refused it before any rule was checked")
			})
		}
	})

	// rejected runs one rule: change breaks a valid audit or its files, and
	// the rejection must say want.
	rejected := func(name, want string, change func(t *testing.T, req *agents.AuditRequest, a *domain.UXAudit)) {
		t.Run(name, func(t *testing.T) {
			req, a := stewardRequest(t), stewardAudit()
			change(t, &req, &a)
			err := agents.ValidateAudit(req, a)
			require.ErrorIs(t, err, agents.ErrAuditRejected)
			assert.Contains(t, err.Error(), want)

			// The same audit as a reply: the firing is retried, and the
			// retry is told why in a line of its own.
			_, _, perr := agents.ParseAuditOutput(req, stewardOutput(t, a))
			var pe *structured.ParseError
			require.ErrorAs(t, perr, &pe)
			require.ErrorIs(t, perr, agents.ErrAuditRejected)
			found := false
			for _, p := range pe.Problems {
				found = found || strings.Contains(p, want)
				assert.NotEqual(t, agents.ErrAuditRejected.Error(), p, "a bare sentinel tells the steward nothing")
			}
			assert.True(t, found, "no problem line says %q: %q", want, pe.Problems)
			assert.Contains(t, pe.Feedback(), want)

			// And it is never filed.
			applier := &poApplier{}
			_, cerr := agents.CreateAuditBeads(t.Context(), applier, req, a, "sc-epic")
			require.ErrorIs(t, cerr, agents.ErrAuditRejected)
			assert.Empty(t, applier.requests, "nothing of a rejected audit reaches bd")
		})
	}

	rejected("a screenshot it names is missing", "screenshot 03-settings-1280x800.png was never saved",
		func(t *testing.T, req *agents.AuditRequest, _ *domain.UXAudit) {
			require.NoError(t, os.Remove(filepath.Join(req.ShotsDir, "03-settings-1280x800.png")))
		})
	rejected("a screenshot it names is a directory, not a file", "screenshot 03-settings-1280x800.png was never saved",
		func(t *testing.T, req *agents.AuditRequest, _ *domain.UXAudit) {
			p := filepath.Join(req.ShotsDir, "03-settings-1280x800.png")
			require.NoError(t, os.Remove(p))
			require.NoError(t, os.Mkdir(p, 0o700))
		})
	rejected("a screenshot it names is empty", "screenshot 01-chat-reply-1280x800.png is an empty file",
		func(t *testing.T, req *agents.AuditRequest, _ *domain.UXAudit) {
			require.NoError(t, os.WriteFile(filepath.Join(req.ShotsDir, "01-chat-reply-1280x800.png"), nil, 0o600))
		})
	rejected("a screenshot it names is older than the firing", "screenshot 02-chat-reply-390x844.png is older than this audit",
		func(t *testing.T, req *agents.AuditRequest, _ *domain.UXAudit) {
			old := req.Since.Add(-time.Hour)
			require.NoError(t, os.Chtimes(filepath.Join(req.ShotsDir, "02-chat-reply-390x844.png"), old, old))
		})
	rejected("a finding's screenshot is checked like a screen's", "screenshot 09-chat-reply-1280x800.png was never saved",
		func(_ *testing.T, _ *agents.AuditRequest, a *domain.UXAudit) {
			a.Findings[0].Screenshots = []string{"09-chat-reply-1280x800.png"}
		})
	rejected("a configured viewport has no screenshot", "there is no screenshot at viewport 390x844",
		func(_ *testing.T, _ *agents.AuditRequest, a *domain.UXAudit) {
			a.Screens[0].Screenshots = []string{"01-chat-reply-1280x800.png"}
			a.Findings[1].Screenshots = []string{"01-chat-reply-1280x800.png"}
		})
	rejected("a viewport whose only screenshot is missing has none", "there is no screenshot at viewport 390x844",
		func(t *testing.T, req *agents.AuditRequest, _ *domain.UXAudit) {
			require.NoError(t, os.Remove(filepath.Join(req.ShotsDir, "02-chat-reply-390x844.png")))
		})
	rejected("a third viewport nobody photographed", "there is no screenshot at viewport 768x1024",
		func(_ *testing.T, req *agents.AuditRequest, _ *domain.UXAudit) {
			req.Viewports = append(append([]string(nil), req.Viewports...), "768x1024")
		})
	rejected("a finding names an unknown screen", `finding F2 names screen "object-table", which is not in screens`,
		func(_ *testing.T, _ *agents.AuditRequest, a *domain.UXAudit) { a.Findings[1].Screen = "object-table" })
	rejected("a bead names an unknown finding", `bead "reply-row" names finding "F7", which is not in findings`,
		func(_ *testing.T, _ *agents.AuditRequest, a *domain.UXAudit) { a.Beads[1].Findings = []string{"F7"} })
	rejected("two screens share an id", `two screens are called "chat-reply"`,
		func(_ *testing.T, _ *agents.AuditRequest, a *domain.UXAudit) { a.Screens[1].ID = "chat-reply" })
	rejected("two findings share an id", `two findings are called "F1"`,
		func(_ *testing.T, _ *agents.AuditRequest, a *domain.UXAudit) { a.Findings[1].ID = "F1" })
	rejected("more beads than the cap", "the audit proposes 2 beads, the limit is 1",
		func(_ *testing.T, req *agents.AuditRequest, _ *domain.UXAudit) { req.MaxBeads = 1 })
	rejected("more beads than the default cap", "the audit proposes 4 beads, the limit is 3",
		func(_ *testing.T, req *agents.AuditRequest, a *domain.UXAudit) {
			req.MaxBeads = 0
			for _, key := range []string{"third", "fourth"} {
				extra := a.Beads[1]
				extra.Key, extra.Title, extra.Deps = key, "Another change: "+key, nil
				a.Beads = append(a.Beads, extra)
			}
		})
	// The checks a product owner's plan gets.
	rejected("a dependency on a bead that is not in the audit", `"no-such-bead"`,
		func(_ *testing.T, _ *agents.AuditRequest, a *domain.UXAudit) {
			a.Beads[1].Deps = []string{"no-such-bead"}
		})
	rejected("a dependency cycle", "cycle",
		func(_ *testing.T, _ *agents.AuditRequest, a *domain.UXAudit) { a.Beads[0].Deps = []string{"reply-row"} })
	rejected("two beads with one key", "reply-menus",
		func(_ *testing.T, _ *agents.AuditRequest, a *domain.UXAudit) {
			a.Beads[1].Key, a.Beads[1].Deps = "reply-menus", nil
		})
	rejected("two beads with one title", `bead "reply-row" repeats the title of bead "reply-menus"`,
		func(_ *testing.T, _ *agents.AuditRequest, a *domain.UXAudit) {
			a.Beads[1].Title = a.Beads[0].Title + "."
		})
	rejected("a bead that repeats an open one", `bead "reply-menus" duplicates open bead sc-41`,
		func(_ *testing.T, req *agents.AuditRequest, a *domain.UXAudit) {
			req.OpenBeads = []domain.Bead{{
				ID: "sc-41", Title: strings.ToUpper(a.Beads[0].Title), State: domain.BeadStateInProgress,
			}}
		})

	t.Run("a closed bead with the same title is not a duplicate", func(t *testing.T) {
		req, a := stewardRequest(t), stewardAudit()
		req.OpenBeads = []domain.Bead{{ID: "sc-41", Title: a.Beads[0].Title, State: domain.BeadStateClosed}}
		require.NoError(t, agents.ValidateAudit(req, a))
	})

	t.Run("every broken rule is reported at once", func(t *testing.T) {
		req, a := stewardRequest(t), stewardAudit()
		req.MaxBeads = 1
		a.Findings[1].Screen = "nowhere"
		require.NoError(t, os.Remove(filepath.Join(req.ShotsDir, "03-settings-1280x800.png")))
		_, _, err := agents.ParseAuditOutput(req, stewardOutput(t, a))
		var pe *structured.ParseError
		require.ErrorAs(t, err, &pe)
		assert.Len(t, pe.Problems, 3, "%q", pe.Problems)
	})

	t.Run("an audit with no beads files nothing and says so", func(t *testing.T) {
		req, a := stewardRequest(t), stewardAudit()
		a.Beads = nil
		applier := &poApplier{}
		_, err := agents.CreateAuditBeads(t.Context(), applier, req, a, "sc-epic")
		require.ErrorIs(t, err, agents.ErrEmptyPlan)
		assert.Empty(t, applier.requests)
	})

	t.Run("what an accepted audit files", func(t *testing.T) {
		req, a := stewardRequest(t), stewardAudit()
		req.Audit = 4
		applier := &poApplier{}
		_, err := agents.CreateAuditBeads(t.Context(), applier, req, a, "sc-epic")
		require.NoError(t, err)
		require.Len(t, applier.requests, 1)
		got := applier.requests[0]
		assert.Equal(t, domain.BeadID("sc-epic"), got.Epic)
		assert.Equal(t, []domain.Role{domain.RoleSteward}, got.Roles, "the beads carry sc:role:steward")
		assert.Equal(t, map[string]any{beads.MetaAudit: 4}, got.Metadata)
		require.Len(t, got.Plan.Beads, 2)

		first := got.Plan.Beads[0]
		assert.Equal(t, "- A reply shows at most four controls before a menu is opened\n- "+
			agents.AuditCriterionPreserves+"\n- "+agents.AuditCriterionDemo, first.Acceptance,
			"the steward's criteria, then the two sc holds every steward bead to")
		assert.Equal(t, "The actions come from one component, the .actions block of chat.html.\n\n"+
			"Preserves (nothing here may be removed, and each must stay reachable as described):\n\n"+
			"- Translate a reply. Now: a link under every reply. After: in the More menu under every reply.\n\n"+
			"Found by the UX audit:\n\n"+
			"- F1, major, choice_overload, on Chat (/chat.html): 12 text actions in two rows under every reply.",
			first.Description)
		assert.Equal(t, domain.Priority(1), first.Priority)
		assert.Equal(t, []string{"reply-menus"}, got.Plan.Beads[1].Deps)

		// The graph bd is given: the label and the audit number on every
		// work bead.
		graph, err := beads.BuildGraphPlan(got)
		require.NoError(t, err)
		require.Len(t, graph.Nodes, 2)
		for _, n := range graph.Nodes {
			assert.Contains(t, n.Labels, beads.RoleLabel(domain.RoleSteward))
			assert.Equal(t, "4", n.Metadata[beads.MetaAudit])
			assert.Equal(t, domain.BeadID("sc-epic"), n.ParentID)
		}
	})

	t.Run("the firing", func(t *testing.T) {
		req := stewardRequest(t)
		req.Principles = []prompt.Doc{{Name: "principles.md", Content: "Never hide the price."}}
		req.ClosedSince = []string{"Add a Translate action"}
		req.Previous = "Audit 1: the chat reply was overloaded."
		spec, p, err := agents.AuditRunSpec(req)
		require.NoError(t, err)
		assert.Equal(t, cartridge.ToolBrowse, spec.ToolPolicy)
		require.NotNil(t, spec.Browser)
		assert.Equal(t, req.BaseURL, spec.Browser.Origin, "the browser is held to the served app")
		assert.Equal(t, req.ShotsDir, spec.Browser.ScreenshotDir)
		assert.Equal(t, stewardViewports, spec.Browser.Viewports)
		assert.Equal(t, req.Workdir, spec.Workdir)
		assert.False(t, spec.Web)
		for _, want := range []string{
			req.BaseURL, "1280x800, 390x844", "`<two-digit step>-<screen id>-<viewport>.png`",
			"Walk every journey in the flows below at every viewport",
			"Take at most 40 screenshots", "`clear`, `busy` or `overloaded`",
			"Read the code that renders any surface you mean to change",
			"Propose at most 3 beads", "complete replacement set of placement rules",
			"dismiss it, unless the flow you are walking says to accept it",
			"1. Open the chat and act on the reply.", "Never hide the price.",
			"Add a Translate action", "Audit 1: the chat reply was overloaded.",
			"**The depth rule.**", "Calibration case A", "Calibration case B", "13. **First use and empty states**",
		} {
			assert.Contains(t, p.Text, want)
		}
		assert.NotContains(t, p.Text, "## "+agents.PlacementRulesTitle, "there are none until an audit has stored some")

		for name, breakIt := range map[string]func(*agents.AuditRequest){
			"no flows":    func(r *agents.AuditRequest) { r.Flows = nil },
			"no viewport": func(r *agents.AuditRequest) { r.Viewports = nil },
			"no base url": func(r *agents.AuditRequest) { r.BaseURL = "" },
			"no shots":    func(r *agents.AuditRequest) { r.ShotsDir = "shots" },
			"no workdir":  func(r *agents.AuditRequest) { r.Workdir = "" },
			"no run":      func(r *agents.AuditRequest) { r.Run = "" },
		} {
			bad := req
			breakIt(&bad)
			_, _, err := agents.AuditRunSpec(bad)
			require.ErrorIs(t, err, agents.ErrInvalidAuditRequest, name)
		}
	})
}
