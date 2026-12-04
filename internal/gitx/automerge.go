package gitx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/otwarteklatki/swarm-cannon/internal/domain"
)

// Auto-merge (D-31). With safety on and auto_merge set, the run merges the
// pull requests it opened itself once they are green, instead of waiting for
// a human. The orchestrator's gate poller decides *when*; this file is the
// GitHub half of it, and the one place that decides *what* the run may
// touch:
//
//   - [OwnedByRun] is the ownership predicate. A pull request is the run's
//     own only when every clause holds — the bead's exact branch, the
//     default branch as base, the cannon's label, a body marker naming
//     this run and this bead, the number the bead recorded, created after
//     the run first started, and opened by the gh login itself. It guards
//     the merge, the adoption of an existing pull request by
//     [PRDeliverer.Deliver], and (through its creation-time clause) which
//     external pull requests [PRWatcher] offers for review: nothing that
//     existed before the run started is ever merged, reviewed, adopted or
//     pushed to.
//   - [PRDeliverer.ReviewedHead] judges the commits, which ownership does
//     not: a head is merged only when it is the tip delivery recorded as
//     sc_pr_head, the one the testers approved, or that tip plus the clean
//     merges of the base GitHub made because swarm-cannon itself asked for
//     them (`gh pr update-branch`, recorded in state.json first).
//   - [GH.ViewPR] reads everything a merge decision needs in one call;
//     [PRView.Checks] judges the status-check rollup. `gh pr checks` is not
//     used: it exits non-zero while a check is pending or failed, and [GH]
//     drops standard output on a non-zero exit.
//   - [GH.MergePR] is the only merge this package has, and it is exactly
//     `gh pr merge <n> --squash --match-head-commit <sha>`: never --admin
//     (which bypasses branch protection), --auto (which would merge later,
//     on GitHub's say-so rather than the run's) or --delete-branch. The
//     head commit is the one the same poll read, so a push between the
//     read and the merge makes GitHub refuse it.
//   - [GH.UpdateBranch] asks GitHub to merge the base into a pull request
//     that has fallen behind (`gh pr update-branch`, a server-side merge,
//     never a force push), and [PRDeliverer.SyncBranch] fast-forwards the
//     bead's local branch onto what GitHub made of it before the bead goes
//     back to its engineer, so the engineer's next push is a plain
//     fast-forward again.

// prMarkerRe matches the machine-readable first line of [PRBody].
var prMarkerRe = regexp.MustCompile(`<!-- swarm-cannon bead=(\S+) run=(\S*) branch=(\S+) -->`)

// PRMarkerFields is what the marker comment of a pull request body says.
type PRMarkerFields struct {
	Bead   domain.BeadID
	Run    domain.RunID
	Branch string
}

// ParsePRMarker reads the first swarm-cannon marker comment in body. ok is
// false when there is none.
func ParsePRMarker(body string) (m PRMarkerFields, ok bool) {
	sub := prMarkerRe.FindStringSubmatch(body)
	if sub == nil {
		return PRMarkerFields{}, false
	}
	return PRMarkerFields{Bead: domain.BeadID(sub[1]), Run: domain.RunID(sub[2]), Branch: sub[3]}, true
}

// Ownership is what a pull request must match to be this run's own (D-31).
type Ownership struct {
	// Bead and Run are the bead and run the body marker must name.
	Bead domain.BeadID
	Run  domain.RunID
	// Branch is the bead's own sc/<id>-<slug> branch, as git has it; the
	// head must be exactly this.
	Branch string
	// Base is the repository's default branch; the base must be exactly
	// this.
	Base string
	// PRNumber is the bead's sc_pr_number; the pull request must carry it.
	PRNumber int
	// RunStarted is when the run first started (the original invocation,
	// not a resume); the pull request must have been created at or after
	// it.
	RunStarted time.Time
	// Login is the authenticated gh login; the pull request's author must
	// be it.
	Login string
	// Label overrides the required pull request label when non-empty; empty
	// defaults to CannonPRLabel.
	Label string
	// IgnoreRunStarted relaxes the CreatedAt >= RunStarted clause for
	// long-lived daemons that survive restarts across already-opened PRs.
	IgnoreRunStarted bool
}

// OwnedByRun reports whether pr is the run's own pull request for the bead
// o describes, and when it is not, the first clause it fails in words a
// person can act on. Every clause must hold; an unknown value (no login,
// no start time, no number, no creation time) fails its clause rather than
// passing it, so the predicate errs on "not ours".
func OwnedByRun(pr PullRequest, o Ownership) (bool, string) {
	wantLabel := o.Label
	if wantLabel == "" {
		wantLabel = CannonPRLabel
	}
	switch {
	case o.Branch == "" || pr.HeadRef != o.Branch:
		return false, fmt.Sprintf("its head branch is %q, not the bead's %q", pr.HeadRef, o.Branch)
	case o.Base == "" || pr.BaseRef != o.Base:
		return false, fmt.Sprintf("its base branch is %q, not the default branch %q", pr.BaseRef, o.Base)
	case !pr.HasLabel(wantLabel):
		return false, fmt.Sprintf("it does not carry the %q label", wantLabel)
	}
	m, ok := ParsePRMarker(pr.Body)
	switch {
	case !ok:
		return false, "its body carries no swarm-cannon marker"
	case o.Run == "" || m.Run != o.Run:
		return false, fmt.Sprintf("its marker names run %q, not this run %q", m.Run, o.Run)
	case o.Bead == "" || m.Bead != o.Bead:
		return false, fmt.Sprintf("its marker names bead %q, not %q", m.Bead, o.Bead)
	case o.PRNumber <= 0 || pr.Number != o.PRNumber:
		return false, fmt.Sprintf("it is #%d, not the bead's recorded pull request #%d", pr.Number, o.PRNumber)
	case !o.IgnoreRunStarted && (o.RunStarted.IsZero() || pr.CreatedAt.IsZero() || pr.CreatedAt.Before(o.RunStarted)):
		return false, fmt.Sprintf("it was created at %s, before this run started at %s",
			stamp(pr.CreatedAt), stamp(o.RunStarted))
	case o.Login == "" || !strings.EqualFold(pr.Author, o.Login):
		return false, fmt.Sprintf("its author is %q, not the gh login %q", pr.Author, o.Login)
	}
	return true, ""
}

// stamp renders a time for an ownership reason; the zero time is "unknown".
func stamp(t time.Time) string {
	if t.IsZero() {
		return "an unknown time"
	}
	return t.UTC().Format(time.RFC3339)
}

// CreatedBefore reports whether pr was opened before start, or cannot be
// shown not to have been: a pull request without a creation time counts as
// older. It is [OwnedByRun]'s creation-time clause on its own, which is
// what the external review needs (D-31): a pull request that existed when
// the run started is never reviewed.
func CreatedBefore(pr PullRequest, start time.Time) bool {
	return pr.CreatedAt.IsZero() || pr.CreatedAt.Before(start)
}

// Login returns the authenticated gh login (`gh api user --jq .login`). It
// is read once per GH and cached; a failure is not cached, so the next call
// asks again.
func (g *GH) Login(ctx context.Context) (string, error) {
	g.mu.Lock()
	login := g.login
	g.mu.Unlock()
	if login != "" {
		return login, nil
	}
	out, err := g.run(ctx, "", "api", "user", "--jq", ".login")
	if err != nil {
		return "", err
	}
	login = strings.TrimSpace(out)
	if login == "" || strings.ContainsAny(login, " \t\n") {
		return "", fmt.Errorf("gitx: gh api user: unexpected login %q", out)
	}
	g.mu.Lock()
	g.login = login
	g.mu.Unlock()
	return login, nil
}

// ghPRViewFields are the `--json` fields [GH.ViewPR] reads: everything an
// auto-merge decision needs, in one call.
var ghPRViewFields = []string{
	"number", "state", "isDraft", "headRefName", "headRefOid", "baseRefName",
	"mergeable", "mergeStateStatus", "statusCheckRollup", "labels", "body",
	"createdAt", "author",
}

// Check kinds in a status-check rollup.
const (
	// CheckKindRun is a GitHub Actions (or Checks API) check run.
	CheckKindRun = "CheckRun"
	// CheckKindStatus is a commit status context.
	CheckKindStatus = "StatusContext"
)

// PRCheck is one entry of a pull request's status-check rollup.
type PRCheck struct {
	// Kind is [CheckKindRun] or [CheckKindStatus].
	Kind string `json:"kind"`
	// Name is the check run's name or the status context.
	Name string `json:"name"`
	// Status is a check run's status (QUEUED, IN_PROGRESS, COMPLETED …).
	Status string `json:"status,omitempty"`
	// Conclusion is a completed check run's conclusion (SUCCESS, FAILURE …).
	Conclusion string `json:"conclusion,omitempty"`
	// State is a status context's state (SUCCESS, PENDING, FAILURE, ERROR).
	State string `json:"state,omitempty"`
	// URL is where the check's details are.
	URL string `json:"url,omitempty"`
}

// checkOutcome is how one check stands.
type checkOutcome int

const (
	checkPending checkOutcome = iota
	checkPassed
	checkFailed
)

// failedConclusions are the check-run conclusions that mean the check
// failed. Anything not here and not a pass (STALE, an empty or unknown
// conclusion) is treated as still pending: the run waits rather than
// guessing.
var failedConclusions = map[string]bool{
	"FAILURE": true, "ERROR": true, "CANCELLED": true, "TIMED_OUT": true,
	"ACTION_REQUIRED": true, "STARTUP_FAILURE": true,
}

// outcome judges one check. A check run passes when it completed with
// SUCCESS, NEUTRAL or SKIPPED; a status context only with SUCCESS.
func (c PRCheck) outcome() checkOutcome {
	if c.Kind == CheckKindStatus {
		switch strings.ToUpper(c.State) {
		case "SUCCESS":
			return checkPassed
		case "FAILURE", "ERROR":
			return checkFailed
		}
		return checkPending
	}
	if !strings.EqualFold(c.Status, "COMPLETED") {
		return checkPending
	}
	conclusion := strings.ToUpper(c.Conclusion)
	switch {
	case conclusion == "SUCCESS" || conclusion == "NEUTRAL" || conclusion == "SKIPPED":
		return checkPassed
	case failedConclusions[conclusion]:
		return checkFailed
	}
	return checkPending
}

// succeeded reports whether the check really ran and succeeded, which is
// what a check named in auto_merge_checks must have done: a skipped or
// neutral check run passes the rollup but did not prove anything.
func (c PRCheck) succeeded() bool {
	if c.Kind == CheckKindStatus {
		return strings.EqualFold(c.State, "SUCCESS")
	}
	return strings.EqualFold(c.Status, "COMPLETED") && strings.EqualFold(c.Conclusion, "SUCCESS")
}

// Verdict renders the check's state in one word for a reason.
func (c PRCheck) Verdict() string {
	if c.Kind == CheckKindStatus {
		return strings.ToLower(c.State)
	}
	if !strings.EqualFold(c.Status, "COMPLETED") {
		return strings.ToLower(c.Status)
	}
	return strings.ToLower(c.Conclusion)
}

// CheckSummary is the judgement of a whole rollup against the names an
// auto-merge requires.
type CheckSummary struct {
	// Total is how many checks the rollup holds.
	Total int
	// Pending are the checks that have not finished (or whose result is
	// one the run does not recognise), Failed the ones that failed.
	Pending []PRCheck
	Failed  []PRCheck
	// Missing are the required names no successful check carries.
	Missing []string
}

// Green reports whether the rollup lets a merge through: at least one
// check, nothing pending, nothing failed, nothing required missing.
func (s CheckSummary) Green() bool {
	return s.Total > 0 && len(s.Pending) == 0 && len(s.Failed) == 0 && len(s.Missing) == 0
}

// GreenAllowEmpty is Green without requiring at least one check — used on
// repositories that do not yet have CI checks configured (e.g., onboarding PRs
// that add the first workflow).
func (s CheckSummary) GreenAllowEmpty() bool {
	return len(s.Pending) == 0 && len(s.Failed) == 0 && len(s.Missing) == 0
}

// PRView is what `gh pr view --json <ghPRViewFields>` says about one pull
// request.
type PRView struct {
	PullRequest
	// State is OPEN, CLOSED or MERGED.
	State string `json:"state"`
	// Mergeable is MERGEABLE, CONFLICTING or UNKNOWN.
	Mergeable string `json:"mergeable"`
	// MergeStateStatus is GitHub's verdict on merging now: CLEAN, BEHIND,
	// BLOCKED, DIRTY, DRAFT, HAS_HOOKS, UNKNOWN or UNSTABLE.
	MergeStateStatus string `json:"merge_state_status"`
	// MergeCommit is the SHA of the merge commit when State is MERGED.
	MergeCommit string `json:"merge_commit,omitempty"`
	// MergedAt is when the pull request was merged, if State is MERGED.
	MergedAt time.Time `json:"merged_at,omitempty"`
	// Checks is the status-check rollup of the head commit.
	Checks []PRCheck `json:"checks,omitempty"`
}

// Summary judges the rollup against the check names required: every check
// present must have finished and passed, and every required name must be
// among the checks that succeeded.
func (v PRView) Summary(required []string) CheckSummary {
	s := CheckSummary{Total: len(v.Checks)}
	ok := map[string]bool{}
	for _, c := range v.Checks {
		switch c.outcome() {
		case checkPassed:
		case checkFailed:
			s.Failed = append(s.Failed, c)
		default:
			s.Pending = append(s.Pending, c)
		}
		if c.succeeded() {
			ok[c.Name] = true
		}
	}
	for _, name := range required {
		if name = strings.TrimSpace(name); name != "" && !ok[name] {
			s.Missing = append(s.Missing, name)
		}
	}
	return s
}

// ghRollupEntry is the raw gh JSON shape of one statusCheckRollup entry.
type ghRollupEntry struct {
	Typename   string `json:"__typename"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	DetailsURL string `json:"detailsUrl"`
	Context    string `json:"context"`
	State      string `json:"state"`
	TargetURL  string `json:"targetUrl"`
}

// ghPRView is the raw gh JSON shape of `gh pr view --json <ghPRViewFields>`.
type ghPRView struct {
	ghPR
	State             string          `json:"state"`
	Mergeable         string          `json:"mergeable"`
	MergeStateStatus  string          `json:"mergeStateStatus"`
	StatusCheckRollup []ghRollupEntry `json:"statusCheckRollup"`
	MergeCommit       *struct {
		OID string `json:"oid"`
	} `json:"mergeCommit"`
	MergedAt *time.Time `json:"mergedAt"`
}

// ParsePRView decodes the JSON printed by `gh pr view --json
// <ghPRViewFields>`.
func ParsePRView(data []byte) (*PRView, error) {
	var raw ghPRView
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(data))), &raw); err != nil {
		return nil, fmt.Errorf("gitx: gh pr view: decoding output: %w", err)
	}
	v := &PRView{
		PullRequest:      raw.pullRequest(),
		State:            strings.ToUpper(raw.State),
		Mergeable:        strings.ToUpper(raw.Mergeable),
		MergeStateStatus: strings.ToUpper(raw.MergeStateStatus),
	}
	if raw.MergeCommit != nil {
		v.MergeCommit = raw.MergeCommit.OID
	}
	if raw.MergedAt != nil {
		v.MergedAt = *raw.MergedAt
	}
	for _, e := range raw.StatusCheckRollup {
		c := PRCheck{Kind: e.Typename, Name: e.Name, Status: e.Status, Conclusion: e.Conclusion, URL: e.DetailsURL}
		if e.Typename == CheckKindStatus || (e.Typename == "" && e.Context != "") {
			c = PRCheck{Kind: CheckKindStatus, Name: e.Context, State: e.State, URL: e.TargetURL}
		}
		v.Checks = append(v.Checks, c)
	}
	return v, nil
}

// ViewPR reads one pull request with everything an auto-merge decision
// needs (`gh pr view <n> --json <fields>`).
func (g *GH) ViewPR(ctx context.Context, number int) (*PRView, error) {
	if number <= 0 {
		return nil, fmt.Errorf("gitx: ViewPR: invalid pull request number %d", number)
	}
	out, err := g.run(ctx, "", "pr", "view", fmt.Sprint(number), "--json", strings.Join(ghPRViewFields, ","))
	if err != nil {
		return nil, err
	}
	return ParsePRView([]byte(out))
}

// ErrNoHeadCommit refuses a merge that does not name the head commit it
// was judged on.
var ErrNoHeadCommit = errors.New("gitx: a merge must name the head commit it was judged on")

// MergePR squash-merges pull request number, exactly as `gh pr merge <n>
// --squash --match-head-commit <head>` (D-31). head is the commit the
// caller judged green; GitHub refuses the merge if the pull request has
// moved since. There is deliberately no option for --admin, --auto or
// --delete-branch.
func (g *GH) MergePR(ctx context.Context, number int, head string) error {
	if number <= 0 {
		return fmt.Errorf("gitx: MergePR: invalid pull request number %d", number)
	}
	if strings.TrimSpace(head) == "" {
		return ErrNoHeadCommit
	}
	_, err := g.run(ctx, "", "pr", "merge", fmt.Sprint(number), "--squash", "--match-head-commit", head)
	return err
}

// UpdateBranch asks GitHub to merge the base branch into pull request
// number (`gh pr update-branch <n>`): a merge made on the server, never a
// rebase and never a force push.
func (g *GH) UpdateBranch(ctx context.Context, number int) error {
	if number <= 0 {
		return fmt.Errorf("gitx: UpdateBranch: invalid pull request number %d", number)
	}
	_, err := g.run(ctx, "", "pr", "update-branch", fmt.Sprint(number))
	return err
}

// ErrBranchDiverged means the bead's local branch and the pull request's
// head have both moved: neither contains the other, so no fast-forward can
// bring them together.
var ErrBranchDiverged = errors.New("gitx: the bead's branch and its pull request's head have diverged")

// SyncBranch fast-forwards the bead's local branch, in its worktree, onto
// head — the pull request's head commit, which GitHub may have moved by
// merging the base into it ([GH.UpdateBranch]). Without it the engineer's
// next commits would sit on the old tip and their push would be refused as
// a non-fast-forward. The default remote's tracking refs are fetched first
// ([Repo.Fetch]), which is also what gives an engineer sent back to resolve
// a conflict a current <remote>/<default> to merge: agents may merge but
// not fetch. A branch that already contains head is left alone; one that
// has diverged from it fails with [ErrBranchDiverged], and nothing is
// changed. The fast-forward is `git reset --keep`, run in the bead's
// worktree only after head is proven to descend from the branch tip, so it
// can only move the bead's branch forward and refuses to touch uncommitted
// work.
func (d *PRDeliverer) SyncBranch(ctx context.Context, bead domain.Bead, head string) error {
	if strings.TrimSpace(head) == "" {
		return ErrNoHeadCommit
	}
	repo := d.m.Repo()
	branch, exists, err := d.m.BranchFor(ctx, bead)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("%w: %s in %s", ErrBranchMissing, branch, repo.Root)
	}
	if err := repo.Fetch(ctx); err != nil {
		return err
	}
	local, err := repo.RevParse(ctx, "refs/heads/"+branch)
	if err != nil {
		return err
	}
	if local == head {
		return nil
	}
	if _, err := repo.RevParse(ctx, head); err != nil {
		return fmt.Errorf("gitx: the pull request's head %s is not on the remote's %s: %w", shortSHA(head), branch, err)
	}
	if contains, err := repo.isAncestor(ctx, head, local); err != nil {
		return err
	} else if contains {
		return nil
	}
	if forward, err := repo.isAncestor(ctx, local, head); err != nil {
		return err
	} else if !forward {
		return fmt.Errorf("%w: %s is at %s, the pull request at %s", ErrBranchDiverged, branch, shortSHA(local), shortSHA(head))
	}
	wt, err := d.m.Open(ctx, bead.ID)
	if err != nil {
		return err
	}
	if cur, err := wt.CurrentBranch(ctx); err != nil {
		return err
	} else if cur != branch {
		return fmt.Errorf("gitx: the worktree of %s has %q checked out, not %s", bead.ID, cur, branch)
	}
	_, err = wt.Git(ctx, "reset", "--keep", "--quiet", head)
	return err
}

// maxUpdateMerges bounds how many update merges [PRDeliverer.ReviewedHead]
// walks back from a pull request's head to the approved commit: GitHub
// makes one per `gh pr update-branch`, and auto-merge asks for at most one
// per head.
const maxUpdateMerges = 20

// ReviewedHead reports whether head, a pull request's head commit, holds
// only work the run approved (D-31): it is the approved commit itself —
// the bead branch's tip that delivery pushed after the testers approved
// it, sc_pr_head — or it is a chain of the merges GitHub made because
// swarm-cannon asked it to (`gh pr update-branch`). updatedFrom are the
// heads swarm-cannon asked GitHub to update, as the run's state.json
// records them. Walking back from head, every commit before the approved
// one must be a merge with exactly two parents, one of them a head in
// updatedFrom and the other a commit on base, whose tree is exactly the
// automatic merge of the two; the walk then continues from the updatedFrom
// parent and must reach reviewed. Anything else — a commit somebody pushed
// onto the branch, a merge nobody asked swarm-cannon for (the "Update
// branch" button included), a merge of some other branch, a merge that
// resolves conflicts or changes more than merging its parents — makes it
// false, and why says which commit and why. The default remote's tracking
// refs are fetched first, so head and base are current.
func (d *PRDeliverer) ReviewedHead(ctx context.Context, reviewed, head, base string, updatedFrom []string) (bool, string, error) {
	switch {
	case strings.TrimSpace(reviewed) == "":
		return false, "no reviewed commit is recorded for the bead", nil
	case strings.TrimSpace(head) == "":
		return false, "GitHub reported no head commit", nil
	case head == reviewed:
		return true, "", nil
	}
	asked := make(map[string]bool, len(updatedFrom))
	for _, h := range updatedFrom {
		asked[h] = true
	}
	if len(asked) == 0 {
		return false, fmt.Sprintf("its head %s is not the approved commit %s, and swarm-cannon has asked GitHub for no branch update",
			shortSHA(head), shortSHA(reviewed)), nil
	}
	repo := d.m.Repo()
	if err := repo.Fetch(ctx); err != nil {
		return false, "", err
	}
	ref, err := d.TrackingRef(ctx, base)
	if err != nil {
		return false, "", err
	}
	ref = "refs/remotes/" + ref
	if _, err := repo.RevParse(ctx, head); err != nil {
		return false, "", fmt.Errorf("gitx: the pull request's head %s is not on the remote: %w", shortSHA(head), err)
	}
	cur := head
	for range maxUpdateMerges {
		out, err := repo.Git(ctx, "rev-list", "--parents", "--max-count=1", cur)
		if err != nil {
			return false, "", err
		}
		parents := strings.Fields(out)
		if len(parents) > 0 {
			parents = parents[1:] // the first field is cur itself
		}
		if len(parents) != 2 {
			return false, fmt.Sprintf("commit %s is neither the approved commit %s nor a merge GitHub made when swarm-cannon asked it to update the branch",
				shortSHA(cur), shortSHA(reviewed)), nil
		}
		prev := ""
		for _, pair := range [][2]string{{parents[0], parents[1]}, {parents[1], parents[0]}} {
			if !asked[pair[0]] {
				continue
			}
			onBase, err := repo.isAncestor(ctx, pair[1], ref)
			if err != nil {
				return false, "", err
			}
			if onBase {
				prev = pair[0]
				break
			}
		}
		if prev == "" {
			return false, fmt.Sprintf("merge commit %s is not an update swarm-cannon asked for: its parents are not a head it asked GitHub to update and a commit on %s",
				shortSHA(cur), base), nil
		}
		tree, err := repo.Git(ctx, "rev-parse", "--verify", "--end-of-options", cur+"^{tree}")
		if err != nil {
			return false, "", err
		}
		merged, err := repo.Git(ctx, "merge-tree", "--write-tree", "--no-messages", parents[0], parents[1])
		if isExit(err, 1) {
			return false, fmt.Sprintf("merge commit %s resolves conflicts the run did not review", shortSHA(cur)), nil
		} else if err != nil {
			return false, "", err
		}
		if tree0, _, _ := strings.Cut(strings.TrimSpace(merged), "\n"); tree0 != strings.TrimSpace(tree) {
			return false, fmt.Sprintf("merge commit %s changes more than merging its parents", shortSHA(cur)), nil
		}
		if prev == reviewed {
			return true, "", nil
		}
		cur = prev
	}
	return false, fmt.Sprintf("more than %d update merges since the approved commit %s", maxUpdateMerges, shortSHA(reviewed)), nil
}

// BranchTip is the commit the bead's local branch is at. In delivering it
// is the commit the testers approved, which a re-delivery may have pushed
// to the pull request a moment before it records it as sc_pr_head.
func (d *PRDeliverer) BranchTip(ctx context.Context, bead domain.Bead) (string, error) {
	branch, exists, err := d.m.BranchFor(ctx, bead)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", fmt.Errorf("%w: %s", ErrBranchMissing, branch)
	}
	return d.m.Repo().RevParse(ctx, "refs/heads/"+branch)
}

// ContainsBase reports whether head, a pull request's head commit, already
// contains the tip of base on the default remote (D-31): `git merge-base
// --is-ancestor <remote>/<base> <head>` after fetching the tracking refs.
// A head that does not was tested against an older base: its checks say
// nothing about the squash of it onto the base as it is now, and GitHub
// only reports such a pull request BEHIND when branch protection requires
// branches to be up to date. Auto-merge asks GitHub to update it first.
func (d *PRDeliverer) ContainsBase(ctx context.Context, head, base string) (bool, error) {
	if strings.TrimSpace(head) == "" {
		return false, ErrNoHeadCommit
	}
	repo := d.m.Repo()
	if err := repo.Fetch(ctx); err != nil {
		return false, err
	}
	ref, err := d.TrackingRef(ctx, base)
	if err != nil {
		return false, err
	}
	ref = "refs/remotes/" + ref
	if _, err := repo.RevParse(ctx, ref); err != nil {
		return false, fmt.Errorf("gitx: the remote has no %s: %w", base, err)
	}
	if _, err := repo.RevParse(ctx, head); err != nil {
		return false, fmt.Errorf("gitx: the pull request's head %s is not on the remote: %w", shortSHA(head), err)
	}
	return repo.isAncestor(ctx, ref, head)
}

// BranchAhead reports whether the bead's local branch has moved past head,
// a pull request's head commit: head is a strict ancestor of the branch
// tip. In delivering that means a re-delivery is under way — the engineer
// committed a fix the testers approved, and the push that puts it on the
// pull request has not happened yet — so the pull request's head is not
// the work the run means to ship. A head the local repository does not
// have, or one that has diverged from the branch, is not "ahead": the
// approved-tip guard judges those.
func (d *PRDeliverer) BranchAhead(ctx context.Context, bead domain.Bead, head string) (bool, error) {
	tip, err := d.BranchTip(ctx, bead)
	if err != nil {
		return false, err
	}
	if tip == head || strings.TrimSpace(head) == "" {
		return false, nil
	}
	repo := d.m.Repo()
	if _, err := repo.RevParse(ctx, head); errors.Is(err, ErrUnknownRevision) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return repo.isAncestor(ctx, head, tip)
}

// Conventional Commit types a pull request title may carry, the ones the
// common title checks accept (amannn/action-semantic-pull-request's
// defaults).
var conventionalTypes = []string{"feat", "fix", "docs", "style", "refactor", "perf", "test", "build", "ci", "chore", "revert"}

// conventionalRe matches a title that is already "<type>[(scope)][!]: …",
// capturing the type, the scope and the subject.
var conventionalRe = regexp.MustCompile(`^([a-z]+)(\([^)]*\))?!?: (\S.*)$`)

// ConventionalType maps a bead's issue type onto a Conventional Commit type
// (D-31): bug → fix, feature → feat, chore and task → chore, anything else
// feat.
func ConventionalType(t domain.BeadType) string {
	switch t {
	case domain.BeadTypeBug:
		return "fix"
	case domain.BeadTypeChore, domain.BeadTypeTask:
		return "chore"
	}
	return "feat"
}

// ConventionalPRTitle is [PRTitle] in Conventional Commit form:
// "<type>: <subject>", the type always from [ConventionalType]. Bead titles
// come from the planning agents, so a title that already looks
// conventional keeps only its scope and subject: its type is replaced and a
// breaking-change "!" is dropped, because the squash merge makes this the
// commit subject release-please reads, and an agent must not be able to
// pick the version bump. The subject's first letter is lowercased unless
// it starts an acronym ("API keys" stays). The result is capped like
// PRTitle's.
func ConventionalPRTitle(bead domain.Bead) string {
	title := strings.Join(strings.Fields(bead.Title), " ")
	if title == "" {
		title = "bead " + string(bead.ID)
	}
	scope := ""
	if m := conventionalRe.FindStringSubmatch(title); m != nil && isConventionalType(m[1]) {
		scope, title = m[2], m[3]
	}
	return capTitle(ConventionalType(bead.Type) + scope + ": " + lowerFirst(title))
}

// lowerFirst lowercases the first letter of s unless the next one is
// uppercase too, which makes it an acronym.
func lowerFirst(s string) string {
	r, size := utf8.DecodeRuneInString(s)
	if next, _ := utf8.DecodeRuneInString(s[size:]); unicode.IsUpper(next) {
		return s
	}
	return string(unicode.ToLower(r)) + s[size:]
}

func isConventionalType(t string) bool {
	for _, k := range conventionalTypes {
		if k == t {
			return true
		}
	}
	return false
}

// BranchFor is [Manager.BranchFor] of the deliverer's manager: the branch
// the bead's work is on, which is the head its pull request must have.
func (d *PRDeliverer) BranchFor(ctx context.Context, bead domain.Bead) (string, bool, error) {
	return d.m.BranchFor(ctx, bead)
}

// TrackingRef names branch as the default remote's tracking ref
// ("origin/main"), the spelling an engineer merges after [PRDeliverer.SyncBranch]
// has fetched it.
func (d *PRDeliverer) TrackingRef(ctx context.Context, branch string) (string, error) {
	remote, err := d.m.Repo().DefaultRemote(ctx)
	if err != nil {
		return "", err
	}
	return remote + "/" + branch, nil
}
