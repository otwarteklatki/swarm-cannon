package watcher

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"slop-cannon/internal/aigency/collectors"
	acfg "slop-cannon/internal/aigency/config"
	"slop-cannon/internal/beads"
	"slop-cannon/internal/cartridge/structured"
)

// PendingHumanTask represents a ClickUp task created by an allowlisted human
// operator that has not yet been written up as a bead.
type PendingHumanTask struct {
	ClickUpID   string `json:"clickup_id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Author      string `json:"author"`
}

// ActiveWatch summarizes a bead currently in the 24-hour post-change Watch.
type ActiveWatch struct {
	BeadID       string `json:"bead_id"`
	Title        string `json:"title"`
	Severity     string `json:"severity"`
	WatchUntil   string `json:"watch_until"`
	WatchExpired bool   `json:"watch_expired"`
	Baseline     string `json:"baseline,omitempty"`
	AppliedPath  string `json:"applied_path,omitempty"`
	PRURL        string `json:"pr_url,omitempty"`
}

// ScanInput carries everything the Watcher agent needs for one read-only scan.
type ScanInput struct {
	System       *acfg.SystemConfig
	Bundle       collectors.Bundle
	OpenBeads    []beads.Issue
	ActiveWatch  []ActiveWatch
	HumanTasks   []PendingHumanTask
	Now          time.Time
}

// PromptPair holds the system and user prompts for a cartridge firing.
type PromptPair struct {
	System string
	User   string
}

// BuildScanPrompt constructs the Watcher's read-only prompt for one system scan.
func BuildScanPrompt(in ScanInput) (PromptPair, error) {
	bundleJSON, err := in.Bundle.RedactedJSON()
	if err != nil {
		return PromptPair{}, fmt.Errorf("watcher: serializing evidence bundle: %w", err)
	}

	openSummary := make([]map[string]any, 0, len(in.OpenBeads))
	for _, is := range in.OpenBeads {
		fp, _ := is.Metadata.String("sc_fingerprint")
		sev, _ := is.Metadata.String("sc_severity")
		openSummary = append(openSummary, map[string]any{
			"id":          is.ID,
			"title":       is.Title,
			"status":      is.Status,
			"fingerprint": fp,
			"severity":    sev,
		})
	}
	openJSON, _ := json.MarshalIndent(openSummary, "", "  ")
	watchJSON, _ := json.MarshalIndent(in.ActiveWatch, "", "  ")
	humanJSON, _ := json.MarshalIndent(in.HumanTasks, "", "  ")

	sysPrompt := fmt.Sprintf(`You are AIgency's read-only Watcher (Product Owner role) for system %q (%s, kind=%s, autonomy=%s).
You NEVER modify files, code, servers, or external trackers directly; return a single structured JSON result inside a `+"```"+`%s fence.

Standing direction and hard rules:
1. Maintenance only: updates, security advisories, replacing abandoned (>12m) or closed WordPress plugins (including frontend changes), Dependabot alerts, new application/PHP/Cloud Run errors, High/Critical security findings, broken site walk flows, and onboarding safety gaps (CI checks, Sentry, Dependabot, staging URL parameterization, debug log). Decline feature requests cleanly.
2. Onboarding safety gaps come first before risky upgrades.
3. Errors vs. security noise:
   - Every distinct NEW Sentry, Cloud Run, or PHP error on an onboarded system gets its own card (action="create") unless an open bead already covers the same fingerprint (action="update").
   - Routine SECURITY noise (bot scans, blocked brute-force login attempts) is logged without creating a card (action="log_noise").
4. Deduplication: assign a stable canonical fingerprint (e.g. "airtable:<id>", "sentry:<id>", "dependabot:<repo>#<n>", "wp-plugin:<install>:<slug>", "onboarding:<system>:<gap>", "site-walk:<system>:<flow>"). If an open bead already matches, use action="update" with existing_bead_id.
5. Security triage format: always fill not_checked (every source with status="couldnt_check" or "not_configured"), situation, facts (citing raw source & time window), assessment, and recommendation. "Couldn't check" is never fine.
6. 24-hour Watch judgment: there are no hardcoded thresholds. Compare current raw signals against each active watch bead's before-change baseline and decide whether errors rose or a flow degraded. If so, emit outcome="regression" with regression_title and regression_details. Once watch_expired=true, emit "healthy_done" ONLY if all configured signals were checked and healthy; emit "needs_person" if any configured signal could not be checked.
7. Never include raw secrets or credentials in your output.

%s`, in.System.ID, in.System.Name, in.System.Kind, in.System.Autonomy, structured.Fence, beads.PromptNote)

	var user strings.Builder
	fmt.Fprintf(&user, "# Watcher Scan: %s (%s)\n", in.System.Name, in.Now.UTC().Format(time.RFC3339))
	fmt.Fprintf(&user, "\n## Standing Rules (`rules.md`)\n\n%s\n", in.System.Rules)
	fmt.Fprintf(&user, "\n## Standing Context (`vibes.md`)\n\n%s\n", in.System.Vibes)
	fmt.Fprintf(&user, "\n## Open & Active Beads\n\n```json\n%s\n```\n", string(openJSON))
	if len(in.ActiveWatch) > 0 {
		fmt.Fprintf(&user, "\n## Active 24-Hour Watches (compare fresh evidence against before-change baselines)\n\n```json\n%s\n```\n", string(watchJSON))
	}
	if len(in.HumanTasks) > 0 {
		fmt.Fprintf(&user, "\n## New Human Tasks Pending Write-Up / Maintenance-Only Screening\n\n```json\n%s\n```\n", string(humanJSON))
	}
	fmt.Fprintf(&user, "\n## Raw Unfiltered Evidence Bundle\n\n```json\n%s\n```\n", bundleJSON)
	fmt.Fprintf(&user, "\nRespond with ONLY a single ```%s JSON object matching {summary, findings, watch_verdicts, human_task_decisions}.\n", structured.Fence)

	return PromptPair{System: sysPrompt, User: user.String()}, nil
}

// ArbitrationInput carries the context for a Watcher binding Product Owner ruling.
type ArbitrationInput struct {
	System          *acfg.SystemConfig
	Bead            beads.Issue
	Round           int
	MaxRounds       int
	EngineerSummary string
	TesterVerdicts  string
	DiffSummary     string
}

// BuildArbitrationPrompt constructs the Watcher's binding PO dispute ruling prompt.
func BuildArbitrationPrompt(in ArbitrationInput) PromptPair {
	sysPrompt := fmt.Sprintf(`You are AIgency's Watcher acting as Product Owner for system %q.
An Engineer and Tester disagreed or hit the review round limit (%d/%d). Your ruling is final and binding.
Return ONLY a single JSON object in a `+"```"+`%s block:
{"bead_id": "...", "decision": "approve_with_notes"|"narrow_scope"|"send_back"|"needs_person", "reasoning": "...", "narrowed_acceptance": "...", "instructions": "..."}`,
		in.System.ID, in.Round, in.MaxRounds, structured.Fence)

	var user strings.Builder
	fmt.Fprintf(&user, "# Arbitration Request: %s — %s\n", in.Bead.ID, in.Bead.Title)
	fmt.Fprintf(&user, "\n## Standing Rules\n\n%s\n", in.System.Rules)
	fmt.Fprintf(&user, "\n## Acceptance Criteria\n\n%s\n", in.Bead.Acceptance)
	fmt.Fprintf(&user, "\n## Engineer Summary / Pushback\n\n%s\n", in.EngineerSummary)
	fmt.Fprintf(&user, "\n## Tester Verdicts\n\n%s\n", in.TesterVerdicts)
	if strings.TrimSpace(in.DiffSummary) != "" {
		fmt.Fprintf(&user, "\n## Diff / Verification Summary\n\n%s\n", in.DiffSummary)
	}
	return PromptPair{System: sysPrompt, User: user.String()}
}
