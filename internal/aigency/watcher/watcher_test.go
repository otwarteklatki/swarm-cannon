package watcher

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"slop-cannon/internal/aigency/collectors"
	acfg "slop-cannon/internal/aigency/config"
	"slop-cannon/internal/aigency/state"
	"slop-cannon/internal/beads"
	"slop-cannon/internal/domain"
)

type fakeTracker struct {
	nextID   int
	created  []beads.Issue
	comments map[domain.BeadID][]string
	statuses map[domain.BeadID]string
	closed   map[domain.BeadID]string
}

func newFakeTracker() *fakeTracker {
	return &fakeTracker{
		comments: map[domain.BeadID][]string{},
		statuses: map[domain.BeadID]string{},
		closed:   map[domain.BeadID]string{},
	}
}

func (f *fakeTracker) Create(_ context.Context, in beads.BeadInput) (beads.Issue, error) {
	f.nextID++
	id := domain.BeadID(fmt.Sprintf("ag-%d", f.nextID))
	is := beads.Issue{
		ID: id, Title: in.Title, Description: in.Description, Acceptance: in.Acceptance,
		Status: state.StatusOpen, Labels: in.Labels, Metadata: beads.Metadata(in.Metadata),
	}
	f.created = append(f.created, is)
	f.statuses[id] = state.StatusOpen
	return is, nil
}

func (f *fakeTracker) Update(_ context.Context, id domain.BeadID, p beads.Patch) (beads.Issue, error) {
	if p.Status != "" {
		f.statuses[id] = string(p.Status)
	}
	return beads.Issue{ID: id, Status: f.statuses[id]}, nil
}

func (f *fakeTracker) SetAnyStatus(_ context.Context, id domain.BeadID, st string) (beads.Issue, error) {
	f.statuses[id] = st
	return beads.Issue{ID: id, Status: st}, nil
}

func (f *fakeTracker) Close(_ context.Context, id domain.BeadID, reason string) (beads.Issue, error) {
	f.statuses[id] = state.StatusClosed
	f.closed[id] = reason
	return beads.Issue{ID: id, Status: state.StatusClosed}, nil
}

func (f *fakeTracker) Comment(_ context.Context, id domain.BeadID, body string) (beads.Comment, error) {
	f.comments[id] = append(f.comments[id], body)
	return beads.Comment{IssueID: id, Text: body}, nil
}

func TestParseReportAndSecurityTriageFormat(t *testing.T) {
	t.Parallel()
	raw := "Thinking...\n```sc-result\n" + `{
		"summary": "Found one new error and logged bot noise.",
		"findings": [
			{
				"action": "create",
				"system": "site-demo",
				"title": "Fix unhandled TypeError in checkout",
				"fingerprint": "sentry:9876",
				"source": "sentry",
				"severity": "high",
				"work_kind": "code",
				"situation": "Checkout throws TypeError",
				"facts": ["Sentry issue 9876 seen 14 times in last 15m"],
				"assessment": "Breaks checkout for users",
				"recommendation": "Guard null config value"
			},
			{
				"action": "log_noise",
				"system": "site-demo",
				"title": "Blocked credential stuffing scan",
				"fingerprint": "noise:1",
				"source": "slack-alert",
				"severity": "info"
			}
		]
	}` + "\n```\n"

	rep, err := ParseReport(raw)
	require.NoError(t, err)
	require.Len(t, rep.Findings, 2)
	assert.Equal(t, state.SeverityHigh, rep.Findings[0].Severity)

	desc := FormatCardDescription(rep.Findings[0], []string{"airtable:appDEMO"})
	assert.Contains(t, desc, "## Not checked\n\n- airtable:appDEMO")
	assert.Contains(t, desc, "## Situation")
	assert.Contains(t, desc, "## Facts")
	assert.Contains(t, desc, "## Assessment")
	assert.Contains(t, desc, "## Recommendation")
}

func TestApplyReport_DedupNoiseAndWatchGuardrails(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	past := now.Add(-1 * time.Hour).Format(time.RFC3339)
	sys := &acfg.SystemConfig{
		ID: "site-demo", Name: "Site Demo", Kind: acfg.KindSite, Autonomy: acfg.AutonomyActsAlone,
		Repos: []acfg.RepoConfig{{Repo: "example/site-demo", DefaultBranch: "main"}},
	}

	existing := []beads.Issue{
		{
			ID: "ag-existing", Status: state.StatusOpen,
			Metadata: beads.Metadata{state.MetaFingerprint: "sentry:dup"},
		},
		{
			ID: "ag-watch-normal", Status: state.StatusWatching,
			Metadata: beads.Metadata{state.MetaSeverity: state.SeverityMedium, state.MetaWatchUntil: past},
		},
		{
			ID: "ag-watch-high", Status: state.StatusWatching,
			Metadata: beads.Metadata{
				state.MetaSeverity:    state.SeverityHigh,
				state.MetaWatchUntil:  past,
				state.MetaAirtableURL: "https://airtable.com/appDEMO/Incidents/rec1",
			},
		},
		{
			ID: "ag-watch-missing", Status: state.StatusWatching,
			Metadata: beads.Metadata{state.MetaSeverity: state.SeverityLow, state.MetaWatchUntil: past},
		},
	}

	rep := &Report{
		Findings: []Finding{
			// Duplicate fingerprint -> must update, NOT create a second bead.
			{Action: ActionCreate, Title: "Dup error", Fingerprint: "sentry:dup", Source: "sentry", Severity: "Medium"},
			// Routine security noise -> logged only, zero bead created.
			{Action: ActionLogNoise, Title: "Bot scan", Fingerprint: "noise:scan", Source: "slack-alert", Severity: "Info"},
			// Brand new error -> created.
			{Action: ActionCreate, Title: "New 500 error", Fingerprint: "cloud-log:500", Source: "cloud-log", Severity: "High"},
		},
		WatchVerdicts: []WatchVerdict{
			{BeadID: "ag-watch-normal", Outcome: WatchHealthyDone, Reason: "Zero new errors"},
			{BeadID: "ag-watch-high", Outcome: WatchHealthyDone, Reason: "Fix verified"},
			{BeadID: "ag-watch-missing", Outcome: WatchHealthyDone, MissingSignals: []string{"sentry:org/web"}},
		},
	}

	tr := newFakeTracker()
	noiseCount := 0
	bundle := collectors.Bundle{
		SystemID: "site-demo",
		Readings: []collectors.Reading{{Source: "sentry", Status: collectors.StatusNotConfigured}},
	}

	out, err := ApplyReport(context.Background(), tr, sys, rep, bundle, existing, now, func(string, Finding) {
		noiseCount++
	})
	require.NoError(t, err)

	assert.Equal(t, 1, noiseCount)
	assert.Equal(t, 1, out.NoiseLogged)
	assert.Len(t, out.Created, 1, "only the genuinely new finding creates a bead")
	assert.Equal(t, []domain.BeadID{"ag-existing"}, out.Updated)

	// Normal clean watch closes to Done; not_configured does not block close.
	assert.Equal(t, []domain.BeadID{"ag-watch-normal"}, out.ClosedWatches)
	assert.Equal(t, state.StatusClosed, tr.statuses["ag-watch-normal"])
	assert.Contains(t, tr.closed["ag-watch-normal"], "Not checked (not configured)")

	// High/Critical watch moves to Needs a person (never auto-closed) linking Airtable.
	assert.Equal(t, state.StatusNeedsHuman, tr.statuses["ag-watch-high"])
	assert.Contains(t, tr.comments["ag-watch-high"][0], "https://airtable.com/appDEMO/Incidents/rec1")

	// Missing configured signal moves to Needs a person (never auto-closed).
	assert.Equal(t, state.StatusNeedsHuman, tr.statuses["ag-watch-missing"])
	assert.Contains(t, out.EscalatedToUser, domain.BeadID("ag-watch-high"))
	assert.Contains(t, out.EscalatedToUser, domain.BeadID("ag-watch-missing"))
}

func TestParseArbitration(t *testing.T) {
	t.Parallel()
	r, err := ParseArbitration("```sc-result\n{\"bead_id\":\"ag-9\",\"decision\":\"approve_with_notes\",\"reasoning\":\"Acceptable trade-off\"}\n```")
	require.NoError(t, err)
	assert.Equal(t, ArbitrateApproveWithNotes, r.Decision)

	_, err = ParseArbitration("```sc-result\n{\"bead_id\":\"ag-9\",\"decision\":\"narrow_scope\",\"reasoning\":\"x\"}\n```")
	require.Error(t, err, "narrow_scope requires narrowed_acceptance")
}
