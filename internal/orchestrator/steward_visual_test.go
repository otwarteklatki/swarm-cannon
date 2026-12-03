package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/beads"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/mock"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/events"
	"github.com/otwarteklatki/swarm-cannon/internal/gitx"
	"github.com/otwarteklatki/swarm-cannon/internal/testutil"
)

// Tests for the UX steward's visual review of user-facing changes (Phase
// 6). They drive the real feedback loop, supervisor and prompts through the
// mock cartridge with the fbRig, firing every demand through VisualRouter
// the way the run does, with a fake app server in place of the serve
// command. Every helper here is prefixed "sv".

// svViewports are the sizes the rig's steward follows demos at.
var svViewports = []string{"1280x800", "390x844"}

// svShots are the screenshots a scripted steward saves and names: one per
// viewport for the demo's first step.
var svShots = []string{"01-1280x800.png", "01-390x844.png"}

// svBaseURL is where the fake server says the app answers.
const svBaseURL = "http://127.0.0.1:43210"

// svServer is a fake app server: it records every copy asked of it, can be
// told to fail, and counts the copies stopped.
type svServer struct {
	mu      sync.Mutex
	served  []ServeRequest
	stopped int
	fail    error
}

func (s *svServer) Serve(_ context.Context, req ServeRequest) (*ServedApp, error) {
	s.mu.Lock()
	s.served = append(s.served, req)
	fail := s.fail
	s.mu.Unlock()
	if fail != nil {
		return nil, fail
	}
	return NewServedApp(svBaseURL, 43210, "visual_0123456789", req.Kind, req.Dir, func() {
		s.mu.Lock()
		s.stopped++
		s.mu.Unlock()
	}), nil
}

func (s *svServer) setFail(err error) {
	s.mu.Lock()
	s.fail = err
	s.mu.Unlock()
}

func (s *svServer) Served() []ServeRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]ServeRequest(nil), s.served...)
}

func (s *svServer) Stopped() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

// svFlows is the flows file the rig's steward configuration names.
const svFlows = "# Flows\n\nNo sign-in: the demo data is one seeded conversation.\n"

// svSetup builds the feedback rig with the steward's visual review on
// (ui_paths "web" and "*.css") and a change set that touches files.
func svSetup(t *testing.T, sc *mock.Scenario, srv *svServer, files ...string) *fbRig {
	t.Helper()
	flows := filepath.Join(t.TempDir(), "flows.md")
	require.NoError(t, os.WriteFile(flows, []byte(svFlows), 0o600))
	rig := fbSetup(t, sc, func(o *FeedbackOptions) {
		o.Visual = &VisualReview{
			UIPaths: []string{"web", "*.css"}, Flows: []string{flows}, Viewports: svViewports,
			BrowserCommand: []string{"npx", "-y", "@playwright/mcp@0.0.84"}, Serving: srv,
		}
	})
	rig.Fire = VisualRouter(rig.Loop, rig.Sup)
	svSetDiff(rig, "head1", 0, files...)
	return rig
}

// svDiff is a hand-built change set over files.
func svDiff(head string, files ...string) *gitx.Diff {
	d := &gitx.Diff{Stats: gitx.DiffStats{Base: "base0", Head: head}}
	for _, f := range files {
		d.Patch += "--- a/" + f + "\n+++ b/" + f + "\n@@\n+change\n"
		fs := gitx.FileStat{Path: f, Insertions: 4}
		d.Stats.Changed = append(d.Stats.Changed, fs)
		d.Stats.Files++
		d.Stats.Insertions += 4
		d.Files = append(d.Files, gitx.DiffFile{FileStat: fs, Status: gitx.DiffModified})
	}
	return d
}

// svSetDiff replaces the change set the next round reviews.
func svSetDiff(rig *fbRig, head string, ratio float64, files ...string) {
	rig.mu.Lock()
	rig.diff, rig.ratio = svDiff(head, files...), ratio
	rig.mu.Unlock()
}

// svDemo is the engineer's visual demo.
func svDemo() *domain.Demo {
	return &domain.Demo{
		Steps: []domain.DemoStep{
			{Open: "/chat.html", LookFor: "One row of actions under the reply."},
			{Open: "/chat.html", Do: "Open the More menu under the reply.", LookFor: "Translate and Save in the menu."},
		},
		Notes: "No sign-in needed.",
	}
}

// svReport is an implementation report, with a demo or without.
func svReport(summary string, demo *domain.Demo) domain.ImplReport {
	r := fbReport(summary)
	r.FilesChanged = []string{"web/chat.html"}
	r.Demo = demo
	return r
}

// svSay scripts the steward's visual verdict for one firing: it saves a
// screenshot per viewport and names them.
func svSay(sc *mock.Scenario, agent string, v domain.Verdict) {
	v.Screenshots = append([]string(nil), svShots...)
	rule := sc.Rule(agent, mock.Match{Agent: agent}).Say("following the demo as " + agent)
	for _, s := range svShots {
		rule = rule.Screenshot(s)
	}
	rule.Structured(v)
}

// svTestersApprove scripts the three testers approving round 1.
func svTestersApprove(sc *mock.Scenario) {
	for _, l := range domain.Lenses() {
		fbSay(sc, "tester-"+l.String()+"-sc-fb1-r1", fbApprove("nothing to add"))
	}
}

// svVerdicts are the verdicts the loop wrote on the bead for one lens.
func svVerdicts(rig *fbRig, lens domain.Lens) []domain.Verdict {
	var out []domain.Verdict
	for _, m := range rig.Messages.All() {
		if v, ok := m.Payload.(domain.Verdict); ok && v.Lens == lens {
			out = append(out, v)
		}
	}
	return out
}

// svStewardCalls counts the steward sessions the mock ran.
func svStewardCalls(rig *fbRig) int {
	n := 0
	for _, c := range rig.Adapter.Calls() {
		if c.Spec.Labels.Get(cartridge.LabelRole) == domain.RoleSteward.String() {
			n++
		}
	}
	return n
}

// --- detection -------------------------------------------------------------

// TestStewardVisualUserFacingDetection: sc, not an agent, decides that a
// bead is user-facing, from the files its branch changes against the merge
// base with the default branch and the ui_paths globs, with the matcher
// `exclude` uses.
func TestStewardVisualUserFacingDetection(t *testing.T) {
	t.Run("a real branch against its merge base", func(t *testing.T) {
		f := testutil.NewFixtureRepo(t)
		ctx := context.Background()
		env := map[string]string{}
		for _, kv := range f.Env() {
			if k, v, ok := strings.Cut(kv, "="); ok && k != "PATH" {
				env[k] = v
			}
		}
		repo, err := gitx.Open(ctx, f.Dir, gitx.WithEnv(env))
		require.NoError(t, err)
		m, err := gitx.NewManager(repo, t.TempDir())
		require.NoError(t, err)
		g := NewDeliveryGit(m)
		bead := domain.Bead{ID: "sc-ui1", Title: "group the reply actions", State: domain.BeadStateInProgress}
		wt, err := m.Create(ctx, bead)
		require.NoError(t, err)
		write := func(rel, body string) {
			t.Helper()
			p := filepath.Join(wt.Path, rel)
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
			require.NoError(t, os.WriteFile(p, []byte(body), 0o644))
		}
		write("web/chat.html", "<button>Copy</button>\n")
		write("assets/app.css", ".row { display: flex; }\n")
		write("stats/extra.go", "package stats\n")
		_, err = g.CommitLeftovers(ctx, bead, 1)
		require.NoError(t, err)
		diff, err := g.Diff(ctx, bead.ID)
		require.NoError(t, err)

		assert.Equal(t, []string{"assets/app.css", "web/chat.html"}, UserFacingFiles(diff, []string{"web", "*.css"}),
			"a directory name matches every file under it and a base-name glob matches anywhere, in git's order")
		assert.Equal(t, []string{"web/chat.html"}, UserFacingFiles(diff, []string{"web/*.html"}), "a whole-path glob")
		assert.Empty(t, UserFacingFiles(diff, []string{"templates", "*.heex"}), "nothing the bead changed is user-facing")
		assert.Empty(t, UserFacingFiles(diff, nil), "no globs, nothing user-facing")
		assert.Empty(t, UserFacingFiles(nil, []string{"web"}), "no change set, nothing user-facing")
	})

	t.Run("a rename counts by the path it left", func(t *testing.T) {
		d := &gitx.Diff{Files: []gitx.DiffFile{{FileStat: gitx.FileStat{Path: "lib/menu.ex", OldPath: "web/menu.html"}, Status: gitx.DiffRenamed}}}
		assert.Equal(t, []string{"web/menu.html"}, UserFacingFiles(d, []string{"web"}))
	})

	t.Run("the loop asks for the visual lens on a user-facing bead only", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			files  []string
			labels []string
			want   bool
		}{
			{"ui files", []string{"retry.go", "web/chat.html"}, nil, true},
			{"no ui files", []string{"retry.go"}, nil, false},
			// D-11: a bead that reviews somebody else's pull request is never
			// visually reviewed, whatever its change set.
			{"an external pull request's review bead", []string{"web/chat.html"}, []string{beads.LabelExternalPR}, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sc := fbScenario("detect")
				fbSay(sc, "eng-sc-fb1-r1", svReport("did it", svDemo()))
				rig := svSetup(t, sc, &svServer{}, tc.files...)
				rig.Loop.Track(domain.Bead{ID: fbBead, Title: "make the retry loop terminate",
					State: domain.BeadStateOpen, Labels: tc.labels})
				require.Equal(t, 1, rig.step(t))

				th := rig.Thread()
				assert.Equal(t, tc.want, th.UserFacing)
				ds, err := rig.Loop.Demands(context.Background())
				require.NoError(t, err)
				var visual []Demand
				for _, d := range ds {
					if d.Kind == DemandVisual {
						visual = append(visual, d)
					}
				}
				if !tc.want {
					assert.Empty(t, visual)
					assert.NotContains(t, th.Reviewers, domain.LensVisual)
					return
				}
				require.Len(t, visual, 1)
				assert.Equal(t, domain.LensVisual, visual[0].Lens)
				assert.Equal(t, events.TaskVisualReview, visual[0].FiringTask())
				assert.Equal(t, domain.RoleSteward, visual[0].Role())
				assert.Equal(t, DemandReview.Priority(), visual[0].Kind.Priority(), "a visual review ranks with a review")
				assert.Equal(t, domain.AgentID("steward-visual-sc-fb1-r1"), mintAgentID(visual[0], 1))
				assert.Contains(t, th.Reviewers, domain.LensVisual)
			})
		}
	})
}

// --- no demo ---------------------------------------------------------------

// TestStewardVisualGateNoDemo: a user-facing bead with no demo in force
// gets a `visual` verdict of changes from sc itself — one major item naming
// up to three of the matching files and asking for demo steps — and no
// steward is fired for it. The engineer's answer carries the demo, and the
// steward then reviews.
func TestStewardVisualGateNoDemo(t *testing.T) {
	sc := fbScenario("visual-no-demo")
	fbSay(sc, "eng-sc-fb1-r1", svReport("grouped the reply actions", nil))
	svTestersApprove(sc)
	fbSay(sc, "eng-sc-fb1-r2", domain.ResponseSet{
		Responses: []domain.Response{{ItemID: "visual-r1-demo", Action: domain.ActionFixed, Rationale: "the steps are below"}},
		Demo:      svDemo(),
	})
	resolved := domain.FeedbackItem{ID: "visual-r1-demo", Severity: domain.SeverityMajor, Category: VisualCategory,
		Title: "No visual demo for a user-facing change", Status: domain.ItemResolved, Detail: "the steps lead to the change"}
	svSay(sc, "steward-visual-sc-fb1-r2", fbSettled("the menu is where the demo says", resolved))
	srv := &svServer{}
	rig := svSetup(t, sc, srv, "web/chat.html", "web/menu.js", "web/style.css", "web/more.html", "retry.go")

	require.Equal(t, 1, rig.step(t), "the engineer implements")
	eng := rig.Prompt("eng-sc-fb1-r1")
	demoSection := fbSection(t, eng, agents.DemoEnvironmentTitle)
	assert.Contains(t, demoSection, "list the steps in `demo`")
	assert.Contains(t, demoSection, "No sign-in: the demo data is one seeded conversation.", "the flows files are in it")
	assert.Contains(t, demoSection, "You do not need a browser")

	th := rig.Thread()
	require.True(t, th.UserFacing)
	assert.Nil(t, th.Demo)
	assert.NotContains(t, th.Reviewers, domain.LensVisual, "sc answered for the visual lens itself")

	auto := svVerdicts(rig, domain.LensVisual)
	require.Len(t, auto, 1, "sc recorded the visual verdict when the round was submitted")
	v := auto[0]
	assert.Equal(t, domain.VerdictChanges, v.Outcome)
	assert.Equal(t, 1, v.Round)
	require.Len(t, v.Items, 1)
	it := v.Items[0]
	assert.Equal(t, "visual-r1-demo", it.ID)
	assert.Equal(t, domain.SeverityMajor, it.Severity)
	assert.Contains(t, it.Detail, "web/chat.html, web/menu.js, web/style.css and 1 more", "up to three of the matching files")
	assert.NotContains(t, it.Detail, "retry.go")
	assert.Contains(t, it.Suggestion, "`demo`")

	require.Equal(t, 3, rig.step(t), "the three testers review; no steward is fired")
	assert.Zero(t, svStewardCalls(rig))
	assert.Empty(t, srv.Served(), "no app was served for it")
	th = rig.Thread()
	assert.Equal(t, domain.BeadStateChangesRequested, th.State, "three approvals are not enough")
	assert.Equal(t, 2, th.Round)

	require.Equal(t, 1, rig.step(t), "the engineer answers, with the demo")
	addr := rig.Prompt("eng-sc-fb1-r2")
	assert.Contains(t, fbSection(t, addr, "Feedback to answer"), "visual-r1-demo")
	assert.Contains(t, fbSection(t, addr, agents.DemoEnvironmentTitle), "put the whole demo as it now stands in `demo`")
	th = rig.Thread()
	require.NotNil(t, th.Demo, "the answer's demo is the one in force")
	assert.Equal(t, svDemo().Steps, th.Demo.Steps)
	var stored []beads.Message
	for _, m := range rig.Messages.All() {
		if m.Type == domain.MessageResponse {
			stored = append(stored, m)
		}
	}
	require.Len(t, stored, 1)
	set, ok := stored[0].Payload.(domain.ResponseSet)
	require.True(t, ok, "the demo is stored on the bead with the answers, got %T", stored[0].Payload)
	assert.Equal(t, svDemo().Steps, set.Demo.Steps)

	require.Equal(t, 1, rig.step(t), "only the visual lens reviews again; the testers approved and nothing moved")
	assert.Equal(t, 1, svStewardCalls(rig))
	visual := rig.Prompt("steward-visual-sc-fb1-r2")
	assert.Contains(t, fbSection(t, visual, "The demo"), "Open `/chat.html`. Open the More menu under the reply.")
	assert.Contains(t, fbSection(t, visual, "The items you raised last round"), "visual-r1-demo")

	th = rig.Thread()
	assert.Equal(t, domain.BeadStateApproved, th.State)
	assert.Contains(t, th.Approved, domain.LensVisual)
	assert.Zero(t, rig.step(t))
}

// --- the gate ----------------------------------------------------------------

// TestStewardVisualReviewBlocksApproval: three testers approve, the visual
// lens asks for a change, and the bead is not approved until the engineer
// satisfies it and the steward says so.
func TestStewardVisualReviewBlocksApproval(t *testing.T) {
	sc := fbScenario("visual-blocks")
	fbSay(sc, "eng-sc-fb1-r1", svReport("grouped the reply actions", svDemo()))
	svTestersApprove(sc)
	item := fbItemAt("visual-r1-1", "More drops to a second row at 390x844", "", domain.SeverityMajor, domain.ItemOpen)
	item.Detail = "step 1 at 390x844: five controls do not fit one row (targets_and_touch)"
	svSay(sc, "steward-visual-sc-fb1-r1", fbChanges("the row wraps on a phone", item))
	fbSay(sc, "eng-sc-fb1-r2", fbResponses(domain.Response{ItemID: "visual-r1-1", Action: domain.ActionFixed,
		Rationale: "Branch from here moved into More"}))
	resolved := item
	resolved.Status = domain.ItemResolved
	svSay(sc, "steward-visual-sc-fb1-r2", fbSettled("one row at every size", resolved))
	srv := &svServer{}
	rig := svSetup(t, sc, srv, "web/chat.html", "web/style.css")

	require.Equal(t, 1, rig.step(t))
	require.Equal(t, 4, rig.step(t), "three testers and the visual lens review round 1")

	// The three testers approved and the visual lens did not: the bead is
	// not approved, and goes back to the engineer.
	th := rig.Thread()
	assert.ElementsMatch(t, domain.Lenses(), th.Approved)
	assert.NotContains(t, th.Approved, domain.LensVisual)
	assert.Equal(t, domain.BeadStateChangesRequested, th.State)
	assert.Equal(t, domain.BeadStateChangesRequested, rig.Store.State())
	assert.NotContains(t, rig.Store.Moves(), "status:approved")
	require.Len(t, th.Items, 1)
	assert.Equal(t, []domain.Lens{domain.LensVisual}, th.Items[0].Lenses)

	// The steward looked at the bead's own worktree, served for it, and its
	// prompt carries the demo, the app and the change set the testers got.
	served := srv.Served()
	require.Len(t, served, 1)
	assert.Equal(t, ServeVisual, served[0].Kind)
	assert.Equal(t, rig.Worktree, served[0].Dir)
	assert.Equal(t, 1, srv.Stopped(), "the copy is stopped when the review ends")
	shots := filepath.Join(rig.Run.Dir(), UXDirName, VisualDirName, fbBead.String(), "r1", "shots")
	for _, s := range svShots {
		assert.FileExists(t, filepath.Join(shots, s))
	}
	p := rig.Prompt("steward-visual-sc-fb1-r1")
	assert.True(t, strings.HasPrefix(p, "# UX steward (visual) — visual review\n"), p[:60])
	assert.Contains(t, p, "Your lens here is **visual**")
	assert.Contains(t, fbSection(t, p, "The app"), svBaseURL)
	assert.Contains(t, fbSection(t, p, "The demo"), "Look for: Translate and Save in the menu.")
	assert.Contains(t, fbSection(t, p, "The change under review"), "web/chat.html")
	assert.Contains(t, fbSection(t, p, "Flows"), "one seeded conversation")
	call := svCall(t, rig, "steward-visual-sc-fb1-r1")
	assert.Equal(t, cartridge.ToolBrowse, call.Spec.ToolPolicy)
	require.NotNil(t, call.Spec.Browser)
	assert.Equal(t, svBaseURL, call.Spec.Browser.Origin)
	assert.Equal(t, shots, call.Spec.Browser.ScreenshotDir)
	assert.Equal(t, svViewports, call.Spec.Browser.Viewports)

	// The engineer fixes it; only the visual lens looks again (D-09: the
	// testers approved and the round moved little), and its approval is
	// what approves the bead.
	svSetDiff(rig, "head2", 0.05, "web/chat.html", "web/style.css")
	require.Equal(t, 1, rig.step(t))
	assert.Equal(t, domain.BeadStateInReview, rig.Thread().State, "the engineer's fix alone approves nothing")
	require.Equal(t, 1, rig.step(t))
	th = rig.Thread()
	assert.Equal(t, domain.BeadStateApproved, th.State)
	assert.Equal(t, domain.BeadStateApproved, rig.Store.State())
	assert.Contains(t, th.Approved, domain.LensVisual)
	assert.Equal(t, []string{
		"eng-sc-fb1-r1",
		"tester-ux-sc-fb1-r1", "tester-qa-sc-fb1-r1", "tester-test-sc-fb1-r1", "steward-visual-sc-fb1-r1",
		"eng-sc-fb1-r2", "steward-visual-sc-fb1-r2",
	}, rig.Fired())
	require.Len(t, th.Verdicts, 4, "the pull request body gets every lens's latest verdict")
	assert.Equal(t, domain.LensVisual, th.Verdicts[3].Lens)
	assert.Equal(t, svShots, th.Verdicts[3].Screenshots)
	assert.True(t, th.UserFacing)
	assert.Equal(t, svDemo().Steps, th.Demo.Steps)
	assert.Len(t, srv.Served(), 2)
	assert.Equal(t, 2, srv.Stopped())
	assert.Zero(t, rig.step(t))
}

// svCall is the mock's record of one agent's firing.
func svCall(t *testing.T, rig *fbRig, agent string) mock.Call {
	t.Helper()
	for _, c := range rig.Adapter.Calls() {
		if c.Spec.Labels.Get(cartridge.LabelAgent) == agent {
			return c
		}
	}
	t.Fatalf("agent %q was never fired (fired %v)", agent, rig.Fired())
	return mock.Call{}
}

// --- pushback and arbitration ------------------------------------------------

// TestStewardVisualPushbackAndArbitration: the engineer pushes back on the
// steward's item; the steward judges it with the app served again, under
// the testers' pushback naming with the steward-visual prefix, holds it
// twice, and the product owner's binding ruling settles it.
func TestStewardVisualPushbackAndArbitration(t *testing.T) {
	sc := fbScenario("visual-pushback")
	fbSay(sc, "eng-sc-fb1-r1", svReport("grouped the reply actions", svDemo()))
	svTestersApprove(sc)
	item := fbItemAt("visual-r1-1", "Translate is three interactions away", "", domain.SeverityMajor, domain.ItemOpen)
	svSay(sc, "steward-visual-sc-fb1-r1", fbChanges("the depth rule", item))
	pushback := func(agent string) {
		fbSay(sc, agent, fbResponses(domain.Response{ItemID: "visual-r1-1", Action: domain.ActionPushback,
			Rationale: "Translate is a management action here, so two more interactions are allowed"}))
	}
	held := item
	held.Status, held.Detail = domain.ItemHeld, "Translate is used on every reply in the flows, not management"
	pushback("eng-sc-fb1-r2")
	svSay(sc, "steward-visual-sc-fb1-r2-pushback", fbChanges("still too deep", held))
	pushback("eng-sc-fb1-r3")
	svSay(sc, "steward-visual-sc-fb1-r3-pushback", fbChanges("still too deep", held))
	fbSay(sc, "po-sc-fb1-r3-visual-r1-1", domain.Arbitration{ItemID: "visual-r1-1",
		Ruling: domain.RulingUpholdEngineer, Rationale: "the bead's own Preserves list calls Translate a management action"})
	srv := &svServer{}
	rig := svSetup(t, sc, srv, "web/chat.html")

	rig.pump(t, 12)

	assert.Equal(t, []string{
		"eng-sc-fb1-r1",
		"tester-ux-sc-fb1-r1", "tester-qa-sc-fb1-r1", "tester-test-sc-fb1-r1", "steward-visual-sc-fb1-r1",
		"eng-sc-fb1-r2", "steward-visual-sc-fb1-r2-pushback",
		"eng-sc-fb1-r3", "steward-visual-sc-fb1-r3-pushback",
		"po-sc-fb1-r3-visual-r1-1",
	}, rig.Fired())

	// Each judgement had the app served again, with its own screenshots.
	served := srv.Served()
	require.Len(t, served, 3)
	for _, s := range served {
		assert.Equal(t, ServeVisual, s.Kind)
	}
	for _, dir := range []string{"r1", "r2-pushback", "r3-pushback"} {
		assert.FileExists(t, filepath.Join(rig.Run.Dir(), UXDirName, VisualDirName, fbBead.String(), dir, "shots", svShots[0]))
	}
	eval := rig.Prompt("steward-visual-sc-fb1-r2-pushback")
	assert.Contains(t, fbSection(t, eval, "The items the engineer pushed back on"), "management action")
	assert.NotContains(t, eval, "## The change under review", "a pushback evaluation judges the argument in the app")
	assert.Contains(t, fbSection(t, eval, "The app"), svBaseURL)

	// The product owner arbitrated the visual lens's item like any other,
	// with the steward's hold reason in front of it, and the ruling is
	// binding: the bead is approved without the steward being asked again.
	po := rig.Prompt("po-sc-fb1-r3-visual-r1-1")
	assert.Contains(t, po, "Translate is used on every reply in the flows")
	th := rig.Thread()
	assert.Equal(t, domain.BeadStateApproved, th.State)
	require.Len(t, th.Items, 1)
	assert.Equal(t, domain.ItemOverruled, th.Items[0].Status)
	assert.Equal(t, 2, th.Items[0].Holds)
}

// --- serve failure -----------------------------------------------------------

// TestStewardVisualServeFailureBecomesItem: when the app does not start
// from the bead's worktree, sc tries once more, then records a `visual`
// verdict of changes with one major item carrying the output tail, as a
// failed check becomes a qa item. No steward is fired, and the bead is
// not approved.
func TestStewardVisualServeFailureBecomesItem(t *testing.T) {
	sc := fbScenario("visual-serve-failure")
	fbSay(sc, "eng-sc-fb1-r1", svReport("grouped the reply actions", svDemo()))
	svTestersApprove(sc)
	fbSay(sc, "eng-sc-fb1-r2", fbResponses(domain.Response{ItemID: "visual-r1-serve", Action: domain.ActionFixed,
		Rationale: "the migration the menu needed is seeded now"}))
	srv := &svServer{}
	srv.setFail(&ServeError{
		Command: "mix phx.server", Dir: "/wt", Reason: "the serve command exited before the app answered (exit status 1)",
		Output: "compiling 3 files\n** (DBConnection.ConnectionError) relation \"menus\" does not exist\n",
	})
	rig := svSetup(t, sc, srv, "web/chat.html")

	require.Equal(t, 1, rig.step(t))
	require.Equal(t, 4, rig.step(t))

	assert.Len(t, srv.Served(), 2, "sc retries once")
	assert.Zero(t, svStewardCalls(rig), "no steward session ran")
	vs := svVerdicts(rig, domain.LensVisual)
	require.Len(t, vs, 1)
	v := vs[0]
	assert.Equal(t, domain.VerdictChanges, v.Outcome)
	require.Len(t, v.Items, 1)
	it := v.Items[0]
	assert.Equal(t, "visual-r1-serve", it.ID)
	assert.Equal(t, domain.SeverityMajor, it.Severity)
	assert.Contains(t, it.Detail, "the serve command exited before the app answered")
	assert.Contains(t, it.Detail, `relation "menus" does not exist`, "the output tail")
	fbWarning(t, rig, "the app did not start from the bead's worktree")

	th := rig.Thread()
	assert.Equal(t, domain.BeadStateChangesRequested, th.State, "a steward that could not look approves nothing")
	assert.NotContains(t, th.Approved, domain.LensVisual)

	// The engineer is asked about it like any item, and the next look at
	// the app is a real review once it starts.
	require.Equal(t, 1, rig.step(t))
	assert.Contains(t, fbSection(t, rig.Prompt("eng-sc-fb1-r2"), "Feedback to answer"), "relation")
}

// --- not user-facing ---------------------------------------------------------

// TestStewardVisualSkippedForNonUIBeads: a bead whose change set touches no
// ui_paths glob is reviewed by the testers alone and approved by them, and
// with the steward's visual review off nothing changes at all.
func TestStewardVisualSkippedForNonUIBeads(t *testing.T) {
	script := func(name string) *mock.Scenario {
		sc := fbScenario(name)
		fbSay(sc, "eng-sc-fb1-r1", svReport("terminated the loop", nil))
		svTestersApprove(sc)
		return sc
	}

	t.Run("visual review on, no ui files", func(t *testing.T) {
		srv := &svServer{}
		rig := svSetup(t, script("visual-skip"), srv, "retry.go", "retry_test.go")
		rig.pump(t, 6)
		th := rig.Thread()
		assert.Equal(t, domain.BeadStateApproved, th.State)
		assert.False(t, th.UserFacing)
		assert.Nil(t, th.Demo)
		assert.ElementsMatch(t, domain.Lenses(), th.Approved)
		assert.Empty(t, srv.Served())
		assert.Zero(t, svStewardCalls(rig))
		assert.Empty(t, svVerdicts(rig, domain.LensVisual))
		assert.Equal(t, []string{
			"eng-sc-fb1-r1", "tester-ux-sc-fb1-r1", "tester-qa-sc-fb1-r1", "tester-test-sc-fb1-r1",
		}, rig.Fired())
		// The engineer could not know in advance, so it was told about demos.
		assert.Contains(t, rig.Prompt("eng-sc-fb1-r1"), "## "+agents.DemoEnvironmentTitle)
	})

	t.Run("visual review off: ui files change nothing", func(t *testing.T) {
		rig := fbSetup(t, script("visual-off"), nil)
		svSetDiff(rig, "head1", 0, "web/chat.html")
		assert.Same(t, rig.Sup, VisualRouter(rig.Loop, rig.Sup), "no router without the visual review")
		rig.pump(t, 6)
		th := rig.Thread()
		assert.Equal(t, domain.BeadStateApproved, th.State)
		assert.False(t, th.UserFacing)
		assert.NotContains(t, rig.Prompt("eng-sc-fb1-r1"), agents.DemoEnvironmentTitle)
	})
}

// --- pull request body -------------------------------------------------------

// TestStewardVisualPullRequestBody: the pull request of a user-facing bead
// gains a "Visual demo" section with the demo steps and the line naming
// `sc demo`, the marker auto-merge reads is intact, and a bead that is not
// user-facing gets no such section.
func TestStewardVisualPullRequestBody(t *testing.T) {
	bead := domain.Bead{ID: "sc-ui7", Title: "Group the reply actions", Type: domain.BeadTypeTask}
	req := gitx.PRRequest{
		Bead: bead, Run: "20261117-090000-ab12", Report: &domain.ImplReport{Summary: "grouped them", Demo: svDemo()},
		Verdicts:   []domain.Verdict{{Lens: domain.LensQA, Round: 1, Outcome: domain.VerdictApprove}, {Lens: domain.LensVisual, Round: 2, Outcome: domain.VerdictApprove}},
		Rounds:     2,
		UserFacing: true, Demo: svDemo(),
	}
	body := gitx.PRBody(req, "sc/sc-ui7-group-the-reply-actions", "main")

	m, ok := gitx.ParsePRMarker(body)
	require.True(t, ok, "the marker auto-merge's ownership check reads")
	assert.Equal(t, gitx.PRMarkerFields{Bead: "sc-ui7", Run: "20261117-090000-ab12", Branch: "sc/sc-ui7-group-the-reply-actions"}, m)
	assert.True(t, strings.HasPrefix(body, "<!-- swarm-cannon bead=sc-ui7 "), "the marker is still the first line")
	assert.True(t, strings.HasSuffix(body, "\n---\n"+gitx.PRMarker+"\n"), "the trailer is still the last line")

	i := strings.Index(body, "\n## Visual demo\n")
	require.GreaterOrEqual(t, i, 0, body)
	section := body[i:]
	section = section[:strings.Index(section[1:], "\n## ")+1]
	assert.Contains(t, section, "1. Open `/chat.html`.\n   Look for: One row of actions under the reply.")
	assert.Contains(t, section, "2. Open `/chat.html`. Open the More menu under the reply.")
	assert.Contains(t, section, "Notes: No sign-in needed.")
	assert.Contains(t, section, "Run `sc demo sc-ui7` to see it.")
	assert.Less(t, strings.Index(body, "## Implementation report"), i)
	assert.Greater(t, strings.Index(body, "## Review"), i)
	assert.Contains(t, body, "| visual | 2 | approve |")

	t.Run("user-facing without steps", func(t *testing.T) {
		r := req
		r.Demo = nil
		b := gitx.PRBody(r, "sc/sc-ui7", "main")
		assert.Contains(t, b, "## Visual demo\n\n_No demo steps were recorded._\n\nRun `sc demo sc-ui7` to see it.\n")
	})
	t.Run("not user-facing", func(t *testing.T) {
		r := req
		r.UserFacing, r.Demo = false, nil
		assert.NotContains(t, gitx.PRBody(r, "sc/sc-ui7", "main"), "Visual demo")
	})
	t.Run("the delivery carries the thread's demo to the pull request", func(t *testing.T) {
		h := newDeliveryHarness(t, true)
		demo := svDemo()
		demo.Steps[0].LookFor = "the actions, and no ghp_0123456789abcdef0123456789abcdef0123 anywhere"
		_, err := h.Deliver(context.Background(), DeliveryRequest{
			Bead: deliveryBead(domain.BeadStateApproved), UserFacing: true, Demo: demo,
		})
		require.NoError(t, err)
		require.Len(t, h.pr.calls, 1)
		got := h.pr.calls[0]
		assert.True(t, got.UserFacing)
		require.NotNil(t, got.Demo)
		assert.Len(t, got.Demo.Steps, 2)
		assert.NotContains(t, got.Demo.Steps[0].LookFor, "ghp_0123456789abcdef", "the demo is masked before it leaves the machine")
		assert.Contains(t, gitx.PRBody(got, "sc/sc-68s-add-retry", "main"), "Run `sc demo sc-68s` to see it.")
	})
}

// --- ammo ----------------------------------------------------------------------

// TestStewardVisualSpendsATesterSlot: a visual review is fired for its
// demand kind, spends a tester slot, is review work rather than background
// work, leaves the review width of its bead alone, and is held with the
// audits to steward.max_servers. The D-05 allocation is what it was.
func TestStewardVisualSpendsATesterSlot(t *testing.T) {
	visual := func(bead domain.BeadID) Demand {
		return Demand{Kind: DemandVisual, Bead: bead, Lens: domain.LensVisual, Round: 1, Task: events.TaskVisualReview}
	}
	gate := newSchedGate()
	src := &stewardDemands{}
	f := schedSetup(t, 10, SchedulerOptions{Work: src, Fire: gate, Servers: 2})
	eventually := func(what string, cond func() bool) {
		t.Helper()
		schedEventually(t, what, func() bool {
			f.Clock.Advance(time.Second)
			return cond()
		})
	}
	eventually("the loop to read the run's allocation", func() bool { return f.Sched.Caps().Ammo == 10 })
	caps := f.Sched.Caps()
	require.Equal(t, 3, caps.TestersPerBead(), "the review width is the three tester lenses")

	// Three testers and the visual lens on one bead, and two more visual
	// reviews and an audit elsewhere.
	for _, l := range domain.Lenses() {
		src.add(schedReview("sc-v1", l, 1))
	}
	src.add(visual("sc-v1"), visual("sc-v2"), visual("sc-v3"), auditDemand(1))
	eventually("the testers and two visual reviews to fire", func() bool {
		return gate.PeakByRole(domain.RoleTester) == 3 && gate.PeakByRole(domain.RoleSteward) == 2
	})
	for range 20 {
		f.Clock.Advance(time.Second)
		schedPause(time.Millisecond)
		st := f.Sched.Status()
		require.LessOrEqual(t, st.Live, caps.Ammo)
		require.LessOrEqual(t, st.ByRole[domain.RoleTester]+st.ByRole[domain.RoleSteward], caps.Testers)
	}
	assert.Equal(t, 2, gate.PeakByRole(domain.RoleSteward), "steward.max_servers: two served copies, the audit waits")
	var fired []Firing
	for _, fr := range gate.Firings() {
		if fr.Demand.Kind == DemandVisual {
			fired = append(fired, fr)
		}
		assert.NotEqual(t, DemandAudit, fr.Demand.Kind, "the audit has no server left")
	}
	require.Len(t, fired, 2)
	var ids []domain.AgentID
	for _, fr := range fired {
		assert.Equal(t, domain.RoleSteward, fr.Agent.Role)
		assert.Equal(t, domain.LensVisual, fr.Agent.Lens)
		ids = append(ids, fr.Agent.ID)
	}
	assert.ElementsMatch(t, []domain.AgentID{"steward-visual-sc-v1-r1", "steward-visual-sc-v2-r1"}, ids)
	assert.Equal(t, 3, f.Sched.Status().ByRole[domain.RoleTester], "the visual review does not take a tester's place on its bead")
	assert.Equal(t, uint64(len(gate.Firings())), f.Sched.Status().Fired, "a visual review is not background work")

	pushback := visual("sc-v1")
	pushback.Round, pushback.Task = 2, events.TaskEvaluatePushback
	pushback.Payload = FeedbackWork{Bead: "sc-v1", Round: 2, Lens: domain.LensVisual, Tester: agents.TesterModeEvaluatePushback}
	assert.Equal(t, domain.AgentID("steward-visual-sc-v1-r2-pushback"), mintAgentID(pushback, 1),
		"the steward's pushback evaluation is named the way a tester's is")
	gate.Open()
}

// --- resume --------------------------------------------------------------------

// svStored is what bd would hand a resumed run: every comment the loop
// wrote, encoded and parsed back the way the run reads them.
func svStored(t *testing.T, rig *fbRig) []beads.Message {
	t.Helper()
	var comments []beads.Comment
	for i, m := range rig.Messages.All() {
		body, err := beads.EncodeMessage(m.Payload)
		require.NoError(t, err)
		comments = append(comments, beads.Comment{ID: strings.Repeat("c", i+1), IssueID: fbBead, Author: m.Author, Text: body})
	}
	return beads.ParseMessages(comments)
}

// TestStewardVisualSurvivesAResume: a resumed run reads the visual lens's
// verdicts and the demo in force back from the bead's comments, and a bead
// killed after its testers approved but before the visual lens looked is
// not approved by the replay: it still owes the visual verdict.
func TestStewardVisualSurvivesAResume(t *testing.T) {
	t.Run("mid-thread", func(t *testing.T) {
		sc := fbScenario("visual-resume")
		fbSay(sc, "eng-sc-fb1-r1", svReport("grouped the reply actions", svDemo()))
		svTestersApprove(sc)
		item := fbItemAt("visual-r1-1", "More drops to a second row", "", domain.SeverityMajor, domain.ItemOpen)
		svSay(sc, "steward-visual-sc-fb1-r1", fbChanges("wraps on a phone", item))
		rig := svSetup(t, sc, &svServer{}, "web/chat.html")
		require.Equal(t, 1, rig.step(t))
		require.Equal(t, 4, rig.step(t))
		require.Equal(t, domain.BeadStateChangesRequested, rig.Thread().State)

		resumed, err := NewFeedback(rig.Opts)
		require.NoError(t, err)
		require.NoError(t, resumed.Restore(context.Background(), domain.Bead{
			ID: fbBead, Title: "make the retry loop terminate", State: domain.BeadStateChangesRequested, Round: 2,
		}, svStored(t, rig)))
		th, ok := resumed.Thread(fbBead)
		require.True(t, ok)
		assert.True(t, th.UserFacing)
		require.NotNil(t, th.Demo)
		assert.Equal(t, svDemo().Steps, th.Demo.Steps)
		assert.Equal(t, FeedbackAddressing, th.Phase)
		require.Len(t, th.Items, 1)
		assert.Equal(t, []domain.Lens{domain.LensVisual}, th.Items[0].Lenses)
		assert.NotContains(t, th.Approved, domain.LensVisual)
	})

	t.Run("killed before the visual lens looked", func(t *testing.T) {
		sc := fbScenario("visual-resume-owed")
		fbSay(sc, "eng-sc-fb1-r1", svReport("grouped the reply actions", svDemo()))
		svTestersApprove(sc)
		rig := svSetup(t, sc, &svServer{}, "web/chat.html")
		require.Equal(t, 1, rig.step(t))
		// The three testers answer; the steward's firing never happens.
		ds, err := rig.Loop.Demands(context.Background())
		require.NoError(t, err)
		for _, d := range ds {
			if d.Kind != DemandReview {
				continue
			}
			_, err := rig.Sup.Fire(context.Background(), Firing{
				Agent:  domain.Agent{ID: mintAgentID(d, 1), Role: d.Role(), Lens: d.Lens, Bead: d.Bead, StartedAt: fbEpoch},
				Demand: d, Run: rig.Run,
			})
			require.NoError(t, err)
		}
		require.Len(t, svVerdicts(rig, domain.LensQA), 1)

		moves := len(rig.Store.Moves())
		resumed, err := NewFeedback(rig.Opts)
		require.NoError(t, err)
		require.NoError(t, resumed.Restore(context.Background(), domain.Bead{
			ID: fbBead, Title: "make the retry loop terminate", State: domain.BeadStateInReview, Round: 1,
		}, svStored(t, rig)))
		th, ok := resumed.Thread(fbBead)
		require.True(t, ok)
		assert.Equal(t, domain.BeadStateInReview, th.State, "three approvals are not enough to approve a user-facing bead")
		assert.Equal(t, []domain.Lens{domain.LensVisual}, th.Reviewers)
		assert.Len(t, rig.Store.Moves(), moves, "the replay wrote no status")
	})
}
