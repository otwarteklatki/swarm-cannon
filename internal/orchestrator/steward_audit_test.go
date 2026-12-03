package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/beads"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/mock"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/events"
	"github.com/otwarteklatki/swarm-cannon/internal/gitx"
	"github.com/otwarteklatki/swarm-cannon/internal/testutil"
)

// stewardSHA is the commit every fake audit is made of.
const stewardSHA = "3f2c9a1b7d0e4c5a6b7c8d9e0f1a2b3c4d5e6f70"

// stewardCopier is an AuditCopier with no git behind it: a copy is a
// directory, and the test can see whether it is still there.
type stewardCopier struct {
	mu      sync.Mutex
	adds    []string
	removes []string
	tipErr  error
	addErr  error
}

func (c *stewardCopier) Tip(context.Context) (gitx.DefaultTip, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return gitx.DefaultTip{Branch: "main", Ref: "origin/main", SHA: stewardSHA, Remote: true, Fetched: true}, c.tipErr
}

func (c *stewardCopier) Add(_ context.Context, path, _ string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.addErr != nil {
		return c.addErr
	}
	c.adds = append(c.adds, path)
	return os.MkdirAll(path, 0o700)
}

func (c *stewardCopier) Remove(_ context.Context, path string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removes = append(c.removes, path)
	return os.RemoveAll(path)
}

// left returns the copies that were made and are still on disk.
func (c *stewardCopier) left() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, p := range c.adds {
		if _, err := os.Stat(p); err == nil {
			out = append(out, p)
		}
	}
	return out
}

func (c *stewardCopier) added() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.adds)
}

// stewardServing is an AppServing with no process behind it.
type stewardServing struct {
	mu     sync.Mutex
	served []ServeRequest
	live   int
	stops  int
	err    error
}

func (s *stewardServing) Serve(_ context.Context, req ServeRequest) (*ServedApp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return nil, s.err
	}
	s.served = append(s.served, req)
	s.live++
	return NewServedApp("http://127.0.0.1:41234", 41234, "audit_0123456789", req.Kind, req.Dir, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.live--
		s.stops++
	}), nil
}

func (s *stewardServing) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

// counts returns how many copies were served, how many are still running
// and how many were stopped.
func (s *stewardServing) counts() (served, live, stops int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.served), s.live, s.stops
}

// stewardReport is a report sc accepts for viewports 1280x800 and 390x844:
// one overloaded screen, one finding, and as many beads as keys.
func stewardReport(keys ...string) domain.UXAudit {
	a := domain.UXAudit{
		Commit:  "0000000",
		Summary: "The chat reply is overloaded.",
		Screens: []domain.UXScreen{{
			ID: "chat-reply", Title: "Chat", Flow: "Act on a reply", URL: "/chat.html",
			Purpose: "Read the reply and act on it.", VisibleActions: 14, Assessment: domain.UXOverloaded,
			Screenshots: []string{"01-chat-reply-1280x800.png", "02-chat-reply-390x844.png"},
		}},
		Findings: []domain.UXFinding{{
			ID: "F1", Screen: "chat-reply", Principle: domain.UXPrincipleChoiceOverload, Severity: domain.UXMajor,
			Evidence: "12 text actions in two rows under every reply.", Screenshots: []string{"01-chat-reply-1280x800.png"},
		}},
		Beads: []domain.UXAuditBead{},
		Rules: []domain.UXRule{{Surface: "Actions under a chat message", Rule: "At most four controls visible."}},
	}
	for _, key := range keys {
		a.Beads = append(a.Beads, domain.UXAuditBead{
			Key: key, Title: "Tidy " + key, Acceptance: []string{"At most four controls before a menu is opened"},
			Priority: domain.PriorityDefault, Findings: []string{"F1"},
			Preserves: []domain.UXPreserve{{Capability: "Translate a reply", Now: "a link under every reply", After: "in the More menu"}},
		})
	}
	return a
}

// stewardShoot saves the screenshots a report names, the way the steward's
// browser does.
func stewardShoot(dir string, a domain.UXAudit) error {
	for _, name := range a.ScreenshotNames() {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("\x89PNG"), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// stewardRunner is an AuditRunner that answers without a cartridge. By
// default it photographs and returns stewardReport with one bead per audit.
type stewardRunner struct {
	mu    sync.Mutex
	reqs  []agents.AuditRequest
	next  func(n int, req agents.AuditRequest) (domain.UXAudit, error)
	block chan struct{}
}

func (r *stewardRunner) RunAudit(ctx context.Context, _ Firing, req agents.AuditRequest) (domain.UXAudit, agents.Transcript, error) {
	r.mu.Lock()
	r.reqs = append(r.reqs, req)
	n, next, block := len(r.reqs), r.next, r.block
	r.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return domain.UXAudit{}, agents.Transcript{}, ctx.Err()
		}
	}
	if next != nil {
		a, err := next(n, req)
		return a, agents.Transcript{}, err
	}
	a := stewardReport(fmt.Sprintf("audit-%d", req.Audit))
	if err := stewardShoot(req.ShotsDir, a); err != nil {
		return domain.UXAudit{}, agents.Transcript{}, err
	}
	return a, agents.Transcript{}, nil
}

func (r *stewardRunner) setNext(fn func(n int, req agents.AuditRequest) (domain.UXAudit, error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next = fn
}

func (r *stewardRunner) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.reqs)
}

func (r *stewardRunner) last() agents.AuditRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reqs[len(r.reqs)-1]
}

// stewardPoster records the audits posted on the epic.
type stewardPoster struct {
	mu    sync.Mutex
	posts []struct {
		Bead  domain.BeadID
		Actor string
		Msg   any
	}
}

func (p *stewardPoster) PostMessage(_ context.Context, id domain.BeadID, actor string, msg any) (beads.Message, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.posts = append(p.posts, struct {
		Bead  domain.BeadID
		Actor string
		Msg   any
	}{id, actor, msg})
	return beads.Message{}, nil
}

// stewardFixture is a planning fixture (an autopilot run on a fake clock)
// with the audit loop in it.
type stewardFixture struct {
	*planningFixture
	Aud       *Auditor
	Copier    *stewardCopier
	Serving   *stewardServing
	Steward   *stewardRunner
	Poster    *stewardPoster
	StatePath string
}

// stewardTable turns the steward on in the fixture's configuration: an
// audit every 2 closed beads and no sooner than an hour apart, at most 2
// beads each.
func stewardTable(t *testing.T, eff *config.Effective) {
	t.Helper()
	flows := filepath.Join(t.TempDir(), "flows.md")
	require.NoError(t, os.WriteFile(flows, []byte("1. Open the chat and act on the reply.\n"), 0o600))
	st := config.DefaultSteward()
	st.Enabled, st.ServeCommand, st.Flows, st.UIPaths = true, "bin/serve", []string{flows}, []string{"web/*"}
	st.AuditEvery, st.MaxBeadsPerAudit = 2, 2
	st.AuditMinInterval = config.NewDuration(time.Hour)
	eff.Steward = st
}

// stewardAuditor builds the audit loop of the fixture's run over fakes.
// brief is the run's brief; empty means autopilot.
func stewardSetup(t *testing.T, brief string, tune func(*config.Steward)) *stewardFixture {
	t.Helper()
	f := &stewardFixture{
		planningFixture: planningSetup(t, brief, nil),
		Copier:          &stewardCopier{}, Serving: &stewardServing{}, Steward: &stewardRunner{}, Poster: &stewardPoster{},
	}
	stewardTable(t, f.Eff)
	if tune != nil {
		tune(&f.Eff.Steward)
	}
	f.StatePath = filepath.Join(t.TempDir(), "ux", "state.json")
	f.Aud = f.auditor(t)
	// The scheduler serves both loops, the way a run wires them.
	f.Sched.opts.Work = WorkSources(f.Planner, f.Aud)
	f.Sched.opts.Fire = AuditRouter(f.Aud, PlanRouter(f.Planner, nil))
	return f
}

// auditor builds a new audit loop over the fixture's fakes and state file,
// as a resumed run would.
func (f *stewardFixture) auditor(t *testing.T) *Auditor {
	t.Helper()
	require.Same(t, f.Eff, f.Run.RunConfig().Effective, "the fixture's configuration is the run's")
	aud, err := NewAuditor(AuditorOptions{
		Config: f.Run.RunConfig(), Runner: f.Steward, Applier: f.Applier, Poster: f.Poster,
		Beads: f.Beads.source(), Serving: f.Serving, Copier: f.Copier, StatePath: f.StatePath,
		Now: f.Clock.Now, NoShim: true,
	})
	require.NoError(t, err)
	aud.Attach(f.Run)
	return aud
}

// fire carries out the audit the loop is offering, as the scheduler would.
func (f *stewardFixture) fire(t *testing.T, aud *Auditor) error {
	t.Helper()
	ds, err := aud.Demands(context.Background())
	require.NoError(t, err)
	require.Len(t, ds, 1, "no audit is due: %s", stewardWaiting(aud))
	_, err = aud.Fire(context.Background(), Firing{
		Agent: domain.Agent{ID: ds[0].Agent, Role: domain.RoleSteward}, Demand: ds[0], Run: f.Run,
		Update: func(domain.Agent) {},
	})
	return err
}

// stewardWaiting is what the loop says its next audit is waiting for.
func stewardWaiting(aud *Auditor) string {
	st, _ := aud.Status()
	return st.Waiting
}

// stewardDue reports whether the loop offers an audit now.
func stewardDue(t *testing.T, aud *Auditor) bool {
	t.Helper()
	ds, err := aud.Demands(context.Background())
	require.NoError(t, err)
	if len(ds) == 1 {
		assert.Equal(t, DemandAudit, ds[0].Kind)
		assert.Equal(t, events.TaskAudit, ds[0].FiringTask())
		assert.Equal(t, domain.RoleSteward, ds[0].Role())
	}
	return len(ds) == 1
}

// stewardBead is a bead the steward filed.
func stewardBead(id domain.BeadID, state domain.BeadState) domain.Bead {
	b := planningBead(id, state)
	b.Labels = []string{beads.RoleLabel(domain.RoleSteward)}
	return b
}

// TestStewardAuditCadence walks every condition an audit waits for, the
// back-off after a failed one, and what survives a resume.
func TestStewardAuditCadence(t *testing.T) {
	t.Run("only an autopilot run with the steward on makes audits", func(t *testing.T) {
		for name, f := range map[string]*stewardFixture{
			"the steward is off": stewardSetup(t, "", func(s *config.Steward) { s.Enabled = false }),
			"audit_every is 0":   stewardSetup(t, "", func(s *config.Steward) { s.AuditEvery = 0 }),
			"a brief run":        stewardSetup(t, "fix the header", nil),
		} {
			require.NoError(t, f.Run.SetEpic("sc-epic"))
			assert.False(t, stewardDue(t, f.Aud), name)
			_, shown := f.Aud.Status()
			assert.False(t, shown, "%s: there is nothing to show in sc status", name)
			assert.Empty(t, Vitals(f.Clock.Now(), nil, nil, nil).WithSteward(f.Aud).StewardLine(), name)
			assert.Zero(t, f.Beads.count(), "%s: the run's beads are not even listed", name)
		}
	})

	t.Run("the first audit waits only for the run's epic", func(t *testing.T) {
		f := stewardSetup(t, "", nil)
		assert.False(t, stewardDue(t, f.Aud))
		assert.Contains(t, stewardWaiting(f.Aud), "the run's first plan")

		require.NoError(t, f.Run.SetEpic("sc-epic"))
		ds, err := f.Aud.Demands(context.Background())
		require.NoError(t, err)
		require.Len(t, ds, 1, "no audit has ever finished for this repository")
		assert.Equal(t, domain.AgentID("steward-audit-1"), ds[0].Agent, "S1")
		assert.Equal(t, ClaimNone, ds[0].Claim)
		assert.Empty(t, stewardWaiting(f.Aud))
		assert.Equal(t, "steward: no audit yet · next audit is due",
			Vitals(f.Clock.Now(), nil, nil, nil).WithSteward(f.Aud).StewardLine())
	})

	t.Run("after one, the interval and the closed beads", func(t *testing.T) {
		f := stewardSetup(t, "", nil)
		require.NoError(t, f.Run.SetEpic("sc-epic"))
		f.Beads.set(planningBead("sc-1", domain.BeadStateClosed), planningBead("sc-2", domain.BeadStateOpen))
		require.NoError(t, f.fire(t, f.Aud))
		finished := f.Clock.Now()

		// Enough beads closed, not enough time.
		f.Beads.set(planningBead("sc-1", domain.BeadStateClosed), planningBead("sc-2", domain.BeadStateClosed),
			planningBead("sc-3", domain.BeadStateClosed), planningBead("sc-9", domain.BeadStateOpen))
		f.Clock.Advance(time.Hour - time.Second)
		assert.False(t, stewardDue(t, f.Aud), "one second short of audit_min_interval")
		assert.Contains(t, stewardWaiting(f.Aud), "steward.audit_min_interval")
		assert.Contains(t, stewardWaiting(f.Aud), finished.Add(time.Hour).UTC().Format(time.RFC3339))

		// Enough time and enough beads: sc-1 was closed before the last
		// audit, sc-2 and sc-3 since.
		f.Clock.Advance(time.Second)
		assert.True(t, stewardDue(t, f.Aud))

		// Enough time, not enough beads.
		f.Beads.set(planningBead("sc-1", domain.BeadStateClosed), planningBead("sc-2", domain.BeadStateClosed),
			planningBead("sc-9", domain.BeadStateOpen))
		f.Clock.Advance(auditBeadsEvery)
		assert.False(t, stewardDue(t, f.Aud), "one bead has closed since the last audit; audit_every is 2")
		assert.Contains(t, stewardWaiting(f.Aud), "1 more closed beads (1 of 2 since the last audit")

		// The run epic closing is not a work bead closing.
		epic := planningBead("sc-epic", domain.BeadStateClosed)
		epic.Type = domain.BeadTypeEpic
		f.Beads.set(planningBead("sc-1", domain.BeadStateClosed), planningBead("sc-2", domain.BeadStateClosed), epic)
		f.Clock.Advance(auditBeadsEvery)
		assert.False(t, stewardDue(t, f.Aud))

		// The second audit is audit 2, and it is told what closed.
		f.Beads.set(planningBead("sc-1", domain.BeadStateClosed), planningBead("sc-2", domain.BeadStateClosed),
			planningBead("sc-3", domain.BeadStateClosed))
		f.Clock.Advance(auditBeadsEvery)
		require.NoError(t, f.fire(t, f.Aud))
		req := f.Steward.last()
		assert.Equal(t, 2, req.Audit)
		assert.Equal(t, domain.AgentID("steward-audit-2"), req.AgentID)
		assert.Equal(t, []string{"sc-2", "sc-3"}, req.ClosedSince, "the titles of what closed since the last audit")
		assert.Contains(t, req.Previous, "Audit 1 of commit "+stewardSHA)
		assert.Contains(t, req.Previous, "12 text actions in two rows")
		assert.False(t, stewardDue(t, f.Aud), "and the count starts again")
	})

	t.Run("the steward's own open beads hold the next audit back", func(t *testing.T) {
		f := stewardSetup(t, "", nil) // max_beads_per_audit is 2, so the bound is 4
		require.NoError(t, f.Run.SetEpic("sc-epic"))
		work := []domain.Bead{
			planningBead("sc-1", domain.BeadStateOpen), planningBead("sc-2", domain.BeadStateInProgress),
			planningBead("sc-3", domain.BeadStateOpen), planningBead("sc-4", domain.BeadStateOpen),
			planningBead("sc-5", domain.BeadStateOpen),
		}
		four := []domain.Bead{
			stewardBead("sc-a", domain.BeadStateOpen), stewardBead("sc-b", domain.BeadStateInReview),
			stewardBead("sc-c", domain.BeadStateNeedsHuman), stewardBead("sc-d", domain.BeadStateFailed),
		}
		f.Beads.set(append(append([]domain.Bead(nil), work...), four...)...)
		assert.False(t, stewardDue(t, f.Aud), "four of the steward's beads are not closed, whatever state they are in")
		assert.Contains(t, stewardWaiting(f.Aud), "4 of its own beads are still not closed (the limit is 4")

		four[0].State = domain.BeadStateClosed
		f.Beads.set(append(append([]domain.Bead(nil), work...), four...)...)
		f.Clock.Advance(auditBeadsEvery)
		assert.True(t, stewardDue(t, f.Aud), "three: any number of other open beads does not count")
	})

	t.Run("the run's beads are not listed on every tick", func(t *testing.T) {
		f := stewardSetup(t, "", nil)
		require.NoError(t, f.Run.SetEpic("sc-epic"))
		for range 50 {
			require.True(t, stewardDue(t, f.Aud))
			f.Clock.Advance(100 * time.Millisecond)
		}
		assert.Equal(t, 1, f.Beads.count(), "five seconds of ticks, one listing")
	})

	t.Run("a failed audit backs off, doubling, and never fails the run", func(t *testing.T) {
		f := stewardSetup(t, "", nil)
		require.NoError(t, f.Run.SetEpic("sc-epic"))
		boom := errors.New("the model fell over")
		f.Steward.setNext(func(int, agents.AuditRequest) (domain.UXAudit, error) { return domain.UXAudit{}, boom })

		wait := time.Hour // audit_min_interval
		for n := 1; n <= 7; n++ {
			err := f.fire(t, f.Aud)
			require.ErrorIs(t, err, boom)
			st, _ := f.Aud.Status()
			assert.Equal(t, n, st.Failures)
			assert.Equal(t, f.Clock.Now().Add(wait), st.NextAt, "failure %d waits %s", n, wait)
			assert.Contains(t, st.LastError, "the model fell over")
			assert.Equal(t, events.UXAuditFailed, st.LastOutcome)

			f.Clock.Advance(wait - time.Second)
			assert.False(t, stewardDue(t, f.Aud), "failure %d: one second short of %s", n, wait)
			assert.Contains(t, stewardWaiting(f.Aud), "backing off until")
			f.Clock.Advance(time.Second)
			require.True(t, stewardDue(t, f.Aud), "failure %d: the back-off is over", n)
			wait = min(2*wait, DefaultMaxAuditBackoff)
		}
		assert.Equal(t, DefaultMaxAuditBackoff, wait, "1h, 2h, 4h, 8h, 16h, then 24h for good")
		assert.Equal(t, PhaseNew, f.Run.Phase(), "seven failed audits and the run is what it was")

		// A rejected report counts the same way and says what it is.
		f.Steward.setNext(func(int, agents.AuditRequest) (domain.UXAudit, error) {
			return domain.UXAudit{}, fmt.Errorf("unusable reply: %w", agents.ErrAuditRejected)
		})
		require.ErrorIs(t, f.fire(t, f.Aud), agents.ErrAuditRejected)
		st, _ := f.Aud.Status()
		assert.Equal(t, 8, st.Failures)
		assert.Equal(t, events.UXAuditRejected, st.LastOutcome)
		assert.Equal(t, f.Clock.Now().Add(DefaultMaxAuditBackoff), st.NextAt)

		// One that works clears it.
		f.Steward.setNext(nil)
		f.Clock.Advance(DefaultMaxAuditBackoff)
		require.NoError(t, f.fire(t, f.Aud))
		st, _ = f.Aud.Status()
		assert.Zero(t, st.Failures)
		assert.True(t, st.NextAt.IsZero())
		assert.Empty(t, st.LastError)
		assert.Equal(t, events.UXAuditFiled, st.LastOutcome)
		assert.Equal(t, 9, st.Audits)
	})

	t.Run("a stop mid-audit earns no back-off", func(t *testing.T) {
		f := stewardSetup(t, "", nil)
		require.NoError(t, f.Run.SetEpic("sc-epic"))
		f.Steward.block = make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := f.Aud.Fire(ctx, Firing{
				Agent: domain.Agent{ID: "steward-audit-1", Role: domain.RoleSteward}, Demand: auditDemand(1), Run: f.Run,
			})
			done <- err
		}()
		planningEventually(t, "the audit to be under way", func() bool { return f.Steward.count() == 1 })
		st, _ := f.Aud.Status()
		assert.True(t, st.Running)
		ds, err := f.Aud.Demands(context.Background())
		require.NoError(t, err)
		require.Len(t, ds, 1, "a running audit is still outstanding work")
		assert.Equal(t, auditDemand(1).Key(), ds[0].Key(), "under the same key, so the scheduler never fires two")

		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		st, _ = f.Aud.Status()
		assert.Zero(t, st.Failures, "the run stopping says nothing about whether an audit can work")
		assert.True(t, st.NextAt.IsZero())
		assert.False(t, st.Running)
		_, live, stops := f.Serving.counts()
		assert.Zero(t, live)
		assert.Equal(t, 1, stops)
		assert.Empty(t, f.Copier.left())
	})

	t.Run("everything survives a resume", func(t *testing.T) {
		f := stewardSetup(t, "", nil)
		require.NoError(t, f.Run.SetEpic("sc-epic"))
		f.Beads.set(planningBead("sc-1", domain.BeadStateClosed))
		require.NoError(t, f.fire(t, f.Aud))
		finished := f.Clock.Now()

		// The process is gone; a new one reads the same files.
		resumed := f.auditor(t)
		st, shown := resumed.Status()
		require.True(t, shown)
		assert.Equal(t, finished, st.LastAt.UTC())
		assert.Equal(t, events.UXAuditFiled, st.LastOutcome)
		assert.Equal(t, 1, st.Screens)
		assert.Equal(t, 1, st.Findings)
		assert.Equal(t, 1, st.Beads)

		f.Beads.set(planningBead("sc-1", domain.BeadStateClosed), planningBead("sc-2", domain.BeadStateClosed),
			planningBead("sc-3", domain.BeadStateClosed))
		f.Clock.Advance(time.Hour - time.Second)
		assert.False(t, stewardDue(t, resumed), "the interval is counted from the audit the earlier process finished")
		f.Clock.Advance(time.Second)
		ds, err := resumed.Demands(context.Background())
		require.NoError(t, err)
		require.Len(t, ds, 1)
		assert.Equal(t, domain.AgentID("steward-audit-2"), ds[0].Agent, "the numbering goes on from the directories on disk")

		// A back-off survives too.
		f.Steward.setNext(func(int, agents.AuditRequest) (domain.UXAudit, error) { return domain.UXAudit{}, errors.New("boom") })
		require.Error(t, f.fire(t, resumed))
		again := f.auditor(t)
		assert.False(t, stewardDue(t, again))
		st, _ = again.Status()
		assert.Equal(t, 1, st.Failures)
		assert.Equal(t, f.Clock.Now().Add(time.Hour), st.NextAt.UTC())
		assert.Equal(t, finished, st.LastAt.UTC(), "the last audit that finished is still the first one")
		f.Clock.Advance(time.Hour)
		ds, err = again.Demands(context.Background())
		require.NoError(t, err)
		require.Len(t, ds, 1)
		assert.Equal(t, domain.AgentID("steward-audit-3"), ds[0].Agent)

		// The file is the documented one: time and commit of the last
		// finished audit.
		onDisk, err := LoadAuditState(f.StatePath)
		require.NoError(t, err)
		require.NotNil(t, onDisk.Last)
		assert.Equal(t, stewardSHA, onDisk.Last.Commit)
		assert.Equal(t, finished, onDisk.Last.At.UTC())
		assert.Equal(t, []domain.BeadID{"sc-1"}, onDisk.Last.Closed)

		// A new run of the same repository starts from the same file, and
		// its own closed beads all count as closed since.
		assert.Equal(t, filepath.Join(config.StateDir(f.Repo), "ux", "state.json"), AuditStatePath(config.StateDir(f.Repo)))
	})

	t.Run("a state file that cannot be read is a repository never audited", func(t *testing.T) {
		f := stewardSetup(t, "", nil)
		require.NoError(t, f.Run.SetEpic("sc-epic"))
		require.NoError(t, os.MkdirAll(filepath.Dir(f.StatePath), 0o700))
		require.NoError(t, os.WriteFile(f.StatePath, []byte("{not json"), 0o600))
		assert.True(t, stewardDue(t, f.auditor(t)))
	})
}

// TestStewardAuditCleansUpOnEveryExit is the promise about the two things
// an audit starts: the app is stopped and the copy of the default branch is
// removed on every way out.
func TestStewardAuditCleansUpOnEveryExit(t *testing.T) {
	boom := errors.New("boom")
	for name, tc := range map[string]struct {
		prepare func(c *stewardCopier, s *stewardServing)
		fire    AuditFire
		ctx     func() (context.Context, context.CancelFunc)
		timeout time.Duration
		check   func(t *testing.T, out AuditOutput, err error)
		served  int
	}{
		"an accepted report": {
			fire: func(_ context.Context, req agents.AuditRequest) (domain.UXAudit, agents.Transcript, error) {
				return stewardReport("a"), agents.Transcript{}, stewardShoot(req.ShotsDir, stewardReport("a"))
			},
			served: 1,
			check: func(t *testing.T, out AuditOutput, err error) {
				require.NoError(t, err)
				assert.Equal(t, stewardSHA, out.Audit.Commit, "the commit is the one sc checked out, whatever the report says")
				assert.Equal(t, stewardSHA, out.Request.Commit)
				assert.Equal(t, "http://127.0.0.1:41234", out.Request.BaseURL)
				assert.Equal(t, filepath.Join(filepath.Dir(out.ShotsDir), AuditWorktreeDirName), out.Request.Workdir)
				assert.False(t, out.Request.Since.IsZero())
				assert.FileExists(t, filepath.Join(out.ShotsDir, "01-chat-reply-1280x800.png"), "the screenshots stay")
			},
		},
		"a rejected report": {
			fire: func(context.Context, agents.AuditRequest) (domain.UXAudit, agents.Transcript, error) {
				return domain.UXAudit{}, agents.Transcript{}, fmt.Errorf("bad output: %w", agents.ErrAuditRejected)
			},
			served: 1,
			check: func(t *testing.T, _ AuditOutput, err error) {
				require.ErrorIs(t, err, agents.ErrAuditRejected)
				var ae *AuditError
				require.ErrorAs(t, err, &ae)
				assert.Equal(t, AuditStageFire, ae.Stage)
			},
		},
		"a session that fails": {
			fire: func(context.Context, agents.AuditRequest) (domain.UXAudit, agents.Transcript, error) {
				return domain.UXAudit{}, agents.Transcript{}, boom
			},
			served: 1,
			check:  func(t *testing.T, _ AuditOutput, err error) { require.ErrorIs(t, err, boom) },
		},
		"an app that never comes up": {
			prepare: func(_ *stewardCopier, s *stewardServing) {
				s.err = &ServeError{Command: "bin/serve", Reason: "no 2xx from GET http://127.0.0.1:41234/ within 10m0s"}
			},
			fire: func(context.Context, agents.AuditRequest) (domain.UXAudit, agents.Transcript, error) {
				panic("the steward is not fired at an app that is not there")
			},
			check: func(t *testing.T, _ AuditOutput, err error) {
				var se *ServeError
				require.ErrorAs(t, err, &se)
				var ae *AuditError
				require.ErrorAs(t, err, &ae)
				assert.Equal(t, AuditStageServe, ae.Stage)
				assert.Contains(t, err.Error(), "could not start the app to audit: ")
			},
		},
		"a copy that cannot be made": {
			prepare: func(c *stewardCopier, _ *stewardServing) { c.addErr = boom },
			fire: func(context.Context, agents.AuditRequest) (domain.UXAudit, agents.Transcript, error) {
				panic("nothing is fired with nothing to serve")
			},
			check: func(t *testing.T, _ AuditOutput, err error) {
				var ae *AuditError
				require.ErrorAs(t, err, &ae)
				assert.Equal(t, AuditStageCopy, ae.Stage)
			},
		},
		"the run stopping": {
			ctx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				time.AfterFunc(20*time.Millisecond, cancel)
				return ctx, cancel
			},
			fire: func(ctx context.Context, _ agents.AuditRequest) (domain.UXAudit, agents.Transcript, error) {
				<-ctx.Done()
				return domain.UXAudit{}, agents.Transcript{}, ctx.Err()
			},
			served: 1,
			check: func(t *testing.T, _ AuditOutput, err error) {
				require.ErrorIs(t, err, context.Canceled)
				assert.NotErrorIs(t, err, ErrAuditTimeout)
			},
		},
		"the steward running out of time": {
			timeout: 20 * time.Millisecond,
			fire: func(ctx context.Context, _ agents.AuditRequest) (domain.UXAudit, agents.Transcript, error) {
				<-ctx.Done()
				return domain.UXAudit{}, agents.Transcript{}, ctx.Err()
			},
			served: 1,
			check: func(t *testing.T, _ AuditOutput, err error) {
				require.ErrorIs(t, err, ErrAuditTimeout)
				assert.Contains(t, err.Error(), "steward.audit_timeout")
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			copier, serving := &stewardCopier{}, &stewardServing{}
			if tc.prepare != nil {
				tc.prepare(copier, serving)
			}
			ctx, cancel := context.Background(), context.CancelFunc(func() {})
			if tc.ctx != nil {
				ctx, cancel = tc.ctx()
			}
			defer cancel()
			dir := filepath.Join(t.TempDir(), "audits", "1")
			out, err := RunAudit(ctx, AuditJob{
				Request: agents.AuditRequest{Run: "r", Viewports: []string{"1280x800", "390x844"}},
				Dir:     dir, Copier: copier, Serving: serving, Fire: tc.fire, Timeout: tc.timeout,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			})
			tc.check(t, out, err)

			served, live, stops := serving.counts()
			assert.Equal(t, tc.served, served)
			assert.Zero(t, live, "no app is left running")
			assert.Equal(t, tc.served, stops, "every app that was started was stopped")
			assert.Empty(t, copier.left(), "no copy of the default branch is left")
			assert.NoDirExists(t, filepath.Join(dir, AuditWorktreeDirName))
			if served > 0 {
				assert.Equal(t, ServeRequest{Dir: filepath.Join(dir, AuditWorktreeDirName), Kind: ServeAudit}, serving.served[0])
			}
		})
	}

	t.Run("an audit with a part missing is refused before anything starts", func(t *testing.T) {
		_, err := RunAudit(context.Background(), AuditJob{Dir: t.TempDir(), Copier: &stewardCopier{}, Serving: &stewardServing{}})
		require.ErrorIs(t, err, ErrAuditIncomplete)
	})
}

// TestStewardServeFailureSkipsAudit is an app that will not start, in a
// live run: the audit is skipped with a warning and a back-off, no steward
// is fired at nothing, and the run carries on planning.
func TestStewardServeFailureSkipsAudit(t *testing.T) {
	f := stewardSetup(t, "", nil)
	f.Serving.fail(&ServeError{
		Command: "bin/serve", Reason: "no 2xx from GET http://127.0.0.1:41234/ within 10m0s (steward.serve_timeout); the last attempt: nothing was listening",
		Output: "compiling assets\n",
	})
	f.Runner.setPlan(planningPlan("alpha"))
	f.Beads.set(planningBead("sc-alpha", domain.BeadStateOpen))
	f.start()
	start := f.Clock.Now()

	var finished events.UXAuditFinished
	var warning events.Warning
	var agentFailed events.AgentFailed
	planningEventually(t, "the audit to be given up", func() bool {
		for _, ev := range f.events() {
			switch e := ev.(type) {
			case events.UXAuditFinished:
				finished = e
			case events.Warning:
				if e.Source == SourceSteward {
					warning = e
				}
			case events.AgentFailed:
				if e.Role == domain.RoleSteward {
					agentFailed = e
				}
			}
		}
		return finished.Audit != 0 && warning.Message != "" && agentFailed.Agent != ""
	})

	assert.Equal(t, 1, finished.Audit)
	assert.Equal(t, events.UXAuditFailed, finished.Outcome)
	assert.Equal(t, stewardSHA, finished.Commit)
	assert.Contains(t, finished.Err, "could not start the app to audit: orchestrator: the app did not come up: no 2xx from GET")
	assert.Zero(t, finished.Screens+finished.Findings+finished.Beads)

	assert.Contains(t, warning.Message, "the UX audit failed (1 failed audit in a row); the next audit is not before "+
		start.Add(time.Hour).UTC().Format(time.RFC3339))
	assert.Contains(t, warning.Err, "nothing was listening")
	assert.Equal(t, domain.AgentID("steward-audit-1"), agentFailed.Agent)

	assert.Zero(t, f.Steward.count(), "no steward was fired at an app that is not there")
	assert.Equal(t, 1, f.Copier.added())
	assert.Empty(t, f.Copier.left(), "the copy made for the audit is gone")
	assert.Equal(t, 1, f.Applier.count(), "only the product owner's plan reached bd")

	st, _ := f.Aud.Status()
	assert.Equal(t, 1, st.Failures)
	assert.Equal(t, start.Add(time.Hour), st.NextAt, "a back-off of audit_min_interval")
	assert.Contains(t, Vitals(f.Clock.Now(), nil, nil, nil).WithSteward(f.Aud).StewardLine(), "1 failed in a row")

	// The run carries on: it is still running, and the product owner plans
	// again on its own schedule.
	assert.Equal(t, PhaseRunning, f.Run.Phase())
	planningEventually(t, "the idle re-plan", func() bool {
		f.Clock.Advance(config.DefaultIdleReplanInterval)
		return f.Runner.count() >= 2
	})
	assert.Equal(t, PhaseRunning, f.Run.Phase())

	// And once the back-off is over and the app starts, the audit is made.
	f.Serving.fail(nil)
	planningEventually(t, "the next audit", func() bool {
		f.Clock.Advance(10 * time.Minute)
		return f.Steward.count() >= 1
	})
	planningEventually(t, "its beads", func() bool { st, _ := f.Aud.Status(); return st.LastOutcome == events.UXAuditFiled })
	assert.Equal(t, domain.AgentID("steward-audit-2"), f.Steward.last().AgentID)
}

// TestStewardAuditDoesNotDisturbPlanning runs the same autopilot run twice,
// with the audit loop on and off, and compares when the product owner
// plans. An audit firing is neither "the plan is being carried out" nor "the
// queue still had work", so the two runs plan at the same instants.
func TestStewardAuditDoesNotDisturbPlanning(t *testing.T) {
	idle := config.DefaultIdleReplanInterval
	plansAt := func(t *testing.T, audits bool) (times []time.Duration, audited int) {
		f := stewardSetup(t, "", func(s *config.Steward) { s.Enabled = audits })
		var mu sync.Mutex
		f.Runner.setNext(func(n int) (domain.Plan, error) {
			mu.Lock()
			times = append(times, f.Clock.Now().Sub(planningEpoch))
			mu.Unlock()
			return planningPlan(fmt.Sprintf("bead-%d", n)), nil
		})
		f.Beads.set(planningBead("sc-bead-1", domain.BeadStateOpen))
		f.start()

		// The first plan lands with the clock where it started. Wait for the
		// planner to count it, not only for bd to be handed it: the replan
		// watermark is set under the same lock as the count, after the
		// apply returns, and moving the clock before then would move it.
		planningEventually(t, "the first plan", func() bool {
			return f.Applier.count() >= 1 && f.Planner.Status().Plans == 1 && !f.Planner.Status().Running
		})
		if audits {
			// And the first audit follows it at once: no audit has ever
			// finished, and the run now has its epic.
			planningEventually(t, "the first audit", func() bool {
				st, _ := f.Aud.Status()
				return st.LastOutcome == events.UXAuditFiled && !st.Running
			})
			st := f.Sched.Status()
			assert.Equal(t, uint64(1), st.Fired, "the audit is not one of the firings the planner counts")
			planningEventually(t, "a quiet tick", func() bool { return f.Sched.Status().Quiet })
		}
		// A whole idle interval, less a second, in steps: the plan is held.
		for range 20 {
			f.Clock.Advance((idle - time.Second) / 20)
			schedPause(2 * time.Millisecond)
		}
		mu.Lock()
		assert.Len(t, times, 1, "nothing planned again inside the idle interval (audits: %v)", audits)
		mu.Unlock()

		// The idle interval is the next plan, and the one after it.
		for want := 2; want <= 3; want++ {
			f.Clock.Advance(time.Second)
			planningEventually(t, fmt.Sprintf("plan %d", want), func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(times) >= want
			})
			planningEventually(t, fmt.Sprintf("plan %d to be applied", want), func() bool {
				return f.Runner.count() == want && f.Planner.Status().Plans == want && !f.Planner.Status().Running
			})
			for range 20 {
				f.Clock.Advance((idle - time.Second) / 20)
				schedPause(2 * time.Millisecond)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		return append([]time.Duration(nil), times...), f.Steward.count()
	}

	without, none := plansAt(t, false)
	with, audited := plansAt(t, true)
	assert.Zero(t, none)
	assert.GreaterOrEqual(t, audited, 1, "the audit loop did fire")
	assert.Equal(t, []time.Duration{0, idle, 2 * idle}, without, "the planner's own schedule")
	assert.Equal(t, without, with, "the product owner plans at the same instants with an audit in the run")
}

// TestStewardBeadsStayOutOfTheSignalsBacklog: the beads an audit files are
// the steward's own backlog, bounded by its own rule (twice
// steward.max_beads_per_audit). However many of them are open, they never
// hold back a plan that answers a changed production signals reading; the
// same number of planned beads does.
func TestStewardBeadsStayOutOfTheSignalsBacklog(t *testing.T) {
	for name, tc := range map[string]struct {
		bead func(domain.BeadID, domain.BeadState) domain.Bead
		want bool
	}{
		"eight open planned beads fill the backlog": {bead: planningBead, want: false},
		"eight open beads the steward filed do not": {bead: stewardBead, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := signalsFirstPlan(t)
			list := make([]domain.Bead, 8)
			for i := range list {
				list[i] = tc.bead(domain.BeadID(fmt.Sprintf("sc-open-%d", i)), domain.BeadStateOpen)
			}
			f.beads.set(list...)
			f.sig.set("ERROR E-2 changed\n", "")
			f.clock.Advance(signalsInterval)
			f.demands()
			assert.Equal(t, tc.want, len(f.demands()) > 0)
		})
	}
	for _, st := range []domain.BeadState{domain.BeadStateOpen, domain.BeadStateInProgress, domain.BeadStateInReview} {
		assert.True(t, signalsOutstanding(planningBead("sc-x", st)), st)
		assert.False(t, signalsOutstanding(stewardBead("sc-x", st)), st)
	}
}

// stewardDemands is a work source a test can change while the run goes.
type stewardDemands struct {
	mu sync.Mutex
	ds []Demand
}

func (s *stewardDemands) Demands(context.Context) ([]Demand, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Demand(nil), s.ds...), nil
}

func (s *stewardDemands) add(ds ...Demand) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ds = append(s.ds, ds...)
}

// TestStewardNeverExceedsAmmo holds every agent open and looks at what the
// scheduler let through: an audit is fired, it takes a tester's slot, there
// is never more than one, and no mix of demands takes the run over ammo.
func TestStewardNeverExceedsAmmo(t *testing.T) {
	audit := func(n int) Demand {
		d := auditDemand(n)
		d.Round = n // a different key each: only the scheduler's own rule keeps them to one
		return d
	}
	lenses := domain.Lenses()

	for _, ammo := range []int{3, 4, 6, 10} {
		t.Run(fmt.Sprintf("ammo %d", ammo), func(t *testing.T) {
			gate := newSchedGate()
			src := &stewardDemands{}
			f := schedSetup(t, ammo, SchedulerOptions{Work: src, Fire: gate})
			// The scheduler dispatches on a tick of its clock, so every
			// wait below moves the clock.
			eventually := func(what string, cond func() bool) {
				t.Helper()
				schedEventually(t, what, func() bool {
					f.Clock.Advance(time.Second)
					return cond()
				})
			}
			eventually("the loop to read the run's allocation", func() bool { return f.Sched.Caps().Ammo == ammo })
			caps := f.Sched.Caps()
			require.Equal(t, caps.Testers, caps.For(domain.RoleSteward), "the steward spends the testers' pool; it has none of its own")

			// One review short of a full tester pool, on beads of their own
			// so the per-bead width does not get in the way.
			for i := 0; i < caps.Testers-1; i++ {
				src.add(schedReview(domain.BeadID(fmt.Sprintf("sc-r%d", i)), lenses[0], 1))
			}
			eventually("the reviews to fire", func() bool { return gate.PeakByRole(domain.RoleTester) == caps.Testers-1 })

			// The audit fires: the kind has a pool, a role and a task.
			src.add(audit(1), audit(2))
			eventually("the audit to fire", func() bool { return gate.PeakByRole(domain.RoleSteward) == 1 })
			var fired Firing
			for _, fr := range gate.Firings() {
				if fr.Demand.Kind == DemandAudit {
					fired = fr
				}
			}
			assert.Equal(t, domain.RoleSteward, fired.Agent.Role)
			assert.Equal(t, domain.AgentID("steward-audit-1"), fired.Agent.ID)
			assert.Equal(t, events.TaskAudit, fired.Demand.FiringTask())

			// It took the last tester slot: more reviews, an engineer and a
			// plan are offered, and no review gets in.
			for i := 0; i < 3; i++ {
				src.add(schedReview(domain.BeadID(fmt.Sprintf("sc-late%d", i)), lenses[0], 1))
			}
			for i := 0; i < caps.Engineers+2; i++ {
				d := schedImplement(domain.BeadID(fmt.Sprintf("sc-e%d", i)), 1)
				d.Claim = ClaimNone
				src.add(d)
			}
			src.add(planDemand())
			eventually("every other slot to fill", func() bool { return f.Sched.Status().Live == ammo })
			for range 20 {
				f.Clock.Advance(time.Second)
				schedPause(time.Millisecond)
				st := f.Sched.Status()
				require.LessOrEqual(t, st.Live, ammo)
				require.LessOrEqual(t, st.ByRole[domain.RoleTester]+st.ByRole[domain.RoleSteward], caps.Testers)
				require.Zero(t, st.Free(domain.RoleTester), "the audit is counted in the testers' pool")
			}
			assert.Equal(t, caps.Testers-1, gate.PeakByRole(domain.RoleTester), "the audit holds the slot the next review wanted")
			assert.Equal(t, 1, gate.PeakByRole(domain.RoleSteward), "one audit at a time, whatever key it is offered under")
			assert.LessOrEqual(t, int(gate.peak.Load()), ammo, "S9: ammo is never exceeded")
			assert.Equal(t, ammo, int(gate.peak.Load()), "and the audit did not cost the run a slot it would have used")

			// An audit is background work: not one of the firings a plan
			// set in motion.
			st := f.Sched.Status()
			var background int
			for _, fr := range gate.Firings() {
				if fr.Demand.Kind.background() {
					background++
				}
			}
			assert.Equal(t, 1, background)
			assert.Equal(t, uint64(len(gate.Firings())-background), st.Fired)
			gate.Open()
		})
	}

	t.Run("a full tester pool leaves no room for an audit", func(t *testing.T) {
		gate := newSchedGate()
		src := &stewardDemands{}
		f := schedSetup(t, 4, SchedulerOptions{Work: src, Fire: gate})
		schedEventually(t, "the loop to read the run's allocation", func() bool {
			f.Clock.Advance(time.Second)
			return f.Sched.Caps().Ammo == 4
		})
		caps := f.Sched.Caps()
		// Offered together, so one dispatch sees them all and orders them.
		offered := []Demand{audit(1)}
		for i := 0; i < caps.Testers+2; i++ {
			offered = append(offered, schedReview(domain.BeadID(fmt.Sprintf("sc-r%d", i)), lenses[0], 1))
		}
		src.add(offered...)
		schedEventually(t, "the tester pool to fill", func() bool {
			f.Clock.Advance(time.Second)
			return gate.PeakByRole(domain.RoleTester) == caps.Testers
		})
		for range 10 {
			f.Clock.Advance(time.Second)
			schedPause(time.Millisecond)
		}
		assert.Zero(t, gate.PeakByRole(domain.RoleSteward), "reviews come first: an audit is the lowest priority there is")
		for _, k := range DemandKinds() {
			assert.LessOrEqual(t, k.Priority(), DemandAudit.Priority(), "%s ranks above an audit", k)
		}
		gate.Open()
	})
}

// TestStewardAuditIgnoresAStaleDemand: the scheduler gathers the demand of
// a running audit (the loop re-offers it under its key) and can reserve it
// once that audit has ended, in the same pass. That stale demand names the
// audit already made, and firing it must not start a second one outside the
// cadence, nor announce an agent that never ran.
func TestStewardAuditIgnoresAStaleDemand(t *testing.T) {
	f := stewardSetup(t, "", nil)
	require.NoError(t, f.Run.SetEpic("sc-epic"))
	require.NoError(t, f.fire(t, f.Aud))
	require.Equal(t, 1, f.Steward.count())
	before, _ := f.Aud.Status()

	announced := 0
	res, err := f.Aud.Fire(context.Background(), Firing{
		Agent: domain.Agent{ID: "steward-audit-1", Role: domain.RoleSteward}, Demand: auditDemand(1), Run: f.Run,
		Update: func(domain.Agent) { announced++ },
	})
	require.NoError(t, err)
	assert.Equal(t, FireResult{}, res)
	assert.Equal(t, 1, f.Steward.count(), "no second audit")
	assert.Equal(t, 1, announced, "the firer owns the agent, so the scheduler publishes nothing for it")
	after, _ := f.Aud.Status()
	assert.Equal(t, before, after)
	served, live, _ := f.Serving.counts()
	assert.Equal(t, 1, served, "no app was served for it")
	assert.Zero(t, live)
}

// TestStewardAuditNeedsABrowser is the cartridge selector falling back: the
// steward's own cartridge is down, the active one cannot be handed a
// browser, and the audit ends as a failed audit with a back-off rather than
// as a steward let loose without one.
func TestStewardAuditNeedsABrowser(t *testing.T) {
	f := stewardSetup(t, "", nil)
	require.NoError(t, f.Run.SetEpic("sc-epic"))

	// "mock" is the steward's own cartridge and is not installed. "plain"
	// is the active one: a cartridge with no tool controls, like Cursor.
	down := mock.NewScenario("down")
	installed := false
	down.Detect.Installed = &installed
	down.Otherwise("never").Say("should not run")
	own, err := mock.NewAdapter("mock", down)
	require.NoError(t, err)
	plainScript := mock.NewScenario("plain")
	plainScript.Otherwise("audit").Say("looking").Structured(stewardReport("a"))
	plain, err := mock.NewAdapter("plain", plainScript)
	require.NoError(t, err)

	cfg := f.Eff.Config
	cfg.ActiveCartridge = "plain"
	cfg.Cartridges = map[string]config.Cartridge{"plain": {}, "mock": {}}
	cfg.Roles = map[domain.Role]string{domain.RoleSteward: "mock"}
	sel, err := cartridge.NewSelector(cfg, map[string]cartridge.Cartridge{"plain": plain, "mock": own},
		cartridge.WithClock(f.Clock.Now))
	require.NoError(t, err)
	sup, err := NewSupervisor(SupervisorOptions{
		Cartridges: sel, Bus: f.Bus, Timeout: time.Minute, Now: f.Clock.Now, NoShims: true,
		Sleep: func(context.Context, time.Duration) error { return nil },
	})
	require.NoError(t, err)
	sup.Attach(f.Run)
	t.Cleanup(func() { _ = sup.Close() })

	var spent []cartridge.Usage
	f.Aud.opts.Runner = SupervisorAuditRunner(sup, func(u cartridge.Usage) { spent = append(spent, u) })

	err = f.fire(t, f.Aud)
	require.ErrorIs(t, err, cartridge.ErrBrowseUnsupported)
	assert.Contains(t, err.Error(), "plain: browse is unavailable")
	assert.Empty(t, plain.Calls(), "no session was started on the cartridge with no browser")
	assert.Empty(t, own.Calls())
	assert.Empty(t, spent)

	st, _ := f.Aud.Status()
	assert.Equal(t, events.UXAuditFailed, st.LastOutcome)
	assert.Equal(t, 1, st.Failures)
	assert.Equal(t, f.Clock.Now().Add(time.Hour), st.NextAt, "a back-off")
	assert.Zero(t, f.Applier.count(), "nothing was filed")
	_, live, stops := f.Serving.counts()
	assert.Zero(t, live)
	assert.Equal(t, 1, stops, "the app that was started for it was stopped")
	assert.Empty(t, f.Copier.left())

	var warned bool
	for _, ev := range f.events() {
		if w, ok := ev.(events.Warning); ok && w.Source == SourceSteward {
			warned = true
			assert.Contains(t, w.Message, "the UX audit failed (1 failed audit in a row)")
			assert.Contains(t, w.Err, "browse is unavailable")
		}
	}
	assert.True(t, warned, "and a warning says so")
}

// TestStewardAuditDemandsDoNotDeadlockAStateFlush: the run asks the auditor
// for its status while it holds its own lock (RunVitals.WithSteward, each
// time it writes state.json), so the auditor must never ask the run for
// anything while it holds its own. TestStewardE2E found the two waiting on
// each other: Demands held the auditor's lock and asked for the run's epic.
func TestStewardAuditDemandsDoNotDeadlockAStateFlush(t *testing.T) {
	f := stewardSetup(t, "", nil)
	f.Run.UseVitals(func() RunVitals { return RunVitals{}.WithSteward(f.Aud) })
	const n = 400
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range n {
				_, _ = f.Aud.Demands(context.Background())
			}
		}()
		go func() {
			defer wg.Done()
			for range n {
				f.Run.VitalsChanged()
				_ = f.Run.FlushState()
			}
		}()
		wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(testutil.Patience(60 * time.Second)):
		require.FailNow(t, "the auditor and the run's state flush are waiting on each other")
	}
}
