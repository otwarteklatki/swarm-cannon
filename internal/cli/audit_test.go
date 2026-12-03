package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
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
)

// stewardAuditReport is what the scripted steward reports: one overloaded
// screen photographed at both default viewports, one finding, one bead.
func stewardAuditReport() domain.UXAudit {
	return domain.UXAudit{
		Commit:  "0000000",
		Summary: "Walked the reply journey at both viewports. The chat reply is overloaded.",
		Screens: []domain.UXScreen{{
			ID: "chat-reply", Title: "Chat", Flow: "Act on a reply", URL: "/chat.html",
			Purpose: "Read the reply and act on it.", VisibleActions: 14, Assessment: domain.UXOverloaded,
			Screenshots: []string{"01-chat-reply-1280x800.png", "02-chat-reply-390x844.png"},
		}},
		Findings: []domain.UXFinding{{
			ID: "F1", Screen: "chat-reply", Principle: domain.UXPrincipleChoiceOverload, Severity: domain.UXMajor,
			Evidence:    "12 text actions in two rows under every reply.",
			Screenshots: []string{"01-chat-reply-1280x800.png"},
		}},
		Beads: []domain.UXAuditBead{{
			Key: "reply-menus", Title: "Group the actions under a reply into three menus",
			Description: "The actions come from one component, the .actions block of chat.html.",
			Acceptance:  []string{"A reply shows at most four controls before a menu is opened"},
			Type:        domain.BeadTypeTask, Priority: 1, Size: domain.SizeM,
			Findings: []string{"F1"},
			Preserves: []domain.UXPreserve{
				{Capability: "Translate a reply", Now: "a link under every reply", After: "in the More menu under every reply"},
			},
		}},
		Rules: []domain.UXRule{{Surface: "Actions under a chat message", Rule: "At most four controls visible."}},
	}
}

// stewardAuditRule scripts the steward in a mock scenario: it saves the two
// screenshots its report names, the way a real one does through its
// browser, and answers with report.
func stewardAuditRule(sc *mock.Scenario, report any) *mock.Rule {
	return sc.Rule("steward", mock.Match{Role: string(domain.RoleSteward), Task: string(events.TaskAudit)}).
		Say("Walking the reply journey.").
		Screenshot("01-chat-reply-1280x800.png").
		Screenshot("02-chat-reply-390x844.png").
		Structured(report)
}

// stewardPlanReviewNote is the note the scripted steward puts on the
// product owner's bead when it reviews the plan.
const stewardPlanReviewNote = "Keep the notes file out of the chat screen; it is not a control."

// stewardPlanReviewRule scripts the steward's review of the product owner's
// plan: plan_review is on by default, so an autopilot run with the steward
// enabled reviews every plan before its beads are created.
func stewardPlanReviewRule(sc *mock.Scenario) *mock.Rule {
	return sc.Rule("steward-plan-review", mock.Match{Role: string(domain.RoleSteward), Task: string(events.TaskUXPlanReview)}).
		Say("Reading the plan.").
		Structured(domain.UXPlanReview{Outcome: domain.UXPlanApprove, Items: []domain.UXPlanReviewItem{{
			Bead: "notes", Action: domain.UXPlanNote, Issue: domain.UXIssueOther,
			Detail: "A notes file has no visible effect.", Instruction: stewardPlanReviewNote,
		}}})
}

// stewardAuditConfigure turns the steward on in a fixture repository: the
// app is the test's own helper, which serves the copy it is started in.
func stewardAuditConfigure(t *testing.T, repo *testutil.FixtureRepo, mode, pidFile, extra string) {
	t.Helper()
	repo.WriteFile(t, "docs/flows.md", "# Flows\n\n1. Open the chat and act on the reply.\n")
	repo.WriteFile(t, "chat.html", "<!doctype html><title>Chat</title><button>Copy</button>\n")
	configWriteFile(t, config.RepoConfigPath(repo.Dir), "[steward]\nenabled = true\nserve_command = "+
		strconvQuote(stewardDemoCommand(mode, pidFile))+"\nflows = [\"../docs/flows.md\"]\nui_paths = [\"*.html\"]\n"+extra)
	repo.Commit(t, "turn the UX steward on")
	repo.Git(t, "push", "-q", "origin", "HEAD")
}

// strconvQuote quotes s as a TOML basic string.
func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// TestStewardAuditFilesBeads is an autopilot run with the steward on, end
// to end, with the mock cartridge and nothing stubbed in between: sc copies
// the default branch, serves it, fires the steward, checks the report and
// files the bead under the run epic with the steward's label, the two
// criteria sc appends and what the bead must preserve. The event and the
// epic comment are there, and the app is stopped. The product owner's plan
// that made the epic was reviewed by the steward first (plan_review is on by
// default), through the supervisor, and the audit's bead was not.
func TestStewardAuditFilesBeads(t *testing.T) {
	env := runFireSetup(t, false)
	sc := runFireScenario()
	stewardAuditRule(sc, stewardAuditReport())
	stewardPlanReviewRule(sc)
	require.NoError(t, sc.WriteFile(env.Scenario))
	pidFile := filepath.Join(t.TempDir(), "app.pid")
	stewardAuditConfigure(t, env.Repo, "fixture", pidFile, "")
	head := env.Repo.Head(t)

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

	// The run plans, and the audit is fired once the plan has made the
	// run's epic: no audit has ever finished for this repository.
	require.Eventually(t, func() bool {
		select {
		case code := <-done:
			done <- code
			require.FailNowf(t, "the run ended by itself", "exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
		default:
		}
		return strings.Contains(stdout.String(), "UX audit 1 filed 1 bead (1 screen, 1 finding)")
	}, testutil.Patience(90*time.Second), 20*time.Millisecond, "stdout:\n%s\nstderr:\n%s", stdout, stderr)

	// The served app is stopped as soon as the audit is over, not when the
	// run is.
	stewardDemoGone(t, pidFile)
	require.Equal(t, 0, stop(), "stdout:\n%s\nstderr:\n%s", stdout, stderr)
	out := stdout.String()
	assert.Contains(t, out, "fired steward(mock) [audit, agent steward-audit-1]", "S1: the agent id")
	assert.Contains(t, out, "steward-audit-1 (steward) finished")
	assert.Contains(t, out, "fired steward(mock) [ux_plan_review, agent steward-plan-1]")
	assert.Contains(t, out, "UX plan review 1 approved the plan (1 note)")

	// The bead, as bd holds it.
	run, found, err := config.LatestRunID(env.Repo.Dir)
	require.NoError(t, err)
	require.True(t, found)
	runDir := config.RunDir(env.Repo.Dir, run.String())
	client := beads.New(env.Repo.Dir, beads.Options{})
	issues, err := client.ListRun(context.Background(), run, true)
	require.NoError(t, err)
	var epic, filed, planned *beads.Issue
	for i := range issues {
		is := &issues[i]
		switch {
		case is.Type == string(domain.BeadTypeEpic):
			epic = is
		case is.Title == "Group the actions under a reply into three menus":
			filed = is
		case is.Title == "Add a notes file":
			planned = is
		}
	}
	require.NotNil(t, epic, "the run epic")
	require.NotNil(t, planned, "the product owner's bead")
	require.NotNil(t, filed, "the steward's bead: %+v", issues)
	assert.Equal(t, epic.ID, filed.Parent, "under the run's epic")
	assert.Contains(t, filed.Labels, beads.RoleLabel(domain.RoleSteward))
	assert.NotContains(t, filed.Labels, beads.RoleLabel(domain.RolePO))
	assert.NotContains(t, planned.Labels, beads.RoleLabel(domain.RoleSteward))
	audit, ok := filed.Metadata.String(beads.MetaAudit)
	assert.True(t, ok)
	assert.Equal(t, "1", audit, "sc_audit: the number of the audit that filed it")
	assert.Equal(t, "- A reply shows at most four controls before a menu is opened\n- "+
		agents.AuditCriterionPreserves+"\n- "+agents.AuditCriterionDemo, filed.Acceptance)
	assert.Contains(t, filed.Description, "The actions come from one component")
	assert.Contains(t, filed.Description, "Preserves (nothing here may be removed, and each must stay reachable as described):\n\n"+
		"- Translate a reply. Now: a link under every reply. After: in the More menu under every reply.")
	assert.Contains(t, filed.Description, "- F1, major, choice_overload, on Chat (/chat.html): 12 text actions in two rows under every reply.")
	assert.Equal(t, domain.Priority(1), filed.Priority)
	assert.True(t, strings.HasSuffix(planned.Description, "\n\n"+agents.UXPlanNotePrefix+stewardPlanReviewNote),
		"the steward's note is on the product owner's bead: %q", planned.Description)
	assert.NotContains(t, filed.Description, agents.UXPlanNotePrefix, "an audit's beads are never plan-reviewed")

	// The audit on the epic, in the D-25 form.
	msgs, err := client.Messages(context.Background(), epic.ID)
	require.NoError(t, err)
	posted, ok := beads.LastMessage(msgs, domain.MessageUXAudit)
	require.True(t, ok, "the epic carries the audit: %+v", msgs)
	onEpic, ok := posted.UXAudit()
	require.True(t, ok)
	assert.Equal(t, head, onEpic.Commit, "the commit sc checked out, not the one the steward claimed")
	assert.Len(t, onEpic.Beads, 1)
	comments, err := client.Comments(context.Background(), epic.ID)
	require.NoError(t, err)
	var body string
	for _, c := range comments {
		if strings.Contains(c.Text, `"type": "ux_audit"`) {
			body = c.Text
		}
	}
	assert.True(t, strings.HasPrefix(body, "UX audit: 1 screen, 1 finding, 1 bead\n\n```json\n{\n  \"type\": \"ux_audit\","),
		"a headline and one fenced JSON block: %q", body)
	review, ok := beads.LastMessage(msgs, domain.MessageUXPlanReview)
	require.True(t, ok, "the epic carries the plan review: %+v", msgs)
	onEpicReview, ok := review.UXPlanReview()
	require.True(t, ok)
	assert.Equal(t, domain.UXPlanApprove, onEpicReview.Outcome)
	assert.Equal(t, domain.AgentID("steward-plan-1"), review.Agent)

	// The event, in the run's log.
	log, err := os.ReadFile(filepath.Join(runDir, "events.jsonl"))
	require.NoError(t, err)
	var finished events.UXAuditFinished
	for _, line := range strings.Split(strings.TrimSpace(string(log)), "\n") {
		if strings.Contains(line, `"kind":"ux_audit_finished"`) {
			ev, err := events.Unmarshal([]byte(line))
			require.NoError(t, err)
			var ok bool
			finished, ok = ev.(events.UXAuditFinished)
			require.True(t, ok, "%T", ev)
		}
	}
	assert.Equal(t, events.UXAuditFinished{
		Meta: finished.Meta, Audit: 1, Agent: "steward-audit-1", Outcome: events.UXAuditFiled,
		Commit: head, Screens: 1, Findings: 1, Beads: 1,
	}, finished)
	var reviewed []events.UXPlanReviewed
	for _, line := range strings.Split(strings.TrimSpace(string(log)), "\n") {
		if strings.Contains(line, `"kind":"ux_plan_reviewed"`) {
			ev, err := events.Unmarshal([]byte(line))
			require.NoError(t, err)
			e, ok := ev.(events.UXPlanReviewed)
			require.True(t, ok, "%T", ev)
			reviewed = append(reviewed, e)
		}
	}
	require.NotEmpty(t, reviewed)
	assert.Equal(t, events.UXPlanReviewed{
		Meta: reviewed[0].Meta, Round: 1, Agent: "steward-plan-1", Outcome: domain.UXPlanApprove, Notes: 1,
	}, reviewed[0])
	assert.FileExists(t, filepath.Join(runDir, "prompts", "steward-plan-1.md"), "fired through the supervisor")

	// The files beside the screenshots, and no copy left behind.
	auditDir := filepath.Join(runDir, orchestrator.UXDirName, orchestrator.AuditsDirName, "1")
	assert.FileExists(t, filepath.Join(auditDir, orchestrator.AuditShotsDirName, "01-chat-reply-1280x800.png"))
	assert.FileExists(t, filepath.Join(auditDir, orchestrator.AuditShotsDirName, "02-chat-reply-390x844.png"))
	assert.NoDirExists(t, filepath.Join(auditDir, orchestrator.AuditWorktreeDirName), "the copy of the default branch is gone")
	assert.NotContains(t, env.Repo.Git(t, "worktree", "list"), auditDir, "and git no longer knows it")
	var rec orchestrator.AuditRecord
	data, err := os.ReadFile(filepath.Join(auditDir, orchestrator.AuditJSONName))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &rec))
	assert.Equal(t, head, rec.Commit)
	assert.Equal(t, map[string]domain.BeadID{"reply-menus": filed.ID}, rec.Filed)
	assert.Equal(t, events.UXAuditFiled, rec.Outcome)
	md, err := os.ReadFile(filepath.Join(auditDir, orchestrator.AuditMarkdownName))
	require.NoError(t, err)
	for _, want := range []string{
		"# UX audit 1", "| Chat (`chat-reply`) | `/chat.html` | overloaded | 14 |",
		"### Group the actions under a reply into three menus (" + string(filed.ID) + ")",
		"- **Actions under a chat message**: At most four controls visible.",
	} {
		assert.Contains(t, string(md), want)
	}

	// What survives the run: when the repository was last audited, and of
	// which commit.
	state, err := orchestrator.LoadAuditState(orchestrator.AuditStatePath(config.StateDir(env.Repo.Dir)))
	require.NoError(t, err)
	require.NotNil(t, state.Last)
	assert.Equal(t, head, state.Last.Commit)
	assert.Equal(t, run, state.Last.Run)

	// And sc status says so.
	status, _, code := runFireExec(t, "status", "--repo", env.Repo.Dir)
	require.Equal(t, 0, code)
	assert.Contains(t, status, "steward: last audit ")
	assert.Contains(t, status, " filed 1 bead (1 screen, 1 finding)")
	assert.Contains(t, status, " plan review")

	// The audit's placement rules replaced the stored set, and sc status
	// says how many there are and where.
	rulesPath := orchestrator.PlacementRulesPath(config.StateDir(env.Repo.Dir))
	stored, err := orchestrator.LoadPlacementRules(rulesPath, nil)
	require.NoError(t, err)
	assert.Equal(t, stewardAuditReport().Rules, stored.Rules)
	assert.Equal(t, 1, stored.Audit)
	assert.Contains(t, status, "placement rules: 1 rule stored in "+rulesPath)

	// The steward's prompt, as it was fired: the app's address, the flows
	// and the dialog rule.
	fired, err := os.ReadFile(filepath.Join(runDir, "prompts", "steward-audit-1.md"))
	require.NoError(t, err)
	for _, want := range []string{
		"The product is running at http://127.0.0.1:", "1. Open the chat and act on the reply.",
		"dismiss it, unless the flow you are walking says to accept it", "1280x800, 390x844",
	} {
		assert.Contains(t, string(fired), want)
	}
}

// TestStewardAuditCommand is `sc audit`: one audit, reported, with nothing
// filed and nothing of the steward's state touched.
func TestStewardAuditCommand(t *testing.T) {
	setup := func(t *testing.T, mode string, report any) (env *runFireEnv, pidFile string) {
		t.Helper()
		env = runFireSetup(t, false)
		sc := runFireScenario()
		stewardAuditRule(sc, report)
		require.NoError(t, sc.WriteFile(env.Scenario))
		pidFile = filepath.Join(t.TempDir(), "app.pid")
		stewardAuditConfigure(t, env.Repo, mode, pidFile, "")
		prev := auditStamp
		auditStamp = func() string { return "20261116-120000" }
		t.Cleanup(func() { auditStamp = prev })
		return env, pidFile
	}
	untouched := func(t *testing.T, env *runFireEnv) {
		t.Helper()
		for _, args := range env.BD.ArgLists(t) {
			line := strings.Join(args, " ")
			for _, write := range []string{"create", "update", "close", "comment", "dep", "label"} {
				assert.NotContains(t, " "+line+" ", " "+write+" ", "sc audit wrote to bd: %s", line)
			}
		}
		assert.NoFileExists(t, orchestrator.AuditStatePath(config.StateDir(env.Repo.Dir)),
			"the steward's own state, which decides when a run audits, is not touched")
		assert.NoFileExists(t, orchestrator.PlacementRulesPath(config.StateDir(env.Repo.Dir)),
			"nor are the placement rules")
		assert.NoDirExists(t, filepath.Join(config.StateDir(env.Repo.Dir), "runs"), "and no run was started")
		assert.Equal(t, strings.TrimSpace(env.Repo.Dir+" "), strings.Fields(env.Repo.Git(t, "worktree", "list"))[0])
		assert.Len(t, strings.Split(strings.TrimSpace(env.Repo.Git(t, "worktree", "list")), "\n"), 1, "no copy is left registered")
		assert.Empty(t, env.Repo.Status(t), "nothing was written inside the repository")
	}

	t.Run("it reports the audit and files nothing", func(t *testing.T) {
		env, pidFile := setup(t, "fixture", stewardAuditReport())
		head := env.Repo.Head(t)
		dir := filepath.Join(config.StateDir(env.Repo.Dir), "audits", "20261116-120000")

		stdout, stderr, code := runFireExec(t, "audit", env.Repo.Dir)
		require.Equal(t, 0, code, "stdout:\n%s\nstderr:\n%s", stdout, stderr)
		assert.Equal(t, "UX audit of main at "+head[:12]+"\n\n"+
			"Walked the reply journey at both viewports. The chat reply is overloaded.\n\n"+
			"Screens\n"+
			"  overloaded  Chat (/chat.html): 14 visible actions\n\n"+
			"Findings\n"+
			"  F1  major  choice_overload  on chat-reply: 12 text actions in two rows under every reply.\n\n"+
			"Proposed beads (printed, not filed)\n"+
			"  1. Group the actions under a reply into three menus (answers F1)\n\n"+
			"report       "+filepath.Join(dir, "audit.md")+"\n"+
			"screenshots  "+filepath.Join(dir, "shots")+"\n", stdout)
		assert.Contains(t, stderr, "auditing "+env.Repo.Dir+": starting the app, then firing the steward on mock")

		// The same files a run's audit leaves, under the repository's
		// state directory.
		assert.FileExists(t, filepath.Join(dir, "shots", "01-chat-reply-1280x800.png"))
		assert.FileExists(t, filepath.Join(dir, "audit.md"))
		var rec orchestrator.AuditRecord
		data, err := os.ReadFile(filepath.Join(dir, "audit.json"))
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(data, &rec))
		assert.Equal(t, head, rec.Commit)
		assert.Empty(t, rec.Filed)
		assert.Empty(t, rec.Run)
		assert.Len(t, rec.Report.Beads, 1)
		assert.NoDirExists(t, filepath.Join(dir, "wt"))

		stewardDemoGone(t, pidFile)
		untouched(t, env)
	})

	t.Run("the placement rules in force are read, never replaced", func(t *testing.T) {
		env, _ := setup(t, "fixture", stewardAuditReport())
		path := orchestrator.PlacementRulesPath(config.StateDir(env.Repo.Dir))
		inForce := []domain.UXRule{{Surface: "Object page header", Rule: "Sharing goes in the side panel."}}
		require.NoError(t, orchestrator.SavePlacementRules(path, orchestrator.PlacementRulesFile{Audit: 7, Rules: inForce}))
		before, err := os.ReadFile(path)
		require.NoError(t, err)

		stdout, stderr, code := runFireExec(t, "audit", env.Repo.Dir)
		require.Equal(t, 0, code, "stdout:\n%s\nstderr:\n%s", stdout, stderr)
		fired, err := os.ReadFile(filepath.Join(config.StateDir(env.Repo.Dir), "audits", "20261116-120000", "prompts", "steward-audit.md"))
		require.NoError(t, err)
		assert.Contains(t, string(fired), "## UX placement rules")
		assert.Contains(t, string(fired), "- Object page header: Sharing goes in the side panel.")
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, string(before), string(after), "the audit's own rules are printed in its report, not stored")
	})

	t.Run("--json", func(t *testing.T) {
		env, _ := setup(t, "fixture", stewardAuditReport())
		stdout, stderr, code := runFireExec(t, "audit", "--repo", env.Repo.Dir, "--json")
		require.Equal(t, 0, code, "stdout:\n%s\nstderr:\n%s", stdout, stderr)
		var report AuditReport
		require.NoError(t, json.Unmarshal([]byte(stdout), &report), stdout)
		assert.Equal(t, env.Repo.Dir, report.Repo)
		assert.Equal(t, "mock", report.Cartridge)
		assert.Equal(t, filepath.Join(config.StateDir(env.Repo.Dir), "audits", "20261116-120000"), report.Dir)
		assert.Equal(t, env.Repo.Head(t), report.Audit.Commit)
		assert.Equal(t, "main", report.Audit.Branch)
		assert.Equal(t, []string{"1280x800", "390x844"}, report.Audit.Viewports)
		assert.Equal(t, "Group the actions under a reply into three menus", report.Audit.Report.Beads[0].Title)
		assert.Equal(t, domain.UXOverloaded, report.Audit.Report.Screens[0].Assessment)
		untouched(t, env)
	})

	t.Run("a report sc rejects produces no audit", func(t *testing.T) {
		// The steward names a screenshot it never took, on every attempt.
		bad := stewardAuditReport()
		bad.Screens[0].Screenshots = append(bad.Screens[0].Screenshots, "03-chat-reply-1280x800.png")
		env, pidFile := setup(t, "fixture", bad)
		stdout, stderr, code := runFireExec(t, "audit", env.Repo.Dir)
		require.Equal(t, 1, code, "stdout:\n%s\nstderr:\n%s", stdout, stderr)
		assert.Empty(t, stdout)
		assert.Contains(t, stderr, "sc: no audit was produced: ")
		assert.Contains(t, stderr, "screenshot 03-chat-reply-1280x800.png was never saved")
		assert.NoFileExists(t, filepath.Join(config.StateDir(env.Repo.Dir), "audits", "20261116-120000", "audit.json"))
		stewardDemoGone(t, pidFile)
		untouched(t, env)
	})

	t.Run("an app that never comes up produces no audit", func(t *testing.T) {
		env, pidFile := setup(t, "never", stewardAuditReport())
		configWriteFile(t, config.RepoConfigPath(env.Repo.Dir), "[steward]\nserve_command = "+
			strconvQuote(stewardDemoCommand("never", pidFile))+"\nserve_timeout = \"2s\"\nflows = [\"../docs/flows.md\"]\n")
		env.Repo.Commit(t, "an app that never listens")
		stdout, stderr, code := runFireExec(t, "audit", env.Repo.Dir)
		require.Equal(t, 1, code, "stdout:\n%s\nstderr:\n%s", stdout, stderr)
		assert.Empty(t, stdout)
		assert.Contains(t, stderr, "the serve command printed:\n  compiling assets\n  waiting for a database that is not there\n")
		assert.Contains(t, stderr, "sc: no audit was produced: the app did not come up: no 2xx from GET http://127.0.0.1:")
		stewardDemoGone(t, pidFile)
		untouched(t, env)
	})

	t.Run("what it needs before it starts anything", func(t *testing.T) {
		env, _ := setup(t, "fixture", stewardAuditReport())
		configWriteFile(t, config.RepoConfigPath(env.Repo.Dir), "[steward]\nserve_command = \"bin/serve\"\n")
		env.Repo.Commit(t, "no flows")
		_, stderr, code := runFireExec(t, "audit", env.Repo.Dir)
		require.Equal(t, 1, code)
		assert.Contains(t, stderr, "sc: "+ErrAuditNotConfigured.Error()+"; set them under [steward] in "+config.RepoConfigPath(env.Repo.Dir))

		// A cartridge that cannot be handed a browser is refused. With the
		// steward off, the refusal does not say it is enabled or suggest
		// turning it off; with it on, it uses the words a run uses.
		doctorAddCartridge(t, "cursor", "")
		configWriteFile(t, config.RepoConfigPath(env.Repo.Dir), "[steward]\nserve_command = \"bin/serve\"\nflows = [\"../docs/flows.md\"]\n\n[roles.steward]\ncartridge = \"cursor\"\n")
		env.Repo.Commit(t, "the steward on Cursor")
		_, stderr, code = runFireExec(t, "audit", env.Repo.Dir)
		require.Equal(t, 1, code)
		assert.Contains(t, stderr, `sc: sc audit needs a browser, but the UX steward's cartridge "cursor" cannot be given one: `+stewardBrowserFix+"\n")
		assert.NotContains(t, stderr, "is enabled")
		assert.NotContains(t, stderr, "steward.enabled")
		configWriteFile(t, config.RepoConfigPath(env.Repo.Dir), "[steward]\nenabled = true\nserve_command = \"bin/serve\"\nflows = [\"../docs/flows.md\"]\nui_paths = [\"*.html\"]\n\n[roles.steward]\ncartridge = \"cursor\"\n")
		env.Repo.Commit(t, "the steward on, on Cursor")
		_, stderr, code = runFireExec(t, "audit", env.Repo.Dir)
		require.Equal(t, 1, code)
		assert.Contains(t, stderr, `sc: the UX steward is enabled, but its cartridge "cursor" cannot be given a browser: `+stewardFix)

		// A flows file that is gone.
		configWriteFile(t, config.RepoConfigPath(env.Repo.Dir), "[steward]\nserve_command = \"bin/serve\"\nflows = [\"../docs/gone.md\"]\n")
		env.Repo.Commit(t, "a flows file that is not there")
		_, stderr, code = runFireExec(t, "audit", env.Repo.Dir)
		require.Equal(t, 1, code)
		assert.Contains(t, stderr, "sc: steward.flows: "+filepath.Join(env.Repo.Dir, "docs", "gone.md"))
		untouched(t, env)
	})

	t.Run("help", func(t *testing.T) {
		out, err := rootRun(t, "audit", "--help")
		require.NoError(t, err)
		rootGolden(t, "audit-help", out)
	})
}
