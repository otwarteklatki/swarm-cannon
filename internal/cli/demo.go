package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/beads"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/gitx"
	"github.com/otwarteklatki/swarm-cannon/internal/logging"
	"github.com/otwarteklatki/swarm-cannon/internal/orchestrator"
)

func init() { register(newDemoCommand) }

const demoLong = `Serve the repository's app for a person to look at, the way sc serves it
for the UX steward: steward.serve_command is run with "sh -c" in the copy
being served, with SC_UX_PORT, SC_UX_BASE_URL, SC_UX_ID and SC_UX_KIND=demo
added to your environment. sc waits until steward.ready_path answers 2xx,
prints the base URL, and keeps the app running until you interrupt it.

Without a bead id it serves the default branch: a throwaway copy of its tip
(the remote's tip when the repository has a remote, after a fetch), made
outside the repository and removed afterwards. With a bead id it serves
that bead's worktree from the most recent run, when the worktree is still
there, and the default branch otherwise.

With a bead id it also prints, after the base URL, the steps of the visual
demo in force for that bead: the latest one its engineer gave, read from
the bead's comments.

It needs only steward.serve_command; the steward does not have to be
enabled. If the app does not answer within steward.serve_timeout, sc stops
it, prints the end of what it printed and exits 1.`

const demoExamples = `sc demo
sc demo sc-1a2b
sc demo --repo ./my-project --json`

// newDemoCommand builds `sc demo [BEAD-ID]`.
func newDemoCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "demo [BEAD-ID]",
		Short:   "Serve the app for a person to look at: the default branch, or one bead's worktree",
		Long:    demoLong,
		Example: indent(demoExamples, "  "),
		Args:    cobra.MaximumNArgs(1),
		RunE:    runDemo,
	}
}

// Demo sources.
const (
	// DemoSourceBead is a bead's own worktree from the most recent run.
	DemoSourceBead = "bead"
	// DemoSourceDefaultBranch is a throwaway copy of the default branch.
	DemoSourceDefaultBranch = "default_branch"
)

// DemoReport is what `sc demo` prints once the app answers; it is the
// --json shape.
type DemoReport struct {
	// Repo is the repository being served.
	Repo string `json:"repo"`
	// URL is the base URL of the served app.
	URL string `json:"url"`
	// Source is DemoSourceBead or DemoSourceDefaultBranch.
	Source string `json:"source"`
	// Bead is the bead whose worktree is served, when Source is
	// DemoSourceBead; Run is the run the worktree belongs to.
	Bead domain.BeadID `json:"bead,omitempty"`
	Run  domain.RunID  `json:"run,omitempty"`
	// Branch and Commit are the default branch and the commit served, when
	// Source is DemoSourceDefaultBranch.
	Branch string `json:"branch,omitempty"`
	Commit string `json:"commit,omitempty"`
	// Dir is the directory the serve command runs in.
	Dir string `json:"dir"`
	// Notes say anything the person should know about what is being
	// served: a bead with no worktree left, a fetch that failed.
	Notes []string `json:"notes,omitempty"`
	// Demo is the visual demo in force for the bead, when one was asked
	// for and its comments carry one.
	Demo *domain.Demo `json:"demo,omitempty"`
}

// demoBeadMessages reads a bead's structured comments, for the demo in
// force. It is a variable so a test can answer without bd.
var demoBeadMessages = func(ctx context.Context, root string, bead domain.BeadID) ([]beads.Message, error) {
	return beads.New(root, beads.Options{ReadOnly: true}).Messages(ctx, bead)
}

// demoServing builds what `sc demo` serves through. It is a variable so a
// test can substitute a fake for the real process.
var demoServing = func(o orchestrator.ServeOptions) orchestrator.AppServing {
	return orchestrator.NewAppServer(o)
}

// demoCleanupTimeout bounds removing the throwaway worktree on the way out.
const demoCleanupTimeout = 30 * time.Second

// ErrDemoNoServeCommand is `sc demo` in a repository that has not said how
// its app is started.
var ErrDemoNoServeCommand = errors.New("sc demo needs steward.serve_command: the command that starts the app on 127.0.0.1:$SC_UX_PORT")

// runDemo is the RunE of `sc demo`.
func runDemo(cmd *cobra.Command, args []string) error {
	opts, err := GlobalOpts(cmd)
	if err != nil {
		return err
	}
	root, err := runRepoRoot(opts.Repo)
	if err != nil {
		return err
	}
	eff, err := config.Load(root)
	if err != nil {
		return err
	}
	st := eff.Steward
	if strings.TrimSpace(st.ServeCommand) == "" {
		return fmt.Errorf("%w; set it under [steward] in %s", ErrDemoNoServeCommand, config.RepoConfigPath(root))
	}
	filter, err := agents.NewSecretFilter(eff.Exclude...)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	stderr := cmd.ErrOrStderr()

	report := DemoReport{Repo: root}
	var bead domain.BeadID
	if len(args) == 1 {
		bead = domain.BeadID(strings.TrimSpace(args[0]))
	}
	dir, cleanup, err := demoSource(ctx, root, bead, &report)
	if err != nil {
		return err
	}
	defer cleanup()
	if bead != "" {
		// The steps the engineer gave are what a person follows to see the
		// change, the same ones the UX steward followed.
		switch msgs, merr := demoBeadMessages(ctx, root, bead); {
		case merr != nil:
			report.Notes = append(report.Notes, fmt.Sprintf("could not read bead %s's comments for its demo steps: %v", bead, merr))
		default:
			if d := beads.LatestDemo(msgs); d != nil {
				if masked, ok := filter.Message(domain.ImplReport{Demo: d}).(domain.ImplReport); ok {
					d = masked.Demo
				}
				report.Demo = d
			} else {
				report.Notes = append(report.Notes, fmt.Sprintf("bead %s has no visual demo steps recorded", bead))
			}
		}
	}
	report.Dir = dir
	for _, n := range report.Notes {
		if _, err := fmt.Fprintln(stderr, "note: "+n); err != nil {
			return err
		}
	}

	logger := slog.New(slog.DiscardHandler)
	if opts.Verbose {
		logger = slog.Default()
	}
	srv := demoServing(orchestrator.ServeOptions{
		Command:    st.ServeCommand,
		ReadyPath:  st.ReadyPath,
		Timeout:    st.ServeTimeout.Duration(),
		MaxServers: 1,
		Filter:     filter,
		Logger:     logger,
	})
	if _, err := fmt.Fprintf(stderr, "starting the app in %s (waiting up to %s for %s to answer)\n",
		dir, st.ServeTimeout, st.ReadyPath); err != nil {
		return err
	}
	app, err := srv.Serve(ctx, orchestrator.ServeRequest{Dir: dir, Kind: orchestrator.ServeDemo})
	if err != nil {
		if ctx.Err() != nil {
			// Interrupted while it was starting: that is a stop, not a
			// failure, like stopping a run.
			return nil
		}
		return demoFailure(stderr, err)
	}
	defer app.Stop()

	report.URL = app.BaseURL
	if opts.JSON {
		err = writeJSON(cmd.OutOrStdout(), report)
	} else {
		err = writeDemoReport(cmd.OutOrStdout(), report)
	}
	if err != nil {
		return err
	}

	select {
	case <-ctx.Done():
		return nil
	case <-app.Done():
		if ctx.Err() != nil {
			return nil
		}
		why := "it exited"
		if exit := app.Err(); exit != nil {
			why = exit.Error()
		}
		demoOutput(stderr, app.Output())
		return fmt.Errorf("the app stopped on its own (%s); the serve command must stay in the foreground", why)
	}
}

// demoSource decides what to serve and makes it ready: the bead's worktree
// when it is still there, else a throwaway copy of the default branch. The
// returned cleanup removes whatever was made here and is safe to call when
// nothing was.
func demoSource(ctx context.Context, root string, bead domain.BeadID, report *DemoReport) (dir string, cleanup func(), err error) {
	cleanup = func() {}
	if bead != "" {
		run, found, lerr := config.LatestRunID(root)
		if lerr != nil {
			return "", cleanup, lerr
		}
		switch {
		case !found:
			report.Notes = append(report.Notes, fmt.Sprintf("no run is recorded for this repository, so bead %s has no worktree; serving the default branch instead", bead))
		default:
			wt := filepath.Join(config.RunDir(root, run.String()), gitx.WorktreesDirName, logging.SafeFileName(bead.String()))
			if demoIsWorktree(wt) {
				report.Source, report.Bead, report.Run = DemoSourceBead, bead, run
				return wt, cleanup, nil
			}
			report.Notes = append(report.Notes, fmt.Sprintf("bead %s has no worktree left in the most recent run (%s); serving the default branch instead", bead, run))
		}
	}

	repo, err := gitx.Open(ctx, root)
	if err != nil {
		return "", cleanup, err
	}
	tip, err := repo.DefaultBranchTip(ctx, true)
	if err != nil {
		return "", cleanup, fmt.Errorf("resolving the default branch: %w", err)
	}
	if tip.FetchErr != nil {
		report.Notes = append(report.Notes, fmt.Sprintf("the remote could not be fetched, so this is %s as it was last fetched: %v", tip.Ref, tip.FetchErr))
	}
	base := filepath.Join(config.StateDir(root), "demo", demoStamp())
	dir = filepath.Join(base, gitx.WorktreesDirName)
	if err := repo.AddDetachedWorktree(ctx, dir, tip.SHA); err != nil {
		return "", cleanup, fmt.Errorf("making a copy of %s to serve: %w", tip.Ref, err)
	}
	cleanup = func() {
		// The command's own context is the one an interrupt ends, so the
		// removal runs under one of its own.
		cctx, cancel := context.WithTimeout(context.Background(), demoCleanupTimeout)
		defer cancel()
		if err := repo.RemoveDetachedWorktree(cctx, dir); err != nil {
			slog.Warn("sc demo could not remove its copy of the default branch", "dir", dir, "err", err)
			return
		}
		_ = os.Remove(base)
	}
	report.Source, report.Branch, report.Commit = DemoSourceDefaultBranch, tip.Branch, tip.SHA
	return dir, cleanup, nil
}

// demoIsWorktree reports whether dir is a linked worktree that is still on
// disk: a directory with git's ".git" file in it.
func demoIsWorktree(dir string) bool {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	_, err = os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}

// demoStamp names one invocation's directory: the time and the process, so
// two demos of one repository never share a copy.
func demoStamp() string {
	return fmt.Sprintf("%s-%d", time.Now().UTC().Format("20060102-150405"), os.Getpid())
}

// demoFailure reports an app that did not come up: the end of what the
// serve command printed, then the reason as the command's error.
func demoFailure(w io.Writer, err error) error {
	var se *orchestrator.ServeError
	if !errors.As(err, &se) {
		return err
	}
	demoOutput(w, se.Output)
	return fmt.Errorf("the app did not come up: %s", se.Reason)
}

// demoOutput prints the tail of the serve command's output, indented under
// a line that says what it is. Nothing is printed for no output.
func demoOutput(w io.Writer, tail string) {
	if strings.TrimSpace(tail) == "" {
		return
	}
	_, _ = fmt.Fprintln(w, "the serve command printed:")
	for _, line := range strings.Split(strings.TrimRight(tail, "\n"), "\n") {
		_, _ = fmt.Fprintln(w, "  "+line)
	}
}

// writeDemoReport prints what is being served and where.
func writeDemoReport(w io.Writer, r DemoReport) error {
	what := fmt.Sprintf("%s at %s", r.Branch, demoShortSHA(r.Commit))
	if r.Source == DemoSourceBead {
		what = fmt.Sprintf("bead %s (its worktree in run %s)", r.Bead, r.Run)
	}
	steps := ""
	if r.Demo != nil {
		steps = fmt.Sprintf("\ndemo steps for bead %s:\n\n%s\n", r.Bead, r.Demo.Markdown())
		if r.Bead == "" {
			steps = fmt.Sprintf("\ndemo steps:\n\n%s\n", r.Demo.Markdown())
		}
	}
	_, err := fmt.Fprintf(w, "serving %s\n%s\n%s\npress Ctrl-C to stop\n", what, r.URL, steps)
	return err
}

// demoShortSHA abbreviates a commit for display.
func demoShortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
