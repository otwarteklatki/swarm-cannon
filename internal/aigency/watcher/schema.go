// Package watcher implements AIgency's read-only Watcher role: prompt building,
// structured report parsing, structured security triage formatting, fingerprint
// deduplication, 24-hour Watch verdicts, and binding PO dispute arbitration.
package watcher

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"slop-cannon/internal/aigency/state"
	"slop-cannon/internal/cartridge/structured"
)

// FindingAction decides what the daemon does with a Watcher finding.
type FindingAction string

// FindingAction values emitted by the Watcher agent.
const (
	ActionCreate         FindingAction = "create"
	ActionUpdate         FindingAction = "update"
	ActionLogNoise       FindingAction = "log_noise"
	ActionDeclineFeature FindingAction = "decline_feature"
)

// Finding is one item emitted by the Watcher agent for a system scan.
type Finding struct {
	Action         FindingAction `json:"action"`
	System         string        `json:"system"`
	Title          string        `json:"title"`
	Fingerprint    string        `json:"fingerprint"`
	Source         string        `json:"source"`
	Severity       string        `json:"severity"`
	WorkKind       string        `json:"work_kind"` // "code" | "server" | "mixed"
	TargetRepo     string        `json:"target_repo,omitempty"`
	Priority       int           `json:"priority,omitempty"`
	Summary        string        `json:"summary,omitempty"`
	NotChecked     []string      `json:"not_checked,omitempty"`
	Situation      string        `json:"situation,omitempty"`
	Facts          []string      `json:"facts,omitempty"`
	Assessment     string        `json:"assessment,omitempty"`
	Recommendation string        `json:"recommendation,omitempty"`
	Acceptance     string        `json:"acceptance,omitempty"`
	AirtableID     string        `json:"airtable_id,omitempty"`
	AirtableURL    string        `json:"airtable_url,omitempty"`
	ExistingBeadID string        `json:"existing_bead_id,omitempty"`
	IsSecurity     bool          `json:"is_security,omitempty"`
}

// WatchOutcome is the Watcher's verdict on one active 24-hour Watch bead.
type WatchOutcome string

// WatchOutcome values for an active 24-hour Watch card.
const (
	WatchStillWatching WatchOutcome = "watching"
	WatchHealthyDone   WatchOutcome = "healthy_done"
	WatchNeedsPerson   WatchOutcome = "needs_person"
	WatchRegression    WatchOutcome = "regression"
)

// WatchVerdict is the Watcher's evaluation of an active 24-hour Watch bead.
type WatchVerdict struct {
	BeadID            string       `json:"bead_id"`
	Outcome           WatchOutcome `json:"outcome"`
	Reason            string       `json:"reason"`
	MissingSignals    []string     `json:"missing_signals,omitempty"`
	RegressionTitle   string       `json:"regression_title,omitempty"`
	RegressionDetails string       `json:"regression_details,omitempty"`
	RegressionRepo    string       `json:"regression_repo,omitempty"`
}

// HumanTaskDecision is the Watcher's write-up or Q30 decline of a human-added ClickUp card.
type HumanTaskDecision struct {
	ClickUpID     string `json:"clickup_id"`
	Accepted      bool   `json:"accepted"`
	DeclineReason string `json:"decline_reason,omitempty"`
	Title         string `json:"title,omitempty"`
	Description   string `json:"description,omitempty"`
	Acceptance    string `json:"acceptance,omitempty"`
	WorkKind      string `json:"work_kind,omitempty"`
	TargetRepo    string `json:"target_repo,omitempty"`
	Severity      string `json:"severity,omitempty"`
	Priority      int    `json:"priority,omitempty"`
}

// Report is the structured JSON payload returned by a Watcher scan firing.
type Report struct {
	Summary            string              `json:"summary"`
	Findings           []Finding           `json:"findings,omitempty"`
	WatchVerdicts      []WatchVerdict      `json:"watch_verdicts,omitempty"`
	HumanTaskDecisions []HumanTaskDecision `json:"human_task_decisions,omitempty"`
}

// ArbitrationDecision is the Watcher's binding Product Owner ruling on a review dispute.
type ArbitrationDecision string

// ArbitrationDecision values for binding Product Owner dispute rulings.
const (
	ArbitrateApproveWithNotes ArbitrationDecision = "approve_with_notes"
	ArbitrateNarrowScope      ArbitrationDecision = "narrow_scope"
	ArbitrateSendBack         ArbitrationDecision = "send_back"
	ArbitrateNeedsPerson      ArbitrationDecision = "needs_person"
)

// ArbitrationRuling is the structured JSON returned by a Watcher arbitration firing.
type ArbitrationRuling struct {
	BeadID             string              `json:"bead_id"`
	Decision           ArbitrationDecision `json:"decision"`
	Reasoning          string              `json:"reasoning"`
	NarrowedAcceptance string              `json:"narrowed_acceptance,omitempty"`
	Instructions       string              `json:"instructions,omitempty"`
}

// ParseReport extracts and validates a Watcher Report from raw agent output.
func ParseReport(output string) (*Report, error) {
	blk, err := structured.Extract(output)
	if err != nil {
		return nil, fmt.Errorf("watcher: extracting structured report: %w", err)
	}
	var rep Report
	if err := json.Unmarshal(blk.JSON, &rep); err != nil {
		return nil, fmt.Errorf("watcher: decoding report JSON: %w", err)
	}
	for i := range rep.Findings {
		f := &rep.Findings[i]
		f.Severity = normalizeSeverity(f.Severity)
		switch f.Action {
		case ActionCreate, ActionUpdate, ActionLogNoise, ActionDeclineFeature:
		default:
			return nil, fmt.Errorf("watcher: finding[%d] has invalid action %q", i, f.Action)
		}
		if f.Action == ActionCreate && strings.TrimSpace(f.Title) == "" {
			return nil, fmt.Errorf("watcher: finding[%d] action=create missing title", i)
		}
		if f.Action == ActionCreate && strings.TrimSpace(f.Fingerprint) == "" {
			return nil, fmt.Errorf("watcher: finding[%d] action=create missing fingerprint", i)
		}
	}
	for i, wv := range rep.WatchVerdicts {
		if strings.TrimSpace(wv.BeadID) == "" {
			return nil, fmt.Errorf("watcher: watch_verdicts[%d] missing bead_id", i)
		}
		switch wv.Outcome {
		case WatchStillWatching, WatchHealthyDone, WatchNeedsPerson, WatchRegression:
		default:
			return nil, fmt.Errorf("watcher: watch_verdicts[%d] invalid outcome %q", i, wv.Outcome)
		}
		if wv.Outcome == WatchRegression && strings.TrimSpace(wv.RegressionTitle) == "" {
			return nil, fmt.Errorf("watcher: watch_verdicts[%d] regression missing regression_title", i)
		}
	}
	return &rep, nil
}

// ParseArbitration extracts and validates a Watcher PO ArbitrationRuling.
func ParseArbitration(output string) (*ArbitrationRuling, error) {
	blk, err := structured.Extract(output)
	if err != nil {
		return nil, fmt.Errorf("watcher: extracting arbitration ruling: %w", err)
	}
	var r ArbitrationRuling
	if err := json.Unmarshal(blk.JSON, &r); err != nil {
		return nil, fmt.Errorf("watcher: decoding arbitration JSON: %w", err)
	}
	if strings.TrimSpace(r.Reasoning) == "" {
		return nil, errors.New("watcher: arbitration ruling missing reasoning")
	}
	switch r.Decision {
	case ArbitrateApproveWithNotes, ArbitrateNarrowScope, ArbitrateSendBack, ArbitrateNeedsPerson:
	default:
		return nil, fmt.Errorf("watcher: invalid arbitration decision %q", r.Decision)
	}
	if r.Decision == ArbitrateNarrowScope && strings.TrimSpace(r.NarrowedAcceptance) == "" {
		return nil, errors.New("watcher: narrow_scope ruling missing narrowed_acceptance")
	}
	return &r, nil
}

// normalizeSeverity canonicalizes severity labels to the ClickUp dropdown vocabulary.
func normalizeSeverity(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "critical":
		return state.SeverityCritical
	case "high":
		return state.SeverityHigh
	case "medium":
		return state.SeverityMedium
	case "low":
		return state.SeverityLow
	case "info":
		return state.SeverityInfo
	default:
		return state.SeverityMedium
	}
}

// FormatCardDescription renders a finding into Markdown following the
// mandatory structure (ADR 0004): Not checked -> Situation -> Facts ->
// Assessment -> Recommendation, plus Airtable link when present.
func FormatCardDescription(f Finding, couldntCheck []string) string {
	var b strings.Builder

	notChecked := make([]string, 0, len(f.NotChecked)+len(couldntCheck))
	seen := map[string]bool{}
	for _, item := range append(append([]string(nil), f.NotChecked...), couldntCheck...) {
		item = strings.TrimSpace(item)
		if item != "" && !seen[item] {
			seen[item] = true
			notChecked = append(notChecked, item)
		}
	}

	b.WriteString("## Not checked\n\n")
	if len(notChecked) == 0 {
		b.WriteString("- None — all configured sources for this finding returned ok.\n")
	} else {
		for _, nc := range notChecked {
			fmt.Fprintf(&b, "- %s\n", nc)
		}
	}

	b.WriteString("\n## Situation\n\n")
	if s := strings.TrimSpace(f.Situation); s != "" {
		b.WriteString(s + "\n")
	} else if s := strings.TrimSpace(f.Summary); s != "" {
		b.WriteString(s + "\n")
	} else {
		b.WriteString(strings.TrimSpace(f.Title) + "\n")
	}

	b.WriteString("\n## Facts\n\n")
	if len(f.Facts) == 0 {
		fmt.Fprintf(&b, "- Source: `%s`\n", f.Source)
	} else {
		for _, fact := range f.Facts {
			if fact = strings.TrimSpace(fact); fact != "" {
				fmt.Fprintf(&b, "- %s\n", fact)
			}
		}
	}
	if f.AirtableURL != "" {
		fmt.Fprintf(&b, "- Security register record: %s\n", f.AirtableURL)
	}

	b.WriteString("\n## Assessment\n\n")
	if a := strings.TrimSpace(f.Assessment); a != "" {
		b.WriteString(a + "\n")
	} else {
		fmt.Fprintf(&b, "Severity: **%s** (`%s` work on `%s`).\n", normalizeSeverity(f.Severity), f.WorkKind, f.System)
	}

	b.WriteString("\n## Recommendation\n\n")
	if r := strings.TrimSpace(f.Recommendation); r != "" {
		b.WriteString(r + "\n")
	} else {
		b.WriteString("Investigate, fix cleanly, verify on staging/tests, and watch for 24 hours after going live.\n")
	}

	return b.String()
}
