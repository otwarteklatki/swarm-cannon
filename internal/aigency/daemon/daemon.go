package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"slop-cannon/internal/aigency/collectors"
	acfg "slop-cannon/internal/aigency/config"
	"slop-cannon/internal/aigency/state"
	"slop-cannon/internal/aigency/watcher"
	"slop-cannon/internal/aigency/workflow"
	"slop-cannon/internal/beads"
	"slop-cannon/internal/cartridge"
	"slop-cannon/internal/domain"
)

// BeadStore is the slice of *beads.Client used by the central AIgency daemon.
type BeadStore interface {
	watcher.Tracker
	EnsureCustomStatuses(ctx context.Context, wanted []beads.CustomStatus) (beads.StatusesResult, error)
	List(ctx context.Context, f beads.ListFilter) ([]beads.Issue, error)
	Show(ctx context.Context, ids ...domain.BeadID) ([]beads.Issue, error)
}

var _ BeadStore = (*beads.Client)(nil)

// Notifier sends outbound alerts in the 3 permitted cases (Q16):
// Needs a person, production change live, or change undone.
type Notifier interface {
	NotifyNeedsPerson(ctx context.Context, systemID string, beadID domain.BeadID, title, reason, liveLogURL string) error
	NotifyProductionLive(ctx context.Context, systemID string, beadID domain.BeadID, title, summary, prURL, liveLogURL string) error
	NotifyChangeUndone(ctx context.Context, systemID string, beadID domain.BeadID, title, reason, liveLogURL string) error
}

// PlumbingHooks runs non-agent plumbing on schedule even when paused (ADR 0001):
// ClickUp board sync and PR/CI status polling (never merging while paused).
type PlumbingHooks interface {
	SyncBoard(ctx context.Context) error
	PollPRs(ctx context.Context, allowAutoMerge bool) error
}

// Executor runs one dispatched Job. Production wires this to workflow + watcher;
// tests inject fakes to verify orchestration without real CLIs.
type Executor func(ctx context.Context, job Job) error

// Options wires the single always-on multi-system AIgency daemon.
type Options struct {
	Config    *acfg.Bundle
	Store     *state.Store
	Beads     BeadStore
	Collector *collectors.Collector
	Runner    workflow.Runner
	Notifier  Notifier
	Plumbing  PlumbingHooks
	Logger    *slog.Logger
	Now       func() time.Time
	Executor  Executor
}

// Daemon is the continuous always-on service coordinating all systems.
type Daemon struct {
	cfg       *acfg.Bundle
	store     *state.Store
	beads     BeadStore
	collector *collectors.Collector
	runner    workflow.Runner
	notifier  Notifier
	plumbing  PlumbingHooks
	sched     *Scheduler
	log       *slog.Logger
	now       func() time.Time
	execJob   Executor

	mu           sync.Mutex
	inFlight     map[domain.BeadID]context.CancelFunc
	lastScanSent map[string]time.Time
}

// New constructs a Daemon ready to run over central .beads/.
func New(opts Options) (*Daemon, error) {
	if opts.Config == nil {
		return nil, fmt.Errorf("daemon: nil config")
	}
	if opts.Store == nil {
		return nil, fmt.Errorf("daemon: nil state store")
	}
	if opts.Beads == nil {
		return nil, fmt.Errorf("daemon: nil beads client")
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	d := &Daemon{
		cfg:          opts.Config,
		store:        opts.Store,
		beads:        opts.Beads,
		collector:    opts.Collector,
		runner:       opts.Runner,
		notifier:     opts.Notifier,
		plumbing:     opts.Plumbing,
		sched:        NewScheduler(opts.Config.Root.Ammo, opts.Store.Paused),
		log:          log,
		now:          nowFn,
		execJob:      opts.Executor,
		inFlight:     map[domain.BeadID]context.CancelFunc{},
		lastScanSent: map[string]time.Time{},
	}
	if d.execJob == nil {
		d.execJob = d.defaultExecute
	}
	return d, nil
}

// Scheduler exposes the underlying priority scheduler for inspection and testing.
func (d *Daemon) Scheduler() *Scheduler { return d.sched }

// EnsureReady registers AIgency's custom bd statuses (applying, watching,
// prepared plus swarm-cannon's D-07 states) in the central .beads/ store.
func (d *Daemon) EnsureReady(ctx context.Context) error {
	_, err := d.beads.EnsureCustomStatuses(ctx, state.CustomStatuses())
	return err
}

// Pause halts all agent firings (Watcher included), all auto-merges, and all
// production applies, persisting pause state across restarts (ADR 0001).
func (d *Daemon) Pause(ctx context.Context, by, reason string) error {
	if err := d.store.Pause(d.now(), by, reason); err != nil {
		return err
	}
	d.log.InfoContext(ctx, "aigency paused", slog.String("by", by), slog.String("reason", reason))
	return nil
}

// Resume lifts the pause and extends sc_watch_until on every actively watching
// bead by the paused duration so a pause never silently expires a watch (ADR 0006).
func (d *Daemon) Resume(ctx context.Context, by string) (time.Duration, error) {
	pausedFor, err := d.store.Resume(d.now())
	if err != nil {
		return 0, err
	}
	if pausedFor > 0 {
		if err := d.extendActiveWatches(ctx, pausedFor); err != nil {
			return pausedFor, err
		}
	}
	d.log.InfoContext(ctx, "aigency resumed", slog.String("by", by), slog.Duration("extended_watches_by", pausedFor))
	return pausedFor, nil
}

func (d *Daemon) extendActiveWatches(ctx context.Context, delta time.Duration) error {
	issues, err := d.beads.List(ctx, beads.ListFilter{
		Statuses: []domain.BeadState{domain.BeadState(state.StatusWatching)},
	})
	if err != nil {
		return err
	}
	for _, is := range issues {
		raw, ok := is.Metadata.String(state.MetaWatchUntil)
		if !ok || raw == "" {
			continue
		}
		until, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			continue
		}
		newUntil := until.Add(delta).UTC().Format(time.RFC3339)
		if _, err := d.beads.Update(ctx, is.ID, beads.Patch{
			Metadata: map[string]any{state.MetaWatchUntil: newUntil},
		}); err != nil {
			return err
		}
	}
	return nil
}

// HandleStop cancels any queued or in-flight work for beadID and moves it to Needs a person.
func (d *Daemon) HandleStop(ctx context.Context, beadID domain.BeadID, operator, reason string) error {
	d.sched.CancelBead(beadID)
	d.mu.Lock()
	if cancel, ok := d.inFlight[beadID]; ok {
		cancel()
		delete(d.inFlight, beadID)
	}
	d.mu.Unlock()

	note := fmt.Sprintf("Stopped by operator %s", operator)
	if strings.TrimSpace(reason) != "" {
		note += ": " + reason
	}
	if _, err := d.beads.Comment(ctx, beadID, note); err != nil {
		return err
	}
	_, err := d.beads.SetAnyStatus(ctx, beadID, state.StatusNeedsHuman)
	return err
}

// HandleRetry returns a stopped, failed, or prepared bead back into the active queue.
func (d *Daemon) HandleRetry(ctx context.Context, beadID domain.BeadID, operator, note string) error {
	issues, err := d.beads.Show(ctx, beadID)
	if err != nil || len(issues) == 0 {
		return fmt.Errorf("daemon: retry %s: %w", beadID, err)
	}
	cur := issues[0]
	target := state.StatusOpen
	if cur.Status == state.StatusPrepared {
		sysID, _ := cur.Metadata.String(state.MetaSystem)
		if sys, ok := d.cfg.System(sysID); ok && workflow.CanGoLive(d.cfg.Root, sys, d.store.Paused()).Allowed {
			target = state.StatusDelivering
		}
	}
	if err := state.ValidateTransition(cur.Status, target); err != nil {
		return err
	}
	msg := fmt.Sprintf("Retry requested by operator %s", operator)
	if strings.TrimSpace(note) != "" {
		msg += ": " + note
	}
	if _, err := d.beads.Comment(ctx, beadID, msg); err != nil {
		return err
	}
	_, err = d.beads.SetAnyStatus(ctx, beadID, target)
	return err
}

// HandleSteer records an operator steering instruction on beadID for the next firing.
func (d *Daemon) HandleSteer(ctx context.Context, beadID domain.BeadID, operator, comment string) error {
	body := fmt.Sprintf("[Operator steering from %s] %s", operator, strings.TrimSpace(comment))
	_, err := d.beads.Comment(ctx, beadID, body)
	return err
}

// StepPlumbing runs one plumbing pass (ClickUp sync & PR polling). This keeps
// running while paused so the ClickUp board stays accurate, while passing
// allowAutoMerge=false whenever paused or production_changes_enabled is false.
func (d *Daemon) StepPlumbing(ctx context.Context) error {
	if d.plumbing == nil {
		return nil
	}
	allowMerge := !d.store.Paused() && d.cfg.Root.ProductionChangesEnabled
	if err := d.plumbing.SyncBoard(ctx); err != nil {
		d.log.WarnContext(ctx, "clickup sync failed", slog.Any("err", err))
	}
	if err := d.plumbing.PollPRs(ctx, allowMerge); err != nil {
		d.log.WarnContext(ctx, "pr poll failed", slog.Any("err", err))
	}
	return nil
}

// EnqueueDueWork inspects the central beads tracker and schedules eligible
// agent jobs (arbitrations, production applies, reviews, engineer work,
// 15-minute Watcher scans, and daily production Site walks).
func (d *Daemon) EnqueueDueWork(ctx context.Context) error {
	if d.store.Paused() {
		return nil
	}
	now := d.now()

	// 1. Bead-driven work from central .beads/.
	issues, err := d.beads.List(ctx, beads.ListFilter{})
	if err != nil {
		return err
	}
	for _, is := range issues {
		sysID, _ := is.Metadata.String(state.MetaSystem)
		sys, ok := d.cfg.System(sysID)
		if !ok {
			continue
		}
		switch is.Status {
		case state.StatusEscalated:
			d.sched.Enqueue(Job{
				ID: "arbitrate:" + string(is.ID), Kind: WorkArbitrate,
				SystemID: sys.ID, SystemKind: sys.Kind, BeadID: is.ID, Priority: int(is.Priority),
			})
		case state.StatusApplying:
			if workflow.CanGoLive(d.cfg.Root, sys, false).Allowed {
				d.sched.Enqueue(Job{
					ID: "apply:" + string(is.ID), Kind: WorkApply,
					SystemID: sys.ID, SystemKind: sys.Kind, BeadID: is.ID, Priority: int(is.Priority),
				})
			}
		case state.StatusInReview:
			d.sched.Enqueue(Job{
				ID: "review:" + string(is.ID), Kind: WorkReview,
				SystemID: sys.ID, SystemKind: sys.Kind, BeadID: is.ID, Priority: int(is.Priority),
			})
		case state.StatusOpen, state.StatusChangesRequested:
			d.sched.Enqueue(Job{
				ID: "engineer:" + string(is.ID), Kind: WorkEngineer,
				SystemID: sys.ID, SystemKind: sys.Kind, BeadID: is.ID, Priority: int(is.Priority),
			})
		}
	}

	// 2. Staggered 15-minute Watcher scans per system.
	interval := d.cfg.Root.WatcherIntervalDuration()
	for _, sys := range d.cfg.Systems {
		d.mu.Lock()
		last := d.lastScanSent[sys.ID]
		due := last.IsZero() || now.Sub(last) >= interval
		if due {
			d.lastScanSent[sys.ID] = now
		}
		d.mu.Unlock()
		if due {
			d.sched.Enqueue(Job{
				ID: "watch:" + sys.ID, Kind: WorkWatchScan,
				SystemID: sys.ID, SystemKind: sys.Kind,
			})
		}
	}

	// 3. Daily production Site walks at configured UTC hour (Q18).
	snap := d.store.Snapshot()
	today := now.UTC().Format("2006-01-02")
	if now.UTC().Hour() >= d.cfg.Root.DailyWalkHourUTC {
		for _, sys := range d.cfg.Systems {
			if sys.Kind != acfg.KindSite {
				continue
			}
			if snap.LastDailyWalk[sys.ID] == today {
				continue
			}
			d.sched.Enqueue(Job{
				ID: "daily-walk:" + sys.ID + ":" + today, Kind: WorkSiteWalkProd,
				SystemID: sys.ID, SystemKind: sys.Kind,
			})
		}
	}
	return nil
}

// DispatchOnce pops and runs up to ammo ready jobs concurrently, returning how
// many jobs were started. Used by the continuous Run loop and deterministic tests.
func (d *Daemon) DispatchOnce(ctx context.Context) int {
	started := 0
	for {
		job, ok := d.sched.Next()
		if !ok {
			return started
		}
		started++
		jobCtx, cancel := context.WithCancel(ctx)
		if job.BeadID != "" {
			d.mu.Lock()
			d.inFlight[job.BeadID] = cancel
			d.mu.Unlock()
		}
		go func(j Job, c context.Context, stop context.CancelFunc) {
			defer stop()
			defer d.sched.Complete(j.ID)
			if j.BeadID != "" {
				defer func() {
					d.mu.Lock()
					delete(d.inFlight, j.BeadID)
					d.mu.Unlock()
				}()
			}
			if err := d.execJob(c, j); err != nil {
				d.log.WarnContext(c, "job failed", slog.String("job", j.ID), slog.String("kind", j.Kind.String()), slog.Any("err", err))
			}
		}(job, jobCtx, cancel)
	}
}

// Run drives the continuous always-on daemon loop until ctx is canceled.
func (d *Daemon) Run(ctx context.Context) error {
	if err := d.EnsureReady(ctx); err != nil {
		return err
	}
	plumbTicker := time.NewTicker(d.cfg.Root.ClickUpPollDuration())
	defer plumbTicker.Stop()
	workTicker := time.NewTicker(10 * time.Second)
	defer workTicker.Stop()

	_ = d.StepPlumbing(ctx)
	if err := d.EnqueueDueWork(ctx); err != nil {
		d.log.WarnContext(ctx, "initial enqueue failed", slog.Any("err", err))
	}
	d.DispatchOnce(ctx)

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-plumbTicker.C:
			_ = d.StepPlumbing(ctx)
		case <-workTicker.C:
			if err := d.EnqueueDueWork(ctx); err != nil {
				d.log.WarnContext(ctx, "enqueue failed", slog.Any("err", err))
			}
			d.DispatchOnce(ctx)
		}
	}
}

// StartWatch transitions a bead that just went live into the 24-hour Watch
// state, storing its before-change baseline and watch deadline.
func (d *Daemon) StartWatch(ctx context.Context, sys *acfg.SystemConfig, beadID domain.BeadID, baseline collectors.Baseline) error {
	now := d.now()
	until := now.Add(d.cfg.Root.WatchDurationValue()).UTC().Format(time.RFC3339)
	baseJSON, _ := json.Marshal(baseline)
	meta := map[string]any{
		state.MetaLiveAt:     now.UTC().Format(time.RFC3339),
		state.MetaWatchUntil: until,
		state.MetaBaseline:   string(baseJSON),
	}
	if sys != nil {
		meta[state.MetaSystem] = sys.ID
	}
	_, err := d.beads.Update(ctx, beadID, beads.Patch{
		Status:   domain.BeadState(state.StatusWatching),
		Metadata: meta,
	})
	return err
}

// defaultExecute handles WatchScan firings via Collector + Watcher + Runner.
func (d *Daemon) defaultExecute(ctx context.Context, job Job) error {
	sys, ok := d.cfg.System(job.SystemID)
	if !ok {
		return fmt.Errorf("daemon: unknown system %q", job.SystemID)
	}
	if job.Kind == WorkWatchScan && d.collector != nil && d.runner != nil {
		return d.runWatcherScan(ctx, sys)
	}
	return nil
}

func (d *Daemon) runWatcherScan(ctx context.Context, sys *acfg.SystemConfig) error {
	now := d.now()
	since := now.Add(-d.cfg.Root.WatcherIntervalDuration())
	bundle := d.collector.CollectSystem(ctx, d.cfg, sys, since)
	existing, err := d.beads.List(ctx, beads.ListFilter{
		Metadata: map[string]string{state.MetaSystem: sys.ID},
	})
	if err != nil {
		return err
	}
	var watches []watcher.ActiveWatch
	for _, is := range existing {
		if is.Status != state.StatusWatching {
			continue
		}
		sev, _ := is.Metadata.String(state.MetaSeverity)
		untilStr, _ := is.Metadata.String(state.MetaWatchUntil)
		baseStr, _ := is.Metadata.String(state.MetaBaseline)
		appliedPath, _ := is.Metadata.String(state.MetaAppliedPath)
		prURL, _ := is.Metadata.String(beads.MetaPRURL)
		expired := false
		if until, perr := time.Parse(time.RFC3339, untilStr); perr == nil && !now.Before(until) {
			expired = true
		}
		watches = append(watches, watcher.ActiveWatch{
			BeadID:       string(is.ID),
			Title:        is.Title,
			Severity:     sev,
			WatchUntil:   untilStr,
			WatchExpired: expired,
			Baseline:     baseStr,
			AppliedPath:  appliedPath,
			PRURL:        prURL,
		})
	}
	prompts, err := watcher.BuildScanPrompt(watcher.ScanInput{
		System:      sys,
		Bundle:      bundle,
		OpenBeads:   existing,
		ActiveWatch: watches,
		Now:         now,
	})
	if err != nil {
		return err
	}
	res, err := d.runner.Fire(ctx, "scan-"+sys.ID, fmt.Sprintf("watch-%s-%d", sys.ID, now.Unix()), "watcher", cartridge.RunSpec{
		Prompt:       prompts.User,
		SystemPrompt: prompts.System,
		Workdir:      d.cfg.SystemsDir,
		ToolPolicy:   cartridge.ToolReadOnly,
	})
	if err != nil {
		return err
	}
	rep, err := watcher.ParseReport(res.Output)
	if err != nil {
		return err
	}
	outcome, err := watcher.ApplyReport(ctx, d.beads, sys, rep, bundle, existing, now, func(sysID string, f watcher.Finding) {
		d.log.InfoContext(ctx, "watcher logged routine security noise without card",
			slog.String("system", sysID), slog.String("title", f.Title), slog.String("source", f.Source))
	})
	if err != nil {
		return err
	}
	if d.notifier != nil {
		for _, escID := range outcome.EscalatedToUser {
			_ = d.notifier.NotifyNeedsPerson(ctx, sys.ID, escID, "Card needs a person", "Watch requires human review or closure", d.LiveLogURL(escID))
		}
	}
	return d.store.RecordScan(sys.ID, now)
}

// LiveLogURL builds the clickable read-only live-log URL for a bead.
func (d *Daemon) LiveLogURL(beadID domain.BeadID) string {
	base := strings.TrimRight(strings.TrimSpace(d.cfg.Root.LiveLog.BaseURL), "/")
	if base == "" {
		return ""
	}
	return base + "/cards/" + string(beadID)
}
