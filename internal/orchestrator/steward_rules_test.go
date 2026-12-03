package orchestrator

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/mock"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/structured"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/events"
)

// stewardRuleOfLength is a placement rule whose surface and rule together
// are n characters.
func stewardRuleOfLength(n int) domain.UXRule {
	const surface = "Reply actions" // 13 characters
	return domain.UXRule{Surface: surface, Rule: strings.Repeat("r", n-len(surface))}
}

// stewardRules is count rules of n characters each.
func stewardRules(count, n int) []domain.UXRule {
	out := make([]domain.UXRule, count)
	for i := range out {
		out[i] = stewardRuleOfLength(n)
	}
	return out
}

// stewardAuditWithRules is an audit sc otherwise accepts, carrying set, and
// a request whose shots directory holds its screenshots.
func stewardAuditWithRules(t *testing.T, set []domain.UXRule) (agents.AuditRequest, domain.UXAudit) {
	t.Helper()
	a := stewardReport()
	a.Rules = set
	dir := t.TempDir()
	require.NoError(t, stewardShoot(dir, a))
	return agents.AuditRequest{Run: "r", ShotsDir: dir, Viewports: []string{"1280x800", "390x844"}}, a
}

// stewardWarnings records what a placement rule reader warned about.
type stewardWarnings struct {
	mu   sync.Mutex
	msgs []string
}

func (w *stewardWarnings) warn(message string, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.msgs = append(w.msgs, message+": "+err.Error())
}

func (w *stewardWarnings) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.msgs)
}

// TestStewardPlacementRulesBounds holds a set of placement rules to its
// bounds — 40 rules, 300 characters a rule, 8 KiB a set — after the scrub
// and the masking a signals line gets, rejects an audit that breaks one
// like any other invalid audit, and never uses a stored set that breaks
// one.
func TestStewardPlacementRulesBounds(t *testing.T) {
	accepted := func(t *testing.T, set []domain.UXRule) {
		t.Helper()
		req, a := stewardAuditWithRules(t, set)
		require.NoError(t, agents.ValidateAudit(req, a))
	}
	rejected := func(t *testing.T, set []domain.UXRule, want string) {
		t.Helper()
		req, a := stewardAuditWithRules(t, set)
		err := agents.ValidateAudit(req, a)
		require.ErrorIs(t, err, agents.ErrAuditRejected)
		assert.Contains(t, err.Error(), want)

		// As a reply, it is retried with the reason quoted back.
		block, berr := mock.ResultBlock(a)
		require.NoError(t, berr)
		_, _, perr := agents.ParseAuditOutput(req, "Walked it.\n\n"+block)
		var pe *structured.ParseError
		require.ErrorAs(t, perr, &pe)
		assert.Contains(t, pe.Feedback(), want)
	}

	t.Run("an empty set is valid", func(t *testing.T) {
		accepted(t, nil)
		accepted(t, []domain.UXRule{})
	})
	t.Run("at most 40 rules", func(t *testing.T) {
		accepted(t, stewardRules(40, 100))
		rejected(t, stewardRules(41, 100), "there are 41 placement rules, the limit is 40")
	})
	t.Run("at most 300 characters a rule, its surface included", func(t *testing.T) {
		accepted(t, stewardRules(1, 300))
		rejected(t, stewardRules(1, 301), "placement rule 1 is 301 characters with its surface, the limit is 300")
		wide := domain.UXRule{Surface: "Réponse", Rule: strings.Repeat("é", 293)}
		accepted(t, []domain.UXRule{wide}) // 300 characters, 593 bytes
	})
	t.Run("at most 8 KiB a set, as the prompts render it", func(t *testing.T) {
		// 27 rules of 290 characters render to 27*294+26 = 7964 bytes, 30 to 8849.
		accepted(t, stewardRules(27, 290))
		rejected(t, stewardRules(30, 290), "the placement rules come to 8849 bytes, the limit is 8192")
	})
	t.Run("control characters are scrubbed before the bounds", func(t *testing.T) {
		r := stewardRuleOfLength(300)
		r.Rule = "\x07\x00" + r.Rule + "\x1f\x7f"
		accepted(t, []domain.UXRule{r})
		clean := agents.CleanPlacementRules(nil, []domain.UXRule{
			r, {Surface: "Reply\nactions", Rule: "Four\r\ncontrols,\tthen  More."},
		})
		assert.Equal(t, stewardRuleOfLength(300), clean[0])
		assert.Equal(t, domain.UXRule{Surface: "Reply actions", Rule: "Four controls, then More."}, clean[1],
			"a line break is a space, not a join")
		rejected(t, []domain.UXRule{{Surface: "Reply actions", Rule: "\x00\x01\x02"}},
			"placement rule 1 has an empty surface or rule once control characters are removed")
	})
	t.Run("secrets are masked before the bounds", func(t *testing.T) {
		token := "ghp_" + strings.Repeat("A1b2C3d4E5", 4)[:36]
		r := stewardRuleOfLength(270)
		r.Rule += " " + token // 307 characters as written
		accepted(t, []domain.UXRule{r})
		clean := agents.CleanPlacementRules(nil, []domain.UXRule{r})
		assert.NotContains(t, clean[0].Rule, token)
		assert.Contains(t, clean[0].Rule, "[REDACTED]")
	})

	t.Run("the store replaces the set whole and refuses a set over a bound", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, UXDirName, PlacementRulesFileName)
		assert.Equal(t, path, PlacementRulesPath(dir))
		empty, err := LoadPlacementRules(path, nil)
		require.NoError(t, err, "no file is an empty set")
		assert.Empty(t, empty.Rules)

		set := []domain.UXRule{{Surface: "Reply actions", Rule: "At most four visible."}}
		require.NoError(t, SavePlacementRules(path, PlacementRulesFile{Run: "r", Audit: 3, Commit: stewardSHA, Rules: set}))
		got, err := LoadPlacementRules(path, nil)
		require.NoError(t, err)
		assert.Equal(t, set, got.Rules)
		assert.Equal(t, 3, got.Audit)
		require.NoError(t, SavePlacementRules(path, PlacementRulesFile{Audit: 4}))
		got, err = LoadPlacementRules(path, nil)
		require.NoError(t, err)
		assert.Empty(t, got.Rules, "an accepted audit with no rules empties the set")
		entries, err := os.ReadDir(filepath.Dir(path))
		require.NoError(t, err)
		require.Len(t, entries, 1, "the replace is atomic: no temporary file is left beside it")

		// A set that breaks a bound on disk (a person edited it) is not
		// used, and the reader says so once.
		require.NoError(t, SavePlacementRules(path, PlacementRulesFile{Rules: stewardRules(41, 50)}))
		_, err = LoadPlacementRules(path, nil)
		require.ErrorContains(t, err, "the limit is 40")
		warned := &stewardWarnings{}
		reader := NewPlacementRuleReader(path, nil, warned.warn)
		assert.Empty(t, reader.Rules())
		assert.Empty(t, reader.Rules())
		assert.Equal(t, 1, warned.count(), "one warning for one problem")
		require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o600))
		assert.Empty(t, reader.Rules())
		assert.Equal(t, 2, warned.count(), "and one for the next")
		require.NoError(t, SavePlacementRules(path, PlacementRulesFile{Rules: set}))
		assert.Equal(t, set, reader.Rules())
	})

	t.Run("only an accepted audit replaces the set", func(t *testing.T) {
		f := stewardSetup(t, "", nil)
		require.NoError(t, f.Run.SetEpic("sc-epic"))
		path := f.Aud.opts.PlacementRulesPath
		kept := []domain.UXRule{{Surface: "Object page header", Rule: "Sharing goes in the side panel."}}
		require.NoError(t, SavePlacementRules(path, PlacementRulesFile{Rules: kept}))

		f.Steward.setNext(func(int, agents.AuditRequest) (domain.UXAudit, error) {
			return domain.UXAudit{}, fmt.Errorf("41 rules: %w", agents.ErrAuditRejected)
		})
		require.ErrorIs(t, f.fire(t, f.Aud), agents.ErrAuditRejected)
		got, err := LoadPlacementRules(path, nil)
		require.NoError(t, err)
		assert.Equal(t, kept, got.Rules, "a rejected audit leaves the set as it was")

		f.Steward.setNext(nil)
		f.Clock.Advance(DefaultMaxAuditBackoff)
		require.NoError(t, f.fire(t, f.Aud))
		got, err = LoadPlacementRules(path, nil)
		require.NoError(t, err)
		assert.Equal(t, stewardReport().Rules, got.Rules, "the accepted audit's set replaced it")
		assert.Equal(t, 2, got.Audit)
		assert.Equal(t, stewardSHA, got.Commit)
	})
}

// TestStewardPlacementRulesInPrompts: the set reaches exactly four kinds of
// prompt — the product owner's plan, an engineer implementing or answering
// feedback, a tester on the `ux` lens, and every steward firing (its audit
// and its review of a plan) — and no other; no
// prompt has the section when the set is empty or the steward is off; and
// the set is read for every firing, so one replaced mid-run reaches the
// next firing.
func TestStewardPlacementRulesInPrompts(t *testing.T) {
	setA := []domain.UXRule{{Surface: "Actions under a chat message", Rule: "Rule A: at most four controls visible."}}
	setB := []domain.UXRule{{Surface: "Object page header", Rule: "Rule B: sharing goes in the side panel."}}
	section := "## " + agents.PlacementRulesTitle
	store := func(t *testing.T, path string, set []domain.UXRule) {
		t.Helper()
		require.NoError(t, SavePlacementRules(path, PlacementRulesFile{Rules: set}))
	}

	t.Run("only the four kinds of prompt, through their requests, can carry them", func(t *testing.T) {
		// Every other prompt kind (arbitration, escalation, the plan
		// review judge, …) is built from a request with no field for them.
		fset := token.NewFileSet()
		files, err := filepath.Glob(filepath.Join("..", "agents", "*.go"))
		require.NoError(t, err)
		var carriers []string
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			parsed, err := parser.ParseFile(fset, file, nil, 0)
			require.NoError(t, err)
			ast.Inspect(parsed, func(n ast.Node) bool {
				spec, ok := n.(*ast.TypeSpec)
				if !ok {
					return true
				}
				st, ok := spec.Type.(*ast.StructType)
				if !ok {
					return true
				}
				for _, field := range st.Fields.List {
					for _, name := range field.Names {
						if name.Name == "PlacementRules" {
							carriers = append(carriers, spec.Name.Name)
						}
					}
				}
				return true
			})
		}
		sort.Strings(carriers)
		assert.Equal(t, []string{"AuditRequest", "EngineerRequest", "PlanRequest", "TesterRequest", "UXPlanReviewRequest",
			"VisualRequest"}, carriers)
	})

	t.Run("engineers and testers: the ux lens only, no conflict round, read per firing", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), UXDirName, PlacementRulesFileName)
		reader := NewPlacementRuleReader(path, nil, nil)
		item := fbItemAt("ux-r1-1", "twelve actions under the reply", "retry.go", domain.SeverityMajor, domain.ItemOpen)
		sc := fbScenario("placement-rules")
		fbSay(sc, "eng-sc-fb1-r1", fbReport("added the retry"))
		fbSay(sc, "tester-ux-sc-fb1-r1", fbChanges("too many actions", item))
		fbSay(sc, "tester-qa-sc-fb1-r1", fbApprove("fine"))
		fbSay(sc, "tester-test-sc-fb1-r1", fbApprove("covered"))
		fbSay(sc, "eng-sc-fb1-r2", fbResponses(domain.Response{ItemID: "ux-r1-1", Action: domain.ActionFixed, Rationale: "grouped them"}))
		resolved := item
		resolved.Status = domain.ItemResolved
		fbSay(sc, "tester-ux-sc-fb1-r2", fbSettled("grouped", resolved))
		fbSay(sc, "eng-sc-fb1-conflict", fbReport("rebased and kept both changes"))
		rig := fbSetup(t, sc, func(o *FeedbackOptions) {
			// The rig's context stands in for Conductor.BeadContext, which
			// reads the rules the same way (the next subtest).
			base := o.Context
			o.Context = func(ctx context.Context, id domain.BeadID) (FeedbackBeadContext, error) {
				bc, err := base(ctx, id)
				bc.PlacementRules = reader.Rules()
				return bc, err
			}
			o.ConflictResolved = func(context.Context, domain.BeadID) error { return nil }
		})

		store(t, path, setA)
		require.Equal(t, 1, rig.step(t))
		eng := rig.Prompt("eng-sc-fb1-r1")
		assert.Contains(t, fbSection(t, eng, agents.PlacementRulesTitle), agents.PlacementRulesForEngineer)
		assert.Contains(t, eng, "Rule A")

		// Replaced between two firings: the next firing has the new set.
		store(t, path, setB)
		require.Equal(t, 3, rig.step(t))
		ux := rig.Prompt("tester-ux-sc-fb1-r1")
		assert.Contains(t, fbSection(t, ux, agents.PlacementRulesTitle), agents.PlacementRulesForUXTester)
		assert.Contains(t, ux, "Rule B")
		assert.NotContains(t, ux, "Rule A")
		for _, other := range []string{"tester-qa-sc-fb1-r1", "tester-test-sc-fb1-r1"} {
			assert.NotContains(t, rig.Prompt(other), section, "%s: only the ux lens is given them", other)
		}

		rig.setDiff("head2", 24, 0.1)
		require.Equal(t, 1, rig.step(t))
		assert.Contains(t, fbSection(t, rig.PromptFor("eng-sc-fb1-r2", events.TaskAddressFeedback), agents.PlacementRulesTitle), "Rule B")
		require.Equal(t, 1, rig.step(t))
		assert.Contains(t, fbSection(t, rig.Prompt("tester-ux-sc-fb1-r2"), agents.PlacementRulesTitle), "Rule B")
		require.Equal(t, domain.BeadStateApproved, rig.Thread().State)

		// A rebase that conflicted is no time to move controls.
		pending := PendingConflict{
			Bead:  domain.Bead{ID: fbBead, Title: "make the retry loop terminate", State: domain.BeadStateInProgress},
			Round: 1, Attempt: 1, Agent: "eng-sc-fb1-conflict",
			Conflict: agents.EngineerConflict{Target: "main", Files: []string{"retry.go"}, Output: "CONFLICT (content): Merge conflict in retry.go"},
		}
		d := Demand{Kind: DemandImplement, Bead: fbBead, Round: 1, Task: events.TaskResolveConflict,
			Claim: ClaimRework, Agent: pending.Agent, Payload: pending}
		_, err := rig.Sup.Fire(context.Background(), Firing{
			Agent: domain.Agent{ID: pending.Agent, Role: domain.RoleEngineer, Bead: fbBead}, Demand: d, Run: rig.Run,
		})
		require.NoError(t, err)
		assert.NotContains(t, rig.Prompt("eng-sc-fb1-conflict"), section)
	})

	t.Run("the conductor reads them for every prompt context", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), UXDirName, PlacementRulesFileName)
		reader := NewPlacementRuleReader(path, nil, nil)
		bd := newGlueBD(glueIssue("sc-1", domain.BeadTypeTask, "in_progress", "add the retry"))
		rig := glueSetup(t, bd, ConductorOptions{PlacementRules: reader.Rules}, config.RunSettings{})
		store(t, path, setA)
		bc, err := rig.Cond.BeadContext(context.Background(), "sc-1")
		require.NoError(t, err)
		assert.Equal(t, setA, bc.PlacementRules)
		store(t, path, setB)
		bc, err = rig.Cond.BeadContext(context.Background(), "sc-1")
		require.NoError(t, err)
		assert.Equal(t, setB, bc.PlacementRules)
	})

	t.Run("the product owner's plan, read per firing", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), UXDirName, PlacementRulesFileName)
		reader := NewPlacementRuleReader(path, nil, nil)
		f := planningSetup(t, "", func(o *PlannerOptions) { o.PlacementRules = reader.Rules })
		plan := func() string {
			t.Helper()
			req, err := f.Planner.request(context.Background(), Firing{Agent: domain.Agent{ID: "po-plan-1", Role: domain.RolePO}})
			require.NoError(t, err)
			p, err := agents.PlanPrompt(req)
			require.NoError(t, err)
			return p.Text
		}
		store(t, path, setA)
		first := plan()
		assert.Contains(t, fbSection(t, first, agents.PlacementRulesTitle), agents.PlacementRulesForPlan)
		assert.Contains(t, first, "Rule A")
		store(t, path, setB)
		second := plan()
		assert.Contains(t, second, "Rule B")
		assert.NotContains(t, second, "Rule A")
	})

	t.Run("the steward, read per firing, and the set an audit stores reaches the next", func(t *testing.T) {
		f := stewardSetup(t, "", nil)
		require.NoError(t, f.Run.SetEpic("sc-epic"))
		path := f.Aud.opts.PlacementRulesPath
		store(t, path, setA)
		require.NoError(t, f.fire(t, f.Aud))
		first := f.Steward.last()
		assert.Equal(t, setA, first.PlacementRules)
		p, err := agents.AuditPrompt(first)
		require.NoError(t, err)
		assert.Contains(t, fbSection(t, p.Text, agents.PlacementRulesTitle), agents.PlacementRulesForAudit)
		assert.Contains(t, p.Text, "Rule A")

		// The audit's own set replaced the stored one; the next audit is
		// given that.
		next, err := f.Aud.request(context.Background(), Firing{Agent: domain.Agent{ID: "steward-audit-2", Role: domain.RoleSteward}}, 2)
		require.NoError(t, err)
		assert.Equal(t, stewardReport().Rules, next.PlacementRules)
	})

	t.Run("the steward's review of a plan, read per firing", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), UXDirName, PlacementRulesFileName)
		reader := NewPlacementRuleReader(path, nil, nil)
		f := uxReviewSetup(t, "", func(o *PlannerOptions) { o.PlacementRules = reader.Rules })
		f.Runner.setPlan(planningPlan("alpha"))
		store(t, path, setA)
		_, err := f.fire(t)
		require.NoError(t, err)
		store(t, path, setB)
		f.Runner.setPlan(planningPlan("beta"))
		_, err = f.fire(t)
		require.NoError(t, err)
		reqs := f.Review.requests()
		require.Len(t, reqs, 2)
		for i, want := range [][]domain.UXRule{setA, setB} {
			assert.Equal(t, want, reqs[i].PlacementRules)
			p, err := agents.UXPlanReviewPrompt(reqs[i])
			require.NoError(t, err)
			assert.Contains(t, fbSection(t, p.Text, agents.PlacementRulesTitle), agents.PlacementRulesForUXPlanReview)
			assert.Contains(t, p.Text, want[0].Rule)
		}
		p, err := agents.UXPlanReviewPrompt(reqs[1])
		require.NoError(t, err)
		assert.NotContains(t, p.Text, "Rule A", "the set replaced between two plans reached the next review")
	})

	t.Run("the steward's visual review, read per firing", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), UXDirName, PlacementRulesFileName)
		reader := NewPlacementRuleReader(path, nil, nil)
		sc := fbScenario("visual-placement")
		fbSay(sc, "eng-sc-fb1-r1", svReport("grouped the reply actions", svDemo()))
		svTestersApprove(sc)
		item := fbItemAt("visual-r1-1", "a fifth action under the reply", "", domain.SeverityMajor, domain.ItemOpen)
		svSay(sc, "steward-visual-sc-fb1-r1", fbChanges("against the rule", item))
		fbSay(sc, "eng-sc-fb1-r2", fbResponses(domain.Response{ItemID: "visual-r1-1", Action: domain.ActionFixed, Rationale: "moved it"}))
		resolved := item
		resolved.Status = domain.ItemResolved
		svSay(sc, "steward-visual-sc-fb1-r2", fbSettled("fine now", resolved))
		rig := svSetup(t, sc, &svServer{}, "web/chat.html")
		base := rig.Loop.opts.Context
		rig.Loop.opts.Context = func(ctx context.Context, id domain.BeadID) (FeedbackBeadContext, error) {
			bc, err := base(ctx, id)
			bc.PlacementRules = reader.Rules()
			return bc, err
		}

		store(t, path, setA)
		require.Equal(t, 1, rig.step(t))
		require.Equal(t, 4, rig.step(t))
		first := rig.Prompt("steward-visual-sc-fb1-r1")
		assert.Contains(t, fbSection(t, first, agents.PlacementRulesTitle), agents.PlacementRulesForVisual)
		assert.Contains(t, first, "Rule A")

		store(t, path, setB)
		svSetDiff(rig, "head2", 0.05, "web/chat.html")
		require.Equal(t, 1, rig.step(t))
		require.Equal(t, 1, rig.step(t))
		second := rig.Prompt("steward-visual-sc-fb1-r2")
		assert.Contains(t, second, "Rule B", "the set replaced between two firings reached the next")
		assert.NotContains(t, second, "Rule A")
	})

	t.Run("no section when the set is empty or the steward is off", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), UXDirName, PlacementRulesFileName)
		reader := NewPlacementRuleReader(path, nil, nil)
		for _, tc := range []struct {
			name    string
			stored  []domain.UXRule
			present bool
			source  func() []domain.UXRule
		}{
			{name: "no file", source: reader.Rules},
			{name: "an empty set", present: true, source: reader.Rules},
			// A run with the steward off has no reader, whatever is on disk.
			{name: "the steward is off", stored: setA, present: true},
		} {
			if tc.present {
				store(t, path, tc.stored)
			}
			on := planningSetup(t, "", func(o *PlannerOptions) { o.PlacementRules = tc.source })
			req, err := on.Planner.request(context.Background(), Firing{Agent: domain.Agent{ID: "po-plan-1", Role: domain.RolePO}})
			require.NoError(t, err)
			assert.Empty(t, req.PlacementRules, tc.name)
			p, err := agents.PlanPrompt(req)
			require.NoError(t, err)
			assert.NotContains(t, p.Text, section, tc.name)
		}

		// And the steward's own prompt, with no set stored yet.
		f := stewardSetup(t, "", nil)
		require.NoError(t, f.Run.SetEpic("sc-epic"))
		require.NoError(t, f.fire(t, f.Aud))
		p, err := agents.AuditPrompt(f.Steward.last())
		require.NoError(t, err)
		assert.NotContains(t, p.Text, section)

		// Every kind that can carry the section leaves it out for an empty set.
		for _, set := range [][]domain.UXRule{nil, {}} {
			_, ok := agents.PlacementRulesSection(set, agents.PlacementRulesForPlan)
			assert.False(t, ok)
		}
	})
}
