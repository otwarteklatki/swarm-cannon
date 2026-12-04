package workflow

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	acfg "slop-cannon/internal/aigency/config"
	"slop-cannon/internal/aigency/state"
	"slop-cannon/internal/cartridge"
	"slop-cannon/internal/domain"
)

func TestCanGoLive_EnforcesAllThreeGates(t *testing.T) {
	t.Parallel()
	acts := &acfg.SystemConfig{ID: "site-demo", Autonomy: acfg.AutonomyActsAlone}
	prep := &acfg.SystemConfig{ID: "vm-demo", Autonomy: acfg.AutonomyPrepareOnly}

	// 1. Go-live switch off -> blocked even for acts_alone.
	chk := CanGoLive(acfg.RootConfig{ProductionChangesEnabled: false}, acts, false)
	assert.False(t, chk.Allowed)
	assert.Contains(t, chk.Reason, "production_changes_enabled")
	assert.Equal(t, state.StatusPrepared, PostApprovalState(acfg.RootConfig{ProductionChangesEnabled: false}, acts, false))

	// 2. prepare_only -> blocked even when production_changes_enabled is true.
	chk = CanGoLive(acfg.RootConfig{ProductionChangesEnabled: true}, prep, false)
	assert.False(t, chk.Allowed)
	assert.Contains(t, chk.Reason, "prepare_only")

	// 3. Paused -> blocked even when production_changes_enabled and acts_alone.
	chk = CanGoLive(acfg.RootConfig{ProductionChangesEnabled: true}, acts, true)
	assert.False(t, chk.Allowed)
	assert.Contains(t, chk.Reason, "paused")

	// 4. All green -> allowed.
	chk = CanGoLive(acfg.RootConfig{ProductionChangesEnabled: true}, acts, false)
	assert.True(t, chk.Allowed)
	assert.Equal(t, state.StatusDelivering, PostApprovalState(acfg.RootConfig{ProductionChangesEnabled: true}, acts, false))
}

func TestWriteAppliedRecord_RedactsSecrets(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sys := &acfg.SystemConfig{ID: "wp-demo", Name: "WP Demo"}
	bead := domain.Bead{ID: "ag-42", Title: "Upgrade Example Plugin"}
	_, _, appliedPath := ChangeArtifactPaths(dir, "wp-demo", bead)
	assert.True(t, filepath.IsAbs(appliedPath))

	rep, err := ParseApplyReport("```sc-result\n" + `{
		"outcome": "applied",
		"summary": "Upgraded plugin cleanly",
		"snapshot_path": "/var/backups/wp-manual/run1",
		"commands_run": ["wp plugin update demo --version=2.0.1", "DB_PASSWORD=topsecretvalue123"],
		"adaptations": ["Warmed cache on blog 2"],
		"verification_summary": "GraphQL and REST checks passed"
	}` + "\n```")
	require.NoError(t, err)

	err = WriteAppliedRecord(appliedPath, bead, sys, rep, time.Date(2027, 1, 10, 9, 0, 0, 0, time.UTC))
	require.NoError(t, err)

	raw, err := os.ReadFile(appliedPath)
	require.NoError(t, err)
	content := string(raw)
	assert.Contains(t, content, "Warmed cache on blog 2")
	assert.Contains(t, content, "/var/backups/wp-manual/run1")
	assert.NotContains(t, content, "topsecretvalue123", "secret must be redacted before writing applied.md")
}

func TestBuildBrowser_StagingAndProductionOrigins(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sys := &acfg.SystemConfig{
		ID:   "site-demo",
		Kind: acfg.KindSite,
		SiteWalk: acfg.SiteWalkConfig{
			ProdURLs:              []string{"https://shop.example.org"},
			AllowedOrigins:        []string{"https://shop.example.org", "https://api.example.org"},
			StagingAllowedOrigins: []string{"https://staging-api.example.org"},
			Viewports:             []string{"1280x800", "390x844"},
		},
	}

	// Staging combines loopback, staging API, and staging WP host.
	sb, err := BuildBrowser(sys, WalkModeStaging, "http://127.0.0.1:41234", "https://shop.staging-wp.example.org", dir)
	require.NoError(t, err)
	assert.True(t, sb.DiagnosticTools)
	bypass, err := sb.ProxyBypass()
	require.NoError(t, err)
	assert.Equal(t, "<-loopback>,127.0.0.1:41234,staging-api.example.org:443,shop.staging-wp.example.org:443", bypass)

	// Production strictly allows only configured origins (no external payment gateways).
	pb, err := BuildBrowser(sys, WalkModeProduction, "", "", dir)
	require.NoError(t, err)
	bypass, err = pb.ProxyBypass()
	require.NoError(t, err)
	assert.Equal(t, "<-loopback>,shop.example.org:443,api.example.org:443", bypass)
}

type fakeWalkRunner struct {
	gotSpec cartridge.RunSpec
	out     string
}

func (f *fakeWalkRunner) Fire(_ context.Context, _, _, _ string, spec cartridge.RunSpec) (FireResult, error) {
	f.gotSpec = spec
	return FireResult{Output: f.out}, nil
}

func TestRunSiteWalk_ProductionMode(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sys := &acfg.SystemConfig{
		ID:    "site-demo",
		Name:  "Site Demo",
		Kind:  acfg.KindSite,
		Flows: "1. Open home page and stop before checkout.",
		Rules: "Never submit payments.",
		SiteWalk: acfg.SiteWalkConfig{
			ProdURLs:       []string{"https://shop.example.org"},
			AllowedOrigins: []string{"https://shop.example.org"},
			Viewports:      []string{"1280x800"},
		},
	}
	runner := &fakeWalkRunner{
		out: "```sc-result\n{\"passed\":true,\"summary\":\"All flows healthy\",\"flows_checked\":[\"home\"]}\n```",
	}
	rep, err := RunSiteWalk(context.Background(), SiteWalkOptions{
		System:      sys,
		Mode:        WalkModeProduction,
		ArtifactDir: dir,
		BeadID:      "ag-1",
		FiringID:    "walk-1",
		Runner:      runner,
	})
	require.NoError(t, err)
	assert.True(t, rep.Passed)
	assert.Equal(t, cartridge.ToolBrowse, runner.gotSpec.ToolPolicy)
	require.NotNil(t, runner.gotSpec.Browser)
	assert.True(t, runner.gotSpec.Browser.DiagnosticTools)
}
