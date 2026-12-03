package daemon

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	acfg "slop-cannon/internal/aigency/config"
	"slop-cannon/internal/aigency/state"
	"slop-cannon/internal/beads"
	"slop-cannon/internal/domain"
)

func TestScheduler_PriorityAmmoServerSerializationAndPause(t *testing.T) {
	t.Parallel()
	paused := false
	s := NewScheduler(2, func() bool { return paused })

	// Enqueue lower priority before higher priority.
	assert.True(t, s.Enqueue(Job{ID: "watch:wp", Kind: WorkWatchScan, SystemID: "wp", SystemKind: acfg.KindWordPress}))
	assert.True(t, s.Enqueue(Job{ID: "eng:wp-1", Kind: WorkEngineer, SystemID: "wp", SystemKind: acfg.KindWordPress, BeadID: "ag-1"}))
	assert.True(t, s.Enqueue(Job{ID: "eng:wp-2", Kind: WorkEngineer, SystemID: "wp", SystemKind: acfg.KindWordPress, BeadID: "ag-2"}))
	assert.True(t, s.Enqueue(Job{ID: "arb:site", Kind: WorkArbitrate, SystemID: "site", SystemKind: acfg.KindSite, BeadID: "ag-3"}))

	// Highest priority (Arbitrate) comes first.
	j1, ok := s.Next()
	require.True(t, ok)
	assert.Equal(t, "arb:site", j1.ID)

	// Next is wp engineer #1 (ammo now 2/2).
	j2, ok := s.Next()
	require.True(t, ok)
	assert.Equal(t, "eng:wp-1", j2.ID)

	// Ammo full -> cannot pop another.
	_, ok = s.Next()
	assert.False(t, ok)

	// Complete arb:site -> ammo 1/2, but eng:wp-2 MUST wait because wp already
	// has eng:wp-1 holding the 1-at-a-time server lock! watch:wp (read-only) CAN run.
	s.Complete(j1.ID)
	j3, ok := s.Next()
	require.True(t, ok)
	assert.Equal(t, "watch:wp", j3.ID)

	// Complete both -> now pause stops ALL jobs (including Watcher).
	s.Complete(j2.ID)
	s.Complete(j3.ID)
	paused = true
	_, ok = s.Next()
	assert.False(t, ok, "paused scheduler must not start any agent job")

	// Unpause -> eng:wp-2 runs.
	paused = false
	j4, ok := s.Next()
	require.True(t, ok)
	assert.Equal(t, "eng:wp-2", j4.ID)
}

type fakeDaemonBeads struct {
	mu       sync.Mutex
	issues   map[domain.BeadID]beads.Issue
	comments map[domain.BeadID][]string
}

func newFakeDaemonBeads() *fakeDaemonBeads {
	return &fakeDaemonBeads{
		issues:   map[domain.BeadID]beads.Issue{},
		comments: map[domain.BeadID][]string{},
	}
}

func (f *fakeDaemonBeads) EnsureCustomStatuses(context.Context, []beads.CustomStatus) (beads.StatusesResult, error) {
	return beads.StatusesResult{}, nil
}

func (f *fakeDaemonBeads) Create(_ context.Context, in beads.BeadInput) (beads.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := domain.BeadID("ag-new")
	is := beads.Issue{ID: id, Title: in.Title, Status: state.StatusOpen, Metadata: beads.Metadata(in.Metadata)}
	f.issues[id] = is
	return is, nil
}

func (f *fakeDaemonBeads) List(_ context.Context, filter beads.ListFilter) ([]beads.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []beads.Issue
	for _, is := range f.issues {
		if len(filter.Statuses) > 0 {
			matched := false
			for _, st := range filter.Statuses {
				if string(st) == is.Status {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		out = append(out, is)
	}
	return out, nil
}

func (f *fakeDaemonBeads) Show(_ context.Context, ids ...domain.BeadID) ([]beads.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []beads.Issue
	for _, id := range ids {
		if is, ok := f.issues[id]; ok {
			out = append(out, is)
		}
	}
	return out, nil
}

func (f *fakeDaemonBeads) Update(_ context.Context, id domain.BeadID, p beads.Patch) (beads.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	is := f.issues[id]
	if p.Status != "" {
		is.Status = string(p.Status)
	}
	if is.Metadata == nil {
		is.Metadata = beads.Metadata{}
	}
	for k, v := range p.Metadata {
		is.Metadata[k] = v
	}
	f.issues[id] = is
	return is, nil
}

func (f *fakeDaemonBeads) SetAnyStatus(_ context.Context, id domain.BeadID, status string) (beads.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	is := f.issues[id]
	is.Status = status
	f.issues[id] = is
	return is, nil
}

func (f *fakeDaemonBeads) Close(_ context.Context, id domain.BeadID, _ string) (beads.Issue, error) {
	return f.SetAnyStatus(context.Background(), id, state.StatusClosed)
}

func (f *fakeDaemonBeads) Comment(_ context.Context, id domain.BeadID, body string) (beads.Comment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.comments[id] = append(f.comments[id], body)
	return beads.Comment{IssueID: id, Text: body}, nil
}

type fakePlumbing struct {
	syncCalls     int
	pollCalls     int
	lastAllowMrg  bool
}

func (p *fakePlumbing) SyncBoard(context.Context) error { p.syncCalls++; return nil }
func (p *fakePlumbing) PollPRs(_ context.Context, allow bool) error {
	p.pollCalls++
	p.lastAllowMrg = allow
	return nil
}

func TestDaemon_PauseKeepsPlumbingExtendsWatchAndControlsWork(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	st, err := state.OpenStore(t.TempDir())
	require.NoError(t, err)

	bd := newFakeDaemonBeads()
	origUntil := now.Add(24 * time.Hour)
	bd.issues["ag-watch"] = beads.Issue{
		ID:     "ag-watch",
		Status: state.StatusWatching,
		Metadata: beads.Metadata{
			state.MetaSystem:     "site-demo",
			state.MetaWatchUntil: origUntil.Format(time.RFC3339),
		},
	}
	bd.issues["ag-work"] = beads.Issue{
		ID:       "ag-work",
		Status:   state.StatusInProgress,
		Metadata: beads.Metadata{state.MetaSystem: "site-demo"},
	}

	plumb := &fakePlumbing{}
	cfg := &acfg.Bundle{
		Root: acfg.RootConfig{
			SchemaVersion:            1,
			ProductionChangesEnabled: false, // Pre-January 2027 gate!
			Ammo:                     2,
			LiveLog:                  acfg.LiveLogConfig{BaseURL: "https://logs.example.org"},
		},
		Systems: []*acfg.SystemConfig{{ID: "site-demo", Kind: acfg.KindSite, Autonomy: acfg.AutonomyActsAlone}},
	}

	d, err := New(Options{
		Config:   cfg,
		Store:    st,
		Beads:    bd,
		Plumbing: plumb,
		Now:      func() time.Time { return now },
	})
	require.NoError(t, err)
	assert.Equal(t, "https://logs.example.org/cards/ag-work", d.LiveLogURL("ag-work"))

	// Pause at t0.
	require.NoError(t, d.Pause(context.Background(), "op-1", "checking something"))
	require.NoError(t, d.StepPlumbing(context.Background()))
	assert.Equal(t, 1, plumb.syncCalls, "plumbing continues while paused")
	assert.Equal(t, 1, plumb.pollCalls)
	assert.False(t, plumb.lastAllowMrg, "auto-merge disabled while paused")

	// Advance 2 hours and resume -> sc_watch_until must extend by 2 hours!
	now = now.Add(2 * time.Hour)
	delta, err := d.Resume(context.Background(), "op-1")
	require.NoError(t, err)
	assert.Equal(t, 2*time.Hour, delta)
	gotUntil, ok := bd.issues["ag-watch"].Metadata.String(state.MetaWatchUntil)
	require.True(t, ok)
	assert.Equal(t, origUntil.Add(2*time.Hour).Format(time.RFC3339), gotUntil)

	// Even unpaused, production_changes_enabled=false keeps allowAutoMerge=false!
	require.NoError(t, d.StepPlumbing(context.Background()))
	assert.False(t, plumb.lastAllowMrg)

	// /stop and /retry and steering work cleanly.
	require.NoError(t, d.HandleSteer(context.Background(), "ag-work", "op-1", "keep diff small"))
	assert.Contains(t, bd.comments["ag-work"][0], "keep diff small")

	require.NoError(t, d.HandleStop(context.Background(), "ag-work", "op-1", "hold off"))
	assert.Equal(t, state.StatusNeedsHuman, bd.issues["ag-work"].Status)

	require.NoError(t, d.HandleRetry(context.Background(), "ag-work", "op-1", "go ahead now"))
	assert.Equal(t, state.StatusOpen, bd.issues["ag-work"].Status)
}
