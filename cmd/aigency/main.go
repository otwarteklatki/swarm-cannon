// Command aigency runs AIgency, the always-on multi-system maintenance daemon
// built on swarm-cannon.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"slop-cannon/internal/aigency/clickup"
	"slop-cannon/internal/aigency/collectors"
	acfg "slop-cannon/internal/aigency/config"
	"slop-cannon/internal/aigency/daemon"
	"slop-cannon/internal/aigency/livelog"
	"slop-cannon/internal/aigency/slack"
	"slop-cannon/internal/aigency/state"
	"slop-cannon/internal/aigency/workflow"
	"slop-cannon/internal/beads"
	"slop-cannon/internal/cartridge/dandelion"
	scfg "slop-cannon/internal/config"
	"slop-cannon/internal/domain"
	"slop-cannon/internal/orchestrator"
	"slop-cannon/internal/proc"
)

// Build metadata injected via -ldflags.
var (
	Version = "dev"
	Commit  = "none"
	Date    = "unknown"
)

func main() {
	if err := newRootCmd(os.Stdout, os.Stderr).Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "aigency: %v\n", err)
		os.Exit(1)
	}
}

func newRootCmd(stdout, stderr io.Writer) *cobra.Command {
	root := &cobra.Command{
		Use:           "aigency",
		Short:         "Always-on multi-system maintenance daemon built on swarm-cannon",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetOut(stdout)
	root.SetErr(stderr)

	root.AddCommand(
		newRunCmd(stdout),
		newValidateCmd(stdout),
		newStatusCmd(stdout),
		newPauseCmd(stdout),
		newResumeCmd(stdout),
		newDoctorCmd(stdout),
		newWalkCmd(stdout),
		newVersionCmd(stdout),
	)
	return root
}

func newVersionCmd(out io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print AIgency build version metadata",
		RunE: func(cmd *cobra.Command, args []string) error {
			_, err := fmt.Fprintf(out, "aigency %s (commit %s, built %s)\n", Version, Commit, Date)
			return err
		},
	}
}

func newValidateCmd(out io.Writer) *cobra.Command {
	var systemsDir string
	cmd := &cobra.Command{
		Use:   "validate",
		Short: "Validate aigency.toml and every systems/<id>/ folder",
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := acfg.Load(systemsDir)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(out, "Valid AIgency systems repo: %s\n", b.SystemsDir)
			_, _ = fmt.Fprintf(out, "  production_changes_enabled: %v\n", b.Root.ProductionChangesEnabled)
			_, _ = fmt.Fprintf(out, "  ammo: %d | watcher_interval: %s | watch_duration: %s\n",
				b.Root.Ammo, b.Root.WatcherIntervalDuration(), b.Root.WatchDurationValue())
			_, _ = fmt.Fprintf(out, "  operators allowlisted: %d\n", len(b.Root.ClickUp.OperatorUserIDs))
			_, _ = fmt.Fprintf(out, "  systems (%d):\n", len(b.Systems))
			for _, s := range b.Systems {
				_, _ = fmt.Fprintf(out, "    - %-16s kind=%-9s autonomy=%-12s depends_on=%v\n",
					s.ID, s.Kind, s.Autonomy, s.DependsOn)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&systemsDir, "systems-dir", ".", "Path to the systems repository containing aigency.toml and systems/")
	return cmd
}

func newStatusCmd(out io.Writer) *cobra.Command {
	var systemsDir, stateDir string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show daemon pause state, go-live gate, and system scan status",
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := acfg.Load(systemsDir)
			if err != nil {
				return err
			}
			st, err := state.OpenStore(stateDir)
			if err != nil {
				return err
			}
			snap := st.Snapshot()
			if asJSON {
				return json.NewEncoder(out).Encode(map[string]any{
					"production_changes_enabled": b.Root.ProductionChangesEnabled,
					"systems_count":              len(b.Systems),
					"state":                      snap,
				})
			}
			_, _ = fmt.Fprintf(out, "AIgency status (%s)\n", b.SystemsDir)
			_, _ = fmt.Fprintf(out, "  paused: %v", snap.Paused)
			if snap.Paused {
				_, _ = fmt.Fprintf(out, " (by=%s at=%s reason=%q)", snap.PausedBy, snap.PausedAt.Format(time.RFC3339), snap.PauseReason)
			}
			_, _ = fmt.Fprintln(out)
			_, _ = fmt.Fprintf(out, "  production_changes_enabled: %v\n", b.Root.ProductionChangesEnabled)
			_, _ = fmt.Fprintf(out, "  systems (%d):\n", len(b.Systems))
			for _, s := range b.Systems {
				lastScan := snap.LastScanAt[s.ID]
				if lastScan == "" {
					lastScan = "never"
				}
				_, _ = fmt.Fprintf(out, "    - %-16s (%s, %s) last_scan=%s\n", s.ID, s.Kind, s.Autonomy, lastScan)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&systemsDir, "systems-dir", ".", "Path to the systems repository")
	cmd.Flags().StringVar(&stateDir, "state-dir", "./state", "Path to AIgency runtime state directory")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit JSON status")
	return cmd
}

func newPauseCmd(out io.Writer) *cobra.Command {
	var stateDir, reason, by string
	cmd := &cobra.Command{
		Use:   "pause",
		Short: "Pause all AIgency agent firings (including Watcher), auto-merges, and production applies",
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := state.OpenStore(stateDir)
			if err != nil {
				return err
			}
			if err := st.Pause(time.Now().UTC(), by, reason); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(out, "AIgency paused (state: %s).\n", stateDir)
			return nil
		},
	}
	cmd.Flags().StringVar(&stateDir, "state-dir", "./state", "Path to AIgency runtime state directory")
	cmd.Flags().StringVar(&reason, "reason", "", "Optional reason recorded in daemon state")
	cmd.Flags().StringVar(&by, "by", "cli", "Operator label recorded in daemon state")
	return cmd
}

func newResumeCmd(out io.Writer) *cobra.Command {
	var stateDir string
	cmd := &cobra.Command{
		Use:   "resume",
		Short: "Resume a paused AIgency daemon",
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := state.OpenStore(stateDir)
			if err != nil {
				return err
			}
			dur, err := st.Resume(time.Now().UTC())
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(out, "AIgency resumed (was paused for %s).\n", dur.Round(time.Second))
			return nil
		},
	}
	cmd.Flags().StringVar(&stateDir, "state-dir", "./state", "Path to AIgency runtime state directory")
	return cmd
}

func newDoctorCmd(out io.Writer) *cobra.Command {
	var systemsDir string
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Run read-only preflight checks on config, binaries, env vars, and ClickUp schema",
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := acfg.Load(systemsDir)
			if err != nil {
				return err
			}
			failures := 0
			check := func(name string, ok bool, detail string) {
				status := "OK"
				if !ok {
					status = "FAIL"
					failures++
				}
				_, _ = fmt.Fprintf(out, "[%-4s] %-28s %s\n", status, name, detail)
			}

			check("config", true, fmt.Sprintf("%d systems loaded (production_changes_enabled=%v)", len(b.Systems), b.Root.ProductionChangesEnabled))
			for _, bin := range []string{"bd", "git", "gh", "gcloud", "ssh", "dandelion"} {
				p, lerr := proc.LookPath(bin)
				check("binary:"+bin, lerr == nil, p)
			}
			envNames := []string{
				b.Root.ClickUp.TokenEnv,
				b.Root.Airtable.TokenEnv,
				b.Root.Slack.TokenEnv,
				b.Root.GitHub.TokenEnv,
				b.Root.Sentry.TokenEnv,
				b.Root.VMSSH.WatcherKeyEnv,
				b.Root.VMSSH.AgentKeyEnv,
			}
			for _, envName := range envNames {
				if strings.TrimSpace(envName) == "" {
					continue
				}
				present := strings.TrimSpace(os.Getenv(envName)) != ""
				detail := "set"
				if !present {
					detail = "missing"
				}
				check("env:"+envName, present, detail)
			}

			if tok := strings.TrimSpace(os.Getenv(b.Root.ClickUp.TokenEnv)); tok != "" && b.Root.ClickUp.ListID != "" {
				c := clickup.NewClient(tok, "", nil)
				ctx, cancel := context.WithTimeout(cmd.Context(), 20*time.Second)
				defer cancel()
				schema, derr := c.DiscoverList(ctx, b.Root.ClickUp.ListID)
				if derr != nil {
					check("clickup:list", false, derr.Error())
				} else {
					check("clickup:list", true, fmt.Sprintf("%d statuses, %d custom fields discovered", len(schema.Statuses), len(schema.Fields)))
				}
			} else {
				check("clickup:list", false, "token or clickup.list_id not configured yet")
			}

			if failures > 0 {
				return fmt.Errorf("doctor found %d issue(s)", failures)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&systemsDir, "systems-dir", ".", "Path to the systems repository")
	return cmd
}

func newWalkCmd(out io.Writer) *cobra.Command {
	var systemsDir, systemID, modeStr, stagingWPHost string
	cmd := &cobra.Command{
		Use:   "walk",
		Short: "Run one read-only Playwright Site Walk for a configured site system",
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := acfg.Load(systemsDir)
			if err != nil {
				return err
			}
			sys, ok := b.System(systemID)
			if !ok {
				return fmt.Errorf("unknown system %q", systemID)
			}
			mode := workflow.WalkModeProduction
			if strings.EqualFold(modeStr, string(workflow.WalkModeStaging)) {
				mode = workflow.WalkModeStaging
			}
			cart, err := dandelion.New("dandelion", scfg.Cartridge{})
			if err != nil {
				return err
			}
			tmpDir, err := os.MkdirTemp("", "aigency-walk-*")
			if err != nil {
				return err
			}
			defer func() { _ = os.RemoveAll(tmpDir) }()

			rep, err := workflow.RunSiteWalk(cmd.Context(), workflow.SiteWalkOptions{
				System:        sys,
				Mode:          mode,
				Workdir:       b.SystemsDir,
				ArtifactDir:   tmpDir,
				StagingWPHost: stagingWPHost,
				BeadID:        "manual-walk",
				FiringID:      fmt.Sprintf("walk-%d", time.Now().Unix()),
				Runner:        &workflow.CartridgeRunner{Cartridge: cart},
			})
			if err != nil {
				return err
			}
			enc := json.NewEncoder(out)
			enc.SetIndent("", "  ")
			if err := enc.Encode(rep); err != nil {
				return err
			}
			if !rep.Passed {
				return fmt.Errorf("site walk failed: %s", rep.Summary)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&systemsDir, "systems-dir", ".", "Path to the systems repository")
	cmd.Flags().StringVar(&systemID, "system", "", "Site system ID to walk")
	cmd.Flags().StringVar(&modeStr, "mode", "production", "Walk mode: production or staging")
	cmd.Flags().StringVar(&stagingWPHost, "staging-wp-host", "", "Staging WordPress hostname for staging walks")
	_ = cmd.MarkFlagRequired("system")
	return cmd
}

func newRunCmd(out io.Writer) *cobra.Command {
	var systemsDir, stateDir string
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Start the continuous always-on AIgency daemon and read-only live-log server",
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := acfg.Load(systemsDir)
			if err != nil {
				return err
			}
			absState, err := filepath.Abs(stateDir)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(absState, 0o750); err != nil {
				return err
			}
			if _, err := orchestrator.ClaimRunLock(absState, orchestrator.LockOptions{}); err != nil {
				return fmt.Errorf("acquiring daemon lock: %w", err)
			}
			lockPath := orchestrator.RepoLockPath(absState)
			defer func() { _ = os.Remove(lockPath) }()

			st, err := state.OpenStore(absState)
			if err != nil {
				return err
			}
			hub, err := livelog.NewHub(filepath.Join(absState, "live-logs"), func() livelog.ServiceStatus {
				return livelog.ServiceStatus{
					Paused:                   st.Paused(),
					ProductionChangesEnabled: b.Root.ProductionChangesEnabled,
				}
			})
			if err != nil {
				return err
			}
			handler, err := livelog.NewHandler(hub, b.Root.LiveLog.BaseURL)
			if err != nil {
				return err
			}

			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			// Start read-only loopback live-log HTTP/SSE server (ADR 0007).
			httpSrv := &http.Server{
				Addr:              b.Root.LiveLog.ListenAddr,
				Handler:           handler,
				ReadHeaderTimeout: 10 * time.Second,
			}
			go func() {
				if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
					slog.Error("live-log server failed", slog.Any("err", err))
				}
			}()
			defer func() {
				shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = httpSrv.Shutdown(shutCtx)
			}()

			bd := beads.New(b.SystemsDir, beads.Options{
				Actor:    "aigency",
				BeadsDir: filepath.Join(b.SystemsDir, ".beads"),
			})
			cart, err := dandelion.New("dandelion", scfg.Cartridge{})
			if err != nil {
				return err
			}
			var notifier daemon.Notifier
			if tok := strings.TrimSpace(os.Getenv(b.Root.Slack.TokenEnv)); tok != "" && b.Root.Slack.PostChannel != "" {
				notifier = slack.NewNotifier(tok, b.Root.Slack.PostChannel, "", nil)
			}

			bridge := &plumbingBridge{cfg: b, store: st, bd: bd}
			d, err := daemon.New(daemon.Options{
				Config:    b,
				Store:     st,
				Beads:     bd,
				Collector: collectors.New(),
				Runner:    &workflow.CartridgeRunner{Cartridge: cart, Sink: hub},
				Notifier:  notifier,
				Plumbing:  bridge,
				Logger:    slog.Default(),
			})
			if err != nil {
				return err
			}
			bridge.daemon = d
			if tok := strings.TrimSpace(os.Getenv(b.Root.ClickUp.TokenEnv)); tok != "" && b.Root.ClickUp.ListID != "" {
				bridge.syncer = clickup.NewSynchronizer(clickup.NewClient(tok, "", nil), b, st, bridge)
			}

			_, _ = fmt.Fprintf(out, "AIgency daemon started (systems=%d, live_log=%s, production_changes_enabled=%v)\n",
				len(b.Systems), b.Root.LiveLog.ListenAddr, b.Root.ProductionChangesEnabled)
			err = d.Run(ctx)
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		},
	}
	cmd.Flags().StringVar(&systemsDir, "systems-dir", ".", "Path to the systems repository")
	cmd.Flags().StringVar(&stateDir, "state-dir", "./state", "Path to AIgency runtime state directory")
	return cmd
}

type plumbingBridge struct {
	cfg    *acfg.Bundle
	store  *state.Store
	bd     *beads.Client
	daemon *daemon.Daemon
	syncer *clickup.Synchronizer
}

func (p *plumbingBridge) SyncBoard(ctx context.Context) error {
	if p.syncer == nil {
		return nil
	}
	return p.syncer.SyncOnce(ctx)
}

func (p *plumbingBridge) PollPRs(_ context.Context, _ bool) error { return nil }

func (p *plumbingBridge) Pause(ctx context.Context, by, reason string) error {
	return p.daemon.Pause(ctx, by, reason)
}

func (p *plumbingBridge) Resume(ctx context.Context, by string) error {
	_, err := p.daemon.Resume(ctx, by)
	return err
}

func (p *plumbingBridge) HandleStop(ctx context.Context, id domain.BeadID, op, reason string) error {
	return p.daemon.HandleStop(ctx, id, op, reason)
}

func (p *plumbingBridge) HandleRetry(ctx context.Context, id domain.BeadID, op, note string) error {
	return p.daemon.HandleRetry(ctx, id, op, note)
}

func (p *plumbingBridge) HandleSteer(ctx context.Context, id domain.BeadID, op, comment string) error {
	return p.daemon.HandleSteer(ctx, id, op, comment)
}

func (p *plumbingBridge) HandleHumanClose(ctx context.Context, id domain.BeadID, op string) error {
	_, err := p.bd.Close(ctx, id, "Closed by allowlisted human operator "+op)
	return err
}

func (p *plumbingBridge) QueueHumanTask(_ context.Context, _ clickup.Task) error { return nil }

func (p *plumbingBridge) IsPaused() bool { return p.store.Paused() }
