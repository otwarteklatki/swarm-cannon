// Package workflow implements AIgency's Engineer, Tester, Production Apply,
// and Playwright Site Walk agent roles on top of swarm-cannon's cartridge and
// gitx packages.
package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"slop-cannon/internal/agents"
	acfg "slop-cannon/internal/aigency/config"
	"slop-cannon/internal/aigency/state"
	"slop-cannon/internal/beads"
	"slop-cannon/internal/cartridge"
	"slop-cannon/internal/cartridge/structured"
	"slop-cannon/internal/domain"
	"slop-cannon/internal/gitx"
)

// LogSink receives redacted live output lines from running agent firings
// (consumed by the read-only live-log HTTP/SSE server).
type LogSink interface {
	AppendLine(beadID, firingID, role, line string)
}

// FireResult captures the final output and metadata of one cartridge firing.
type FireResult struct {
	Output   string
	ExitCode int
	Duration time.Duration
}

// Runner launches a single agent firing through a cartridge.
type Runner interface {
	Fire(ctx context.Context, beadID, firingID, role string, spec cartridge.RunSpec) (FireResult, error)
}

// CartridgeRunner adapts any cartridge.Cartridge (such as dandelion or claude)
// into a Runner, redacting and forwarding streamed lines to LogSink.
type CartridgeRunner struct {
	Cartridge cartridge.Cartridge
	Sink      LogSink
}

// Fire starts the cartridge session, streams redacted text lines to Sink, and
// returns the concatenated assistant output.
func (r *CartridgeRunner) Fire(ctx context.Context, beadID, firingID, role string, spec cartridge.RunSpec) (FireResult, error) {
	if r.Cartridge == nil {
		return FireResult{}, errors.New("workflow: nil cartridge")
	}
	start := time.Now()
	sess, err := r.Cartridge.Run(ctx, spec)
	if err != nil {
		return FireResult{}, err
	}
	var sf *agents.SecretFilter
	var out strings.Builder
	for ev := range sess.Events() {
		if ev.Text != "" {
			clean := sf.Text(ev.Text)
			out.WriteString(clean)
			if !strings.HasSuffix(clean, "\n") {
				out.WriteByte('\n')
			}
			if r.Sink != nil {
				for _, line := range strings.Split(strings.TrimRight(clean, "\n"), "\n") {
					r.Sink.AppendLine(beadID, firingID, role, line)
				}
			}
		}
	}
	res, err := sess.Wait()
	text := out.String()
	if strings.TrimSpace(res.Output) != "" {
		text = sf.Text(res.Output)
	}
	return FireResult{
		Output:   text,
		ExitCode: res.ExitCode,
		Duration: time.Since(start),
	}, err
}

// GoLiveCheck reports whether a reviewed and approved change is permitted to
// merge (site repo) or apply to production (server system).
type GoLiveCheck struct {
	Allowed bool
	Reason  string
}

// CanGoLive enforces the three hard production gates (ADR 0001, ADR 0002, ADR 0005):
//  1. Service-wide go-live switch (production_changes_enabled = true)
//  2. Per-system autonomy (acts_alone vs prepare_only)
//  3. Daemon pause state (not paused)
func CanGoLive(root acfg.RootConfig, sys *acfg.SystemConfig, paused bool) GoLiveCheck {
	if paused {
		return GoLiveCheck{Allowed: false, Reason: "service is paused"}
	}
	if !root.ProductionChangesEnabled {
		return GoLiveCheck{Allowed: false, Reason: "production_changes_enabled is false in aigency.toml (waiting for go-live)"}
	}
	if sys.Autonomy != acfg.AutonomyActsAlone {
		return GoLiveCheck{Allowed: false, Reason: fmt.Sprintf("system %q autonomy is %q (a person applies approved changes)", sys.ID, sys.Autonomy)}
	}
	return GoLiveCheck{Allowed: true}
}

// EngineerReport is the structured result returned by an Engineer firing.
type EngineerReport struct {
	Summary      string   `json:"summary"`
	FilesChanged []string `json:"files_changed,omitempty"`
	HowToVerify  string   `json:"how_to_verify,omitempty"`
	ScriptPath   string   `json:"script_path,omitempty"`
	NotesPath    string   `json:"notes_path,omitempty"`
	Pushback     string   `json:"pushback,omitempty"`
	NeedsPerson  bool     `json:"needs_person,omitempty"`
	BlockReason  string   `json:"block_reason,omitempty"`
}

// ParseEngineerReport extracts and validates an EngineerReport from agent output.
func ParseEngineerReport(output string) (*EngineerReport, error) {
	blk, err := structured.Extract(output)
	if err != nil {
		return nil, fmt.Errorf("workflow: extracting engineer report: %w", err)
	}
	var rep EngineerReport
	if err := json.Unmarshal(blk.JSON, &rep); err != nil {
		return nil, fmt.Errorf("workflow: decoding engineer report: %w", err)
	}
	if strings.TrimSpace(rep.Summary) == "" {
		return nil, errors.New("workflow: engineer report missing summary")
	}
	return &rep, nil
}

// TesterVerdict is one independent Tester's review result for one lens.
type TesterVerdict struct {
	Lens     string   `json:"lens"`
	Outcome  string   `json:"outcome"` // "approved" | "changes_requested"
	Summary  string   `json:"summary"`
	Items    []string `json:"items,omitempty"`
	Disputed bool     `json:"disputed,omitempty"`
}

// ParseTesterVerdict extracts and validates a TesterVerdict from agent output.
func ParseTesterVerdict(output, lens string) (*TesterVerdict, error) {
	blk, err := structured.Extract(output)
	if err != nil {
		return nil, fmt.Errorf("workflow: extracting tester verdict (%s): %w", lens, err)
	}
	var v TesterVerdict
	if err := json.Unmarshal(blk.JSON, &v); err != nil {
		return nil, fmt.Errorf("workflow: decoding tester verdict (%s): %w", lens, err)
	}
	if v.Lens == "" {
		v.Lens = lens
	}
	switch v.Outcome {
	case "approved", "changes_requested":
	default:
		return nil, fmt.Errorf("workflow: tester verdict (%s) invalid outcome %q", lens, v.Outcome)
	}
	if strings.TrimSpace(v.Summary) == "" {
		return nil, fmt.Errorf("workflow: tester verdict (%s) missing summary", lens)
	}
	return &v, nil
}

// ApplyOutcome classifies the result of a post-merge production apply agent.
type ApplyOutcome string

// ApplyOutcome values reported by the post-merge production apply agent.
const (
	ApplyOutcomeApplied     ApplyOutcome = "applied"
	ApplyOutcomeUndone      ApplyOutcome = "undone"
	ApplyOutcomeNeedsPerson ApplyOutcome = "needs_person"
)

// ApplyReport is the structured result of a fresh Engineer firing in production
// apply mode (ADR 0005), where the agent is free to adapt on production.
type ApplyReport struct {
	Outcome             ApplyOutcome `json:"outcome"`
	Summary             string       `json:"summary"`
	SnapshotPath        string       `json:"snapshot_path,omitempty"`
	CommandsRun         []string     `json:"commands_run,omitempty"`
	Adaptations         []string     `json:"adaptations,omitempty"`
	VerificationSummary string       `json:"verification_summary,omitempty"`
	FollowUpNotes       string       `json:"follow_up_notes,omitempty"`
}

// ParseApplyReport extracts and validates an ApplyReport from agent output.
func ParseApplyReport(output string) (*ApplyReport, error) {
	blk, err := structured.Extract(output)
	if err != nil {
		return nil, fmt.Errorf("workflow: extracting apply report: %w", err)
	}
	var r ApplyReport
	if err := json.Unmarshal(blk.JSON, &r); err != nil {
		return nil, fmt.Errorf("workflow: decoding apply report: %w", err)
	}
	switch r.Outcome {
	case ApplyOutcomeApplied, ApplyOutcomeUndone, ApplyOutcomeNeedsPerson:
	default:
		return nil, fmt.Errorf("workflow: invalid apply outcome %q", r.Outcome)
	}
	if strings.TrimSpace(r.Summary) == "" {
		return nil, errors.New("workflow: apply report missing summary")
	}
	return &r, nil
}

// ChangeArtifactPaths returns the canonical systems/<id>/changes/<bead-id>-<slug>.{sh,md,applied.md}
// paths for a server change (Q17, ADR 0002, ADR 0005).
func ChangeArtifactPaths(systemsDir, systemID string, bead domain.Bead) (scriptPath, notesPath, appliedPath string) {
	base := string(bead.ID)
	if slug := gitx.Slug(bead.Title); slug != "" {
		base += "-" + slug
	}
	dir := filepath.Join(systemsDir, "systems", systemID, "changes")
	return filepath.Join(dir, base+".sh"),
		filepath.Join(dir, base+".md"),
		filepath.Join(dir, base+".applied.md")
}

// WriteAppliedRecord writes systems/<id>/changes/<bead-id>-<slug>.applied.md
// with secret redaction applied before writing to disk.
func WriteAppliedRecord(path string, bead domain.Bead, sys *acfg.SystemConfig, rep *ApplyReport, at time.Time) error {
	var b strings.Builder
	fmt.Fprintf(&b, "# Production Apply Record: %s — %s\n\n", bead.ID, bead.Title)
	fmt.Fprintf(&b, "- **System:** `%s` (%s)\n", sys.ID, sys.Name)
	fmt.Fprintf(&b, "- **Applied at:** %s\n", at.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "- **Outcome:** `%s`\n", rep.Outcome)
	if rep.SnapshotPath != "" {
		fmt.Fprintf(&b, "- **Pre-change snapshot:** `%s`\n", rep.SnapshotPath)
	}
	fmt.Fprintf(&b, "\n## Summary\n\n%s\n", strings.TrimSpace(rep.Summary))
	if len(rep.Adaptations) > 0 {
		b.WriteString("\n## Adaptations vs. Merged Script\n\n")
		for _, a := range rep.Adaptations {
			fmt.Fprintf(&b, "- %s\n", a)
		}
	} else {
		b.WriteString("\n## Adaptations vs. Merged Script\n\n- None (applied as merged).\n")
	}
	if len(rep.CommandsRun) > 0 {
		b.WriteString("\n## Commands Run\n\n```sh\n")
		for _, c := range rep.CommandsRun {
			b.WriteString(c + "\n")
		}
		b.WriteString("```\n")
	}
	if strings.TrimSpace(rep.VerificationSummary) != "" {
		fmt.Fprintf(&b, "\n## Verification Output\n\n%s\n", strings.TrimSpace(rep.VerificationSummary))
	}
	if strings.TrimSpace(rep.FollowUpNotes) != "" {
		fmt.Fprintf(&b, "\n## Follow-Up Notes\n\n%s\n", strings.TrimSpace(rep.FollowUpNotes))
	}

	var sf *agents.SecretFilter
	clean := sf.Text(b.String())
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(clean), 0o644)
}

// BuildEngineerPrompt builds the prompt for either a code PR or a server-change staging PR.
func BuildEngineerPrompt(sys *acfg.SystemConfig, issue beads.Issue, workKind string, feedback []string, steering []string) (sysPrompt, userPrompt string) {
	modeNote := "Implement the maintenance change cleanly in this git worktree, run tests/checks, and commit your changes."
	if workKind == "server" {
		if sys.Autonomy == acfg.AutonomyPrepareOnly {
			modeNote = fmt.Sprintf(`This is a prepare_only server system (%s). NEVER execute mutations on the host.
Inspect read-only if needed and commit a reviewed script + runbook at systems/%s/changes/<bead-id>-<slug>.sh and .md in this systems-repo worktree.`, sys.ID, sys.ID)
		} else {
			modeNote = fmt.Sprintf(`This is a server change for %s.
1. Refresh staging from production (rewriting hostnames and disabling outbound mail/webhooks). NEVER mutate production during staging work.
2. Run pre-install block-diff and staging baseline/verify contract checks (GraphQL schema, WP_Block_Type_Registry CONTRACT-CHANGE, ACF, REST, PHP fatals, HTTPS).
3. Commit an idempotent, version-pinned script (taking a verified snapshot before mutating) at systems/%s/changes/<bead-id>-<slug>.sh and your staging observations at .md.`, sys.ID, sys.ID)
		}
	}

	sysPrompt = fmt.Sprintf(`You are an AIgency Engineer working on system %q (%s, autonomy=%s).
%s
Never commit secret values or specific CVE identifiers into the systems repository.
End your response with a single `+"```"+`%s JSON object matching:
{"summary":"...","files_changed":["..."],"how_to_verify":"...","script_path":"...","notes_path":"...","pushback":"...","needs_person":false,"block_reason":""}

%s`, sys.ID, sys.Name, sys.Autonomy, modeNote, structured.Fence, beads.PromptNote)

	var u strings.Builder
	fmt.Fprintf(&u, "# Card %s: %s\n\n## Description\n\n%s\n", issue.ID, issue.Title, issue.Description)
	if issue.Acceptance != "" {
		fmt.Fprintf(&u, "\n## Acceptance Criteria\n\n%s\n", issue.Acceptance)
	}
	fmt.Fprintf(&u, "\n## Standing Rules\n\n%s\n", sys.Rules)
	fmt.Fprintf(&u, "\n## Standing Context\n\n%s\n", sys.Vibes)
	if len(steering) > 0 {
		u.WriteString("\n## Operator Steering Comments (highest priority)\n\n")
		for _, s := range steering {
			fmt.Fprintf(&u, "- %s\n", s)
		}
	}
	if len(feedback) > 0 {
		u.WriteString("\n## Tester Review Feedback to Address (or push back with evidence)\n\n")
		for _, fb := range feedback {
			fmt.Fprintf(&u, "- %s\n", fb)
		}
	}
	return sysPrompt, u.String()
}

// BuildTesterPrompt builds an independent reviewer prompt for one lens (ux, qa, test).
func BuildTesterPrompt(sys *acfg.SystemConfig, issue beads.Issue, lens, diff, engineerSummary string) (sysPrompt, userPrompt string) {
	sysPrompt = fmt.Sprintf(`You are an independent AIgency Tester reviewing work on %q from the %q lens.
You did NOT write this change. Check it rigorously against acceptance criteria and standing rules.
Return ONLY a single `+"```"+`%s JSON object:
{"lens":"%s","outcome":"approved"|"changes_requested","summary":"...","items":["..."],"disputed":false}

%s`, sys.ID, lens, structured.Fence, lens, beads.PromptNote)

	var u strings.Builder
	fmt.Fprintf(&u, "# Review (%s): %s — %s\n\n## Acceptance Criteria\n\n%s\n", lens, issue.ID, issue.Title, issue.Acceptance)
	fmt.Fprintf(&u, "\n## Standing Rules\n\n%s\n", sys.Rules)
	fmt.Fprintf(&u, "\n## Engineer Summary\n\n%s\n", engineerSummary)
	fmt.Fprintf(&u, "\n## Diff\n\n```diff\n%s\n```\n", diff)
	return sysPrompt, u.String()
}

// BuildApplyPrompt builds the fresh production-apply agent prompt (ADR 0005),
// giving the agent full freedom to adapt on production without scripted rollback.
func BuildApplyPrompt(sys *acfg.SystemConfig, issue beads.Issue, scriptContent, stagingNotes, baselineJSON string) (sysPrompt, userPrompt string) {
	sysPrompt = fmt.Sprintf(`You are a fresh AIgency Engineer applying an approved, merged server change to production system %q (%s).
Rules (ADR 0005, Q12, Q14, Q17):
1. Take a verified production snapshot and baseline BEFORE mutating production.
2. Apply the merged script and run post-apply verification.
3. You are FREE TO ADAPT if production differs from staging (e.g. minor version drift, per-blog cache warm-up, or a surprise). There is no scripted rollback — decide what is best for system health (fix forward, or restore cleanly from the snapshot you just took and set outcome="undone").
4. If you cannot leave production healthy, stop and set outcome="needs_person".
5. Never touch other panels or hosts outside standing rules.
6. Return ONLY a single `+"```"+`%s JSON object:
{"outcome":"applied"|"undone"|"needs_person","summary":"...","snapshot_path":"...","commands_run":["..."],"adaptations":["..."],"verification_summary":"...","follow_up_notes":"..."}`,
		sys.ID, sys.Name, structured.Fence)

	var u strings.Builder
	fmt.Fprintf(&u, "# Production Apply: %s — %s\n", issue.ID, issue.Title)
	fmt.Fprintf(&u, "\n## Standing Rules\n\n%s\n", sys.Rules)
	fmt.Fprintf(&u, "\n## Merged Script\n\n```sh\n%s\n```\n", scriptContent)
	fmt.Fprintf(&u, "\n## Staging Observations\n\n%s\n", stagingNotes)
	if strings.TrimSpace(baselineJSON) != "" {
		fmt.Fprintf(&u, "\n## Pre-Change Baseline\n\n```json\n%s\n```\n", baselineJSON)
	}
	return sysPrompt, u.String()
}

// PostApprovalState returns the canonical bead state for a post-review
// server or site change taking go-live gates into account.
func PostApprovalState(root acfg.RootConfig, sys *acfg.SystemConfig, paused bool) string {
	if check := CanGoLive(root, sys, paused); !check.Allowed {
		return state.StatusPrepared
	}
	return state.StatusDelivering
}
