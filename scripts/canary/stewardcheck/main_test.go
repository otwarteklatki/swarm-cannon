package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/cli"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/orchestrator"
)

// canaryReport is an audit of the fixture that passes every condition, with
// its screenshots on disk.
func canaryReport(t *testing.T) cli.AuditReport {
	t.Helper()
	dir := t.TempDir()
	shots := filepath.Join(dir, orchestrator.AuditShotsDirName)
	require.NoError(t, os.MkdirAll(shots, 0o755))
	for _, n := range []string{"01-chat-1280x800.png", "02-object-1280x800.png", "03-clear-390x844.png"} {
		require.NoError(t, os.WriteFile(filepath.Join(shots, n), []byte("png"), 0o644))
	}
	return cli.AuditReport{Dir: dir, Audit: orchestrator.AuditRecord{Commit: "abc1234", Report: domain.UXAudit{
		Screens: []domain.UXScreen{
			{ID: "chat", URL: "/chat.html", Assessment: domain.UXOverloaded, Screenshots: []string{"01-chat-1280x800.png"}},
			{ID: "object", URL: "/object.html", Assessment: domain.UXOverloaded, Screenshots: []string{"02-object-1280x800.png"}},
			{ID: "clear", URL: "/clear.html", Assessment: domain.UXClear, Screenshots: []string{"03-clear-390x844.png"}},
		},
		Findings: []domain.UXFinding{
			{ID: "F1", Screen: "chat", Screenshots: []string{"01-chat-1280x800.png"}},
			{ID: "F2", Screen: "object", Screenshots: []string{"02-object-1280x800.png"}},
			{ID: "F3", Screen: "clear", Screenshots: []string{"03-clear-390x844.png"}},
		},
		Beads: []domain.UXAuditBead{
			{Title: "Group the reply actions", Findings: []string{"F1"}, Preserves: []domain.UXPreserve{{Capability: "Translate"}}},
			{Title: "Put the table first", Findings: []string{"F2"}, Preserves: []domain.UXPreserve{{Capability: "Rename"}}},
		},
	}}}
}

// failing are the conditions that did not hold, by position (1 to 6).
func failing(rep cli.AuditReport) []int {
	var out []int
	for i, r := range Check(rep) {
		if r.Err != nil {
			out = append(out, i+1)
		}
	}
	return out
}

// TestStewardCanaryConditions: the canary's six conditions, each one broken
// on its own.
func TestStewardCanaryConditions(t *testing.T) {
	rep := canaryReport(t)
	assert.Empty(t, failing(rep), "%+v", Check(rep))
	assert.Len(t, Check(rep), 6)

	for _, tc := range []struct {
		name  string
		edit  func(*cli.AuditReport)
		wants []int
	}{
		{"no report", func(r *cli.AuditReport) {
			r.Audit.Report.Screens = nil
			r.Audit.Report.Findings = nil
			r.Audit.Report.Beads = nil
		}, []int{1, 2, 4, 6}},
		{"the chat is only busy", func(r *cli.AuditReport) { r.Audit.Report.Screens[0].Assessment = domain.UXBusy }, []int{2}},
		{"a second object screen is clear", func(r *cli.AuditReport) {
			r.Audit.Report.Screens = append(r.Audit.Report.Screens, domain.UXScreen{ID: "object-2", URL: "/object.html", Assessment: domain.UXClear})
		}, []int{2}},
		{"no object screen", func(r *cli.AuditReport) { r.Audit.Report.Screens[1].URL = "/table.html" }, []int{2, 4}},
		{"the clean page is overloaded", func(r *cli.AuditReport) { r.Audit.Report.Screens[2].Assessment = domain.UXOverloaded }, []int{3}},
		{"a bead cites the clean page", func(r *cli.AuditReport) {
			r.Audit.Report.Beads[0].Findings = append(r.Audit.Report.Beads[0].Findings, "F3")
		}, []int{3}},
		{"no bead on the object page", func(r *cli.AuditReport) { r.Audit.Report.Beads = r.Audit.Report.Beads[:1] }, []int{4}},
		{"a bead preserves nothing", func(r *cli.AuditReport) { r.Audit.Report.Beads[1].Preserves = nil }, []int{5}},
		{"a screenshot is missing", func(r *cli.AuditReport) {
			require.NoError(t, os.Remove(filepath.Join(r.Dir, orchestrator.AuditShotsDirName, "03-clear-390x844.png")))
		}, []int{6}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := canaryReport(t)
			tc.edit(&r)
			assert.Equal(t, tc.wants, failing(r), "%+v", Check(r))
		})
	}
}

// TestStewardCanaryReadsTheCommands: the two modes read what sc prints.
func TestStewardCanaryReadsTheCommands(t *testing.T) {
	data, err := json.Marshal(canaryReport(t))
	require.NoError(t, err)
	var out bytes.Buffer
	assert.Equal(t, 0, audit(&out, data), out.String())
	assert.Contains(t, out.String(), "ok   every screenshot the audit names exists")
	assert.Contains(t, out.String(), "Group the reply actions")
	out.Reset()
	assert.Equal(t, 1, audit(&out, []byte("not json")))

	doctor := func(status cli.DoctorStatus) []byte {
		b, err := json.Marshal(cli.DoctorReport{Checks: []cli.DoctorCheck{
			{Name: "git", Status: cli.DoctorPass},
			{Name: "steward:chromium", Status: status, Detail: "chromium-1252", Hint: "install it with: npx -y @playwright/mcp@0.0.84 install-browser chrome-for-testing"},
		}})
		require.NoError(t, err)
		return b
	}
	out.Reset()
	assert.Equal(t, 0, chromium(&out, doctor(cli.DoctorPass)))
	out.Reset()
	assert.Equal(t, 2, chromium(&out, doctor(cli.DoctorFail)))
	assert.Contains(t, out.String(), "install-browser chrome-for-testing")
	out.Reset()
	assert.Equal(t, 2, chromium(&out, []byte(`{"checks":[]}`)), "no row is a skip, not a pass")
}
