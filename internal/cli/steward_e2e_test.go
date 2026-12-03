package cli

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/beads"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/mock"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/events"
	"github.com/otwarteklatki/swarm-cannon/internal/orchestrator"
	"github.com/otwarteklatki/swarm-cannon/internal/testutil"
	"github.com/otwarteklatki/swarm-cannon/internal/testutil/uxfixture"
)

// The two tests in this file are one autopilot run on the UX fixture
// (testdata/ux-fixture) with the mock cartridge and nothing stubbed between
// sc and its agents: the same scenario fired once with the steward on and
// once with no [steward] table at all.

// stewardE2EShare is the product owner's bead the steward vetoes.
const stewardE2EShare = "Add a share button under every reply"

// stewardE2ENotes is the product owner's bead that goes through.
const stewardE2ENotes = "Add a notes file"

// stewardE2EPlan is the product owner's plan: one bead nobody sees and one
// that adds a control to the busiest screen of the fixture.
func stewardE2EPlan() domain.Plan {
	return domain.Plan{
		Brief: "Keep the workspace useful.",
		Beads: []domain.PlanBead{
			{
				Key: "notes", Title: stewardE2ENotes, Acceptance: runFireWork + " exists",
				Description: "Start the notes directory.", Priority: domain.PriorityDefault, Type: domain.BeadTypeTask,
			},
			{
				Key: "share", Title: stewardE2EShare, Acceptance: "A Share button under every reply copies a link to it",
				Description: "People want to send a reply to a colleague.\n\nPlacement: chat screen, the row of actions under every reply, beside Copy.",
				Priority:    domain.PriorityDefault, Type: domain.BeadTypeFeature,
			},
		},
	}
}

// stewardE2EVetoed is the steward's objection to the share bead, made at
// both reviews of the round, so the second one is the veto.
var stewardE2EVetoed = domain.UXPlanReviewItem{
	Bead: "share", Action: domain.UXPlanReviseBead, Issue: domain.UXIssueOverloadsSurface,
	Detail:      "The row under a reply already holds 12 actions in two rows.",
	Instruction: "Put sharing in the reply's More menu, or wait for the audit's grouping.",
}

// stewardE2EShots are the steward's screenshots of a visual review, one per
// default viewport.
var stewardE2EShots = []string{"01-chat-1280x800.png", "02-chat-390x844.png"}

// stewardE2EDemo is the engineer's visual demo for the audit's bead.
func stewardE2EDemo() *domain.Demo {
	return &domain.Demo{
		Steps: []domain.DemoStep{
			{Open: "/chat.html", LookFor: "One row of actions under the reply: Copy, Rewrite, Check and More."},
			{Open: "/chat.html", Do: "Open the More menu under the reply.", LookFor: "Translate, Save and Listen in the menu."},
		},
		Notes: "No sign-in.",
	}
}

// stewardE2EItem is the visual lens's one item in round 1.
func stewardE2EItem(status domain.ItemStatus) domain.FeedbackItem {
	return domain.FeedbackItem{
		ID: "visual-r1-1", Severity: domain.SeverityMajor, Title: "The action row wraps on a phone",
		Detail: "step 1 at 390x844: the four controls take two lines (targets_and_touch)",
		Status: status,
	}
}

// stewardE2EVisual scripts the steward's visual review of one round: it
// saves a screenshot per viewport and names them in its verdict.
func stewardE2EVisual(sc *mock.Scenario, round int, v domain.Verdict) {
	v.Screenshots = append([]string(nil), stewardE2EShots...)
	rule := sc.Rule("steward-visual-r"+strconv.Itoa(round), mock.Match{
		Role: string(domain.RoleSteward), Task: string(events.TaskVisualReview), Round: round,
	}).Say("Following the demo.")
	for _, s := range stewardE2EShots {
		rule = rule.Screenshot(s)
	}
	rule.Structured(v)
}

// stewardE2EScenario scripts every agent of both runs. Rules match in the
// order they are added, so the narrower ones come first.
func stewardE2EScenario() *mock.Scenario {
	sc := mock.NewScenario("the UX steward end to end")

	// The product owner: its plan, its one revision (the same plan again:
	// it does not agree), and nothing more after that.
	sc.Rule("po-revision", mock.Match{Role: string(domain.RolePO), Task: string(events.TaskPlan), PromptContains: "UX steward's objections"}).
		Once().Say("The share button is what people asked for.").Structured(stewardE2EPlan())
	sc.Rule("po-plan", mock.Match{Role: string(domain.RolePO), Task: string(events.TaskPlan)}).
		Once().Say("Two beads.").Structured(stewardE2EPlan())
	sc.Rule("po-idle", mock.Match{Role: string(domain.RolePO), Task: string(events.TaskPlan)}).
		Say("Nothing to add right now.").Structured(domain.Plan{Brief: "Keep the workspace useful.", Beads: []domain.PlanBead{}})

	// The steward: both reviews of the plan send the share bead back, the
	// audit files one bead and a set of placement rules, and the visual
	// lens sends the audit's bead back once and then approves it.
	sc.Rule("steward-plan-review", mock.Match{Role: string(domain.RoleSteward), Task: string(events.TaskUXPlanReview)}).
		Say("Reading the plan.").
		Structured(domain.UXPlanReview{Outcome: domain.UXPlanRevise, Items: []domain.UXPlanReviewItem{stewardE2EVetoed}})
	stewardAuditRule(sc, stewardAuditReport())
	stewardE2EVisual(sc, 1, domain.Verdict{
		Outcome: domain.VerdictChanges, Summary: "The menus work, but the row wraps on a phone.",
		Items: []domain.FeedbackItem{stewardE2EItem(domain.ItemOpen)},
	})
	stewardE2EVisual(sc, 2, domain.Verdict{
		Outcome: domain.VerdictApprove, Summary: "One row at every size, and every action is still there.",
		Items: []domain.FeedbackItem{stewardE2EItem(domain.ItemResolved)},
	})

	// The engineers: the audit's bead changes the chat screen and says how
	// to see it; the share bead (the inert run only) changes it too; the
	// notes bead adds a file nobody sees.
	sc.Rule("engineer-fix", mock.Match{Role: string(domain.RoleEngineer), Task: string(events.TaskAddressFeedback)}).
		Say("Moving Branch from here into More.").
		Write("chat.html", "<!doctype html><title>Chat</title><div class=\"actions\"><button>Copy</button><button>More</button></div>\n").
		Structured(agents.ResponseSet{Responses: []domain.Response{{
			ItemID: "visual-r1-1", Action: domain.ActionFixed, Rationale: "Rewrite and Check moved into More; one row at 390 px.",
		}}})
	sc.Rule("engineer-menus", mock.Match{Role: string(domain.RoleEngineer), Task: string(events.TaskImplement), PromptContains: stewardAuditReport().Beads[0].Title}).
		Say("Grouping the reply actions.").
		Write("chat.html", "<!doctype html><title>Chat</title><div class=\"actions\"><button>Copy</button><button>Rewrite</button><button>Check</button><button>More</button></div>\n").
		Structured(domain.ImplReport{
			Summary: "Grouped the twelve reply actions into Copy, Rewrite, Check and More.", FilesChanged: []string{"chat.html"},
			HowToVerify: "Open /chat.html.", Demo: stewardE2EDemo(),
		})
	sc.Rule("engineer-share", mock.Match{Role: string(domain.RoleEngineer), Task: string(events.TaskImplement), PromptContains: stewardE2EShare}).
		Say("Adding the share button.").
		Write("share.js", "export function share() {}\n").
		Structured(domain.ImplReport{Summary: "Added share.js.", FilesChanged: []string{"share.js"}, HowToVerify: "cat share.js"})
	sc.Rule("engineer-notes", mock.Match{Role: string(domain.RoleEngineer), Task: string(events.TaskImplement)}).
		Say("Adding the note.").
		Write(runFireWork, "the first note\n").
		Structured(domain.ImplReport{Summary: "Added " + runFireWork + ".", FilesChanged: []string{runFireWork}, HowToVerify: "ls " + runFireWork})

	sc.Rule("tester", mock.Match{Role: string(domain.RoleTester)}).
		Say("Reading the diff.").
		Structured(domain.Verdict{Outcome: domain.VerdictApprove, Summary: "Nothing to add."})
	sc.Otherwise("unscripted").
		Say("no rule matched this firing").
		Fail(mock.FailCrash, "the run fired an agent this scenario does not script")
	return sc
}

// stewardE2ERun is what one autopilot run of the scenario left behind.
type stewardE2ERun struct {
	env    *runFireEnv
	run    domain.RunID
	runDir string
	events []events.Event
	stdout string
}

// stewardE2EFire is one autopilot run of the scenario on the UX fixture,
// with the repository config body (empty: none), fired until want beads
// have closed and then stopped the way Ctrl-C stops it.
func stewardE2EFire(t *testing.T, repoConfig string, want int) *stewardE2ERun {
	t.Helper()
	env := runFireSetupWith(t, true, testutil.WithSource(uxfixture.Dir()))
	require.NoError(t, stewardE2EScenario().WriteFile(env.Scenario))
	if repoConfig != "" {
		configWriteFile(t, config.RepoConfigPath(env.Repo.Dir), repoConfig)
		env.Repo.Commit(t, "configure the run")
		env.Repo.Git(t, "push", "-q", "origin", "HEAD")
	}

	ctx, cancel := context.WithCancel(context.Background())
	stdout, stderr := &stewardLockedBuffer{}, &stewardLockedBuffer{}
	done := make(chan int, 1)
	go func() {
		done <- ExecuteContext(ctx, []string{env.Repo.Dir, "--headless", "--cartridge", "mock"}, stdout, stderr)
	}()
	stopped := false
	stop := func() int {
		if stopped {
			return 0
		}
		stopped = true
		cancel()
		select {
		case code := <-done:
			return code
		case <-time.After(testutil.Patience(60 * time.Second)):
			require.FailNow(t, "the run did not stop")
			return -1
		}
	}
	t.Cleanup(func() { stop() })

	r := &stewardE2ERun{env: env}
	require.Eventually(t, func() bool {
		select {
		case code := <-done:
			done <- code
			require.FailNowf(t, "the run ended by itself", "exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
		default:
		}
		run, found, err := config.LatestRunID(env.Repo.Dir)
		if err != nil || !found {
			return false
		}
		r.run, r.runDir = run, config.RunDir(env.Repo.Dir, run.String())
		return len(stewardE2EClosed(stewardE2EEvents(t, r.runDir, false))) >= want
	}, testutil.Patience(150*time.Second), 50*time.Millisecond, "stdout:\n%s\nstderr:\n%s", stdout, stderr)

	require.Equal(t, 0, stop(), "stdout:\n%s\nstderr:\n%s", stdout, stderr)
	r.events = stewardE2EEvents(t, r.runDir, true)
	r.stdout = stdout.String()
	return r
}

// stewardE2EEvents reads the run's event log. Before the run has stopped a
// line may be half written, so only a finished log is read strictly.
func stewardE2EEvents(t *testing.T, runDir string, strict bool) []events.Event {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, "events.jsonl"))
	if err != nil {
		if strict {
			require.NoError(t, err)
		}
		return nil
	}
	var out []events.Event
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		ev, err := events.Unmarshal([]byte(line))
		if err != nil {
			if strict {
				require.NoError(t, err, line)
			}
			continue
		}
		out = append(out, ev)
	}
	return out
}

// stewardE2EClosed are the beads the log saw close.
func stewardE2EClosed(evs []events.Event) map[domain.BeadID]bool {
	out := map[domain.BeadID]bool{}
	for _, ev := range evs {
		if e, ok := ev.(events.BeadStateChanged); ok && e.To == domain.BeadStateClosed {
			out[e.Bead] = true
		}
	}
	return out
}

// stewardE2EOf are the events of one type, in log order.
func stewardE2EOf[T events.Event](evs []events.Event) []T {
	var out []T
	for _, ev := range evs {
		if e, ok := ev.(T); ok {
			out = append(out, e)
		}
	}
	return out
}

// issues are the run's beads by title, the epic under "".
func (r *stewardE2ERun) issues(t *testing.T) map[string]beads.Issue {
	t.Helper()
	list, err := beads.New(r.env.Repo.Dir, beads.Options{}).ListRun(context.Background(), r.run, true)
	require.NoError(t, err)
	out := map[string]beads.Issue{}
	for _, is := range list {
		if is.Type == string(domain.BeadTypeEpic) {
			out[""] = is
			continue
		}
		out[is.Title] = is
	}
	return out
}

// prompt is the prompt sc filed for one agent.
func (r *stewardE2ERun) prompt(t *testing.T, agent string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(r.runDir, "prompts", agent+".md"))
	require.NoError(t, err, "the prompt of %s", agent)
	return string(data)
}

// stewardE2EConfig turns the steward on for the fixture: the app is the
// fixture's own file server (the test binary's helper, serving the copy it
// is started in), the journeys are the fixture's flows file, and every page
// and stylesheet is user-facing.
func stewardE2EConfig(pidFile string) string {
	return "[steward]\nenabled = true\nserve_command = " + strconvQuote(stewardDemoCommand("fixture", pidFile)) +
		"\nflows = [\"../flows.md\"]\nui_paths = [\"*.html\", \"*.css\"]\n"
}

// TestStewardE2E is the whole loop in one autopilot run: the product owner
// plans two beads and the steward vetoes one after a revision; an audit
// files one bead and a set of placement rules; the engineer prompt for that
// bead, fired later, carries the rules; and the bead, which changes a page,
// is sent back once by the visual lens and then approved and delivered. It
// is asserted from the run's events.jsonl and from bd.
func TestStewardE2E(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "app.pid")
	r := stewardE2EFire(t, stewardE2EConfig(pidFile), 2)
	evs := r.events
	issues := r.issues(t)

	// --- the plan: reviewed twice in its round, the share bead vetoed -----
	reviews := stewardE2EOf[events.UXPlanReviewed](evs)
	require.Len(t, reviews, 2, "one review, one revision, one more review, then the veto: %+v", reviews)
	assert.Equal(t, events.UXPlanReviewed{Meta: reviews[0].Meta, Round: 1, Revision: 0, Agent: "steward-plan-1",
		Outcome: domain.UXPlanRevise, ReviseItems: 1}, reviews[0])
	assert.Equal(t, events.UXPlanReviewed{Meta: reviews[1].Meta, Round: 1, Revision: 1, Agent: "steward-plan-1-r1",
		Outcome: domain.UXPlanRevise, ReviseItems: 1, Dropped: 1}, reviews[1])
	spawned := map[domain.AgentID]events.AgentSpawned{}
	for _, e := range stewardE2EOf[events.AgentSpawned](evs) {
		spawned[e.Agent.ID] = e
	}
	for _, id := range []domain.AgentID{"po-plan-1", "steward-plan-1", "po-plan-1-r1", "steward-plan-1-r1"} {
		assert.Contains(t, spawned, id, "fired through the supervisor")
	}
	assert.Contains(t, r.prompt(t, "po-plan-1"), "Placement:", "the product owner is told how to place a visible bead")
	revision := r.prompt(t, "po-plan-1-r1")
	assert.Contains(t, revision, "UX steward's objections")
	assert.Contains(t, revision, stewardE2EVetoed.Instruction)
	assert.Contains(t, r.stdout, "the UX steward vetoed 1 bead of plan round 1 after 1 revision")
	assert.NotContains(t, issues, stewardE2EShare, "the vetoed bead never reached bd")
	notes, ok := issues[stewardE2ENotes]
	require.True(t, ok, "the bead the steward let through: %v", issues)
	assert.Equal(t, string(domain.BeadStateClosed), notes.Status)
	assert.NotContains(t, notes.Labels, beads.RoleLabel(domain.RoleSteward))

	// --- the audit: one bead and a set of placement rules ----------------
	audits := stewardE2EOf[events.UXAuditFinished](evs)
	require.Len(t, audits, 1)
	assert.Equal(t, events.UXAuditFiled, audits[0].Outcome)
	assert.Equal(t, 1, audits[0].Beads)
	assert.Equal(t, domain.AgentID("steward-audit-1"), audits[0].Agent)
	menus, ok := issues[stewardAuditReport().Beads[0].Title]
	require.True(t, ok, "the audit's bead: %v", issues)
	assert.Contains(t, menus.Labels, beads.RoleLabel(domain.RoleSteward))
	n, ok := menus.Metadata.String(beads.MetaAudit)
	assert.True(t, ok)
	assert.Equal(t, "1", n)
	assert.Equal(t, issues[""].ID, menus.Parent, "under the run's epic")
	stored, err := orchestrator.LoadPlacementRules(orchestrator.PlacementRulesPath(config.StateDir(r.env.Repo.Dir)), nil)
	require.NoError(t, err)
	assert.Equal(t, stewardAuditReport().Rules, stored.Rules)

	// --- a later engineer prompt carries the rules ------------------------
	eng := r.prompt(t, "eng-"+string(menus.ID)+"-r1")
	assert.Contains(t, eng, "## "+agents.PlacementRulesTitle)
	assert.Contains(t, eng, "- Actions under a chat message: At most four controls visible.")
	assert.Contains(t, eng, "## "+agents.DemoEnvironmentTitle, "visual review is on: the engineer is told to make it showable")
	var auditAt, engAt time.Time
	for _, ev := range evs {
		switch e := ev.(type) {
		case events.UXAuditFinished:
			auditAt = e.Time
		case events.AgentSpawned:
			if e.Agent.ID == domain.AgentID("eng-"+string(menus.ID)+"-r1") {
				engAt = e.Time
			}
		}
	}
	assert.False(t, engAt.Before(auditAt), "the engineer was fired after the audit (%s, %s)", engAt, auditAt)

	// --- the visual lens sends it back once, then approves ----------------
	var visual []events.VerdictReceived
	for _, e := range stewardE2EOf[events.VerdictReceived](evs) {
		if e.Bead == menus.ID && e.Verdict.Lens == domain.LensVisual {
			visual = append(visual, e)
		}
	}
	require.Len(t, visual, 2, "%+v", visual)
	assert.Equal(t, 1, visual[0].Round)
	assert.Equal(t, domain.VerdictChanges, visual[0].Verdict.Outcome)
	assert.Equal(t, domain.AgentID("steward-visual-"+string(menus.ID)+"-r1"), visual[0].Agent)
	assert.Equal(t, 2, visual[1].Round)
	assert.Equal(t, domain.VerdictApprove, visual[1].Verdict.Outcome)
	assert.Equal(t, domain.AgentID("steward-visual-"+string(menus.ID)+"-r2"), visual[1].Agent)
	for _, round := range []string{"r1", "r2"} {
		for _, s := range stewardE2EShots {
			assert.FileExists(t, filepath.Join(r.runDir, orchestrator.UXDirName, orchestrator.VisualDirName, string(menus.ID), round, "shots", s))
		}
	}
	assert.Contains(t, r.prompt(t, "steward-visual-"+string(menus.ID)+"-r1"), "Open the More menu under the reply.",
		"the steward was given the engineer's demo")
	for _, e := range stewardE2EOf[events.VerdictReceived](evs) {
		if e.Bead == notes.ID {
			assert.NotEqual(t, domain.LensVisual, e.Verdict.Lens, "the notes bead changes no page")
		}
	}

	// --- and it is approved and delivered ---------------------------------
	var moves []domain.BeadState
	for _, e := range stewardE2EOf[events.BeadStateChanged](evs) {
		if e.Bead == menus.ID {
			moves = append(moves, e.To)
		}
	}
	assert.Contains(t, moves, domain.BeadStateChangesRequested)
	assert.Contains(t, moves, domain.BeadStateApproved)
	require.NotEmpty(t, moves)
	assert.Equal(t, domain.BeadStateClosed, moves[len(moves)-1])
	assert.Equal(t, string(domain.BeadStateClosed), menus.Status)
	approvedAfterChanges := false
	for i, m := range moves {
		if m == domain.BeadStateApproved {
			approvedAfterChanges = i > 0 && contains(moves[:i], domain.BeadStateChangesRequested)
		}
	}
	assert.True(t, approvedAfterChanges, "sent back before it was approved: %v", moves)
	body := stewardE2EPullRequest(t, r.env, string(menus.ID))
	assert.Contains(t, body, "## Visual demo")
	assert.Contains(t, body, "Run `sc demo "+string(menus.ID)+"` to see it.")

	// Every served copy of the app is gone.
	stewardDemoGone(t, pidFile)
}

// contains reports whether s holds v.
func contains[T comparable](s []T, v T) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// stewardE2EPullRequest is the body of the pull request sc opened for bead.
func stewardE2EPullRequest(t *testing.T, env *runFireEnv, bead string) string {
	t.Helper()
	entries, err := os.ReadDir(env.GH.Dir)
	require.NoError(t, err)
	var bodies []string
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "body.") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(env.GH.Dir, e.Name())) //nolint:gosec // the test's own shim directory
		require.NoError(t, err)
		if strings.Contains(string(data), bead) {
			return string(data)
		}
		bodies = append(bodies, string(data))
	}
	require.FailNowf(t, "no pull request for the bead", "%s: %d bodies:\n%s", bead, len(bodies), strings.Join(bodies, "\n---\n"))
	return ""
}

// TestStewardDisabledIsInert is the same scenario with no [steward] table:
// no steward is fired, no steward event kind is written, nothing is served
// or stored, and no prompt carries any of the steward's sections — the
// sections whose absence keeps every existing prompt golden as it was.
func TestStewardDisabledIsInert(t *testing.T) {
	r := stewardE2EFire(t, "", 2)
	evs := r.events
	issues := r.issues(t)

	// The plan went through as written: nobody reviewed it.
	for _, title := range []string{stewardE2ENotes, stewardE2EShare} {
		is, ok := issues[title]
		require.True(t, ok, "%s: %v", title, issues)
		assert.Equal(t, string(domain.BeadStateClosed), is.Status, title)
		assert.NotContains(t, is.Description, agents.UXPlanNotePrefix)
	}
	assert.NotContains(t, issues, stewardAuditReport().Beads[0].Title, "no audit filed anything")
	assert.Len(t, issues, 3, "the epic and the two planned beads: %v", issues)

	// No steward firing and no steward event kind.
	var kinds []string
	for _, ev := range evs {
		k := string(ev.Kind())
		if strings.HasPrefix(k, "ux_") && !contains(kinds, k) {
			kinds = append(kinds, k)
		}
		switch e := ev.(type) {
		case events.AgentSpawned:
			assert.NotEqual(t, domain.RoleSteward, e.Agent.Role, "%s", e.Agent.ID)
			assert.False(t, strings.HasPrefix(string(e.Agent.ID), "steward-"), "%s", e.Agent.ID)
		case events.VerdictReceived:
			assert.NotEqual(t, domain.LensVisual, e.Verdict.Lens, "%s", e.Agent)
		}
	}
	assert.Empty(t, kinds, "no steward event kind")
	for _, k := range []events.Kind{events.KindUXAuditFinished, events.KindUXPlanReviewed} {
		raw, err := os.ReadFile(filepath.Join(r.runDir, "events.jsonl"))
		require.NoError(t, err)
		assert.NotContains(t, string(raw), `"kind":"`+string(k)+`"`)
	}
	assert.NotContains(t, r.stdout, "steward")

	// Nothing served, shot or stored.
	assert.NoDirExists(t, filepath.Join(r.runDir, orchestrator.UXDirName))
	assert.NoDirExists(t, filepath.Join(config.StateDir(r.env.Repo.Dir), orchestrator.UXDirName))

	// No prompt carries a steward section. These are the only places a
	// prompt with the steward on differs from one with it off, so an
	// existing golden, rendered from a request with the steward off, does
	// not change.
	entries, err := os.ReadDir(filepath.Join(r.runDir, "prompts"))
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
		assert.False(t, strings.HasPrefix(e.Name(), "steward-"), e.Name())
		data, err := os.ReadFile(filepath.Join(r.runDir, "prompts", e.Name())) //nolint:gosec // the run's own prompt files
		require.NoError(t, err)
		p := string(data)
		for _, steward := range []string{
			"## " + agents.PlacementRulesTitle, "## " + agents.DemoEnvironmentTitle, agents.PlanPlacementParagraph,
			"UX steward",
		} {
			assert.NotContains(t, p, steward, "%s", e.Name())
		}
	}
	sort.Strings(names)
	assert.Contains(t, names, "po-plan-1.md")
	var engineers int
	for _, n := range names {
		if strings.HasPrefix(n, "eng-") {
			engineers++
		}
	}
	assert.Equal(t, 2, engineers, "one engineer per planned bead: %v", names)
}
