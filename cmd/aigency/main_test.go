package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeCLIFixture(t *testing.T, dir string) {
	t.Helper()
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}
	write("aigency.toml", `
schema_version = 1
production_changes_enabled = false
ammo = 2
watcher_interval = "15m"
watch_duration = "24h"
daily_walk_hour_utc = 6
max_review_rounds = 3

[clickup]
operator_user_ids = [101]
[clickup.statuses]
found = "Found"
working = "Working"
in_review = "In review"
going_live = "Going live"
watching = "Watching"
done = "Done"
needs_person = "Needs a person"
[clickup.fields]
system = "System"
source = "Source"
severity = "Severity"
pr = "PR"
live_log = "Live log"
bead_id = "Bead ID"
`)
	write("systems/demo-vm/system.toml", `
id = "demo-vm"
name = "Demo VM"
kind = "vm"
autonomy = "prepare_only"
depends_on = []
match_terms = ["demo-vm"]

[vm]
instance = "demo-vm"
zone = "europe-west3-a"
project = "demo-proj"
`)
	write("systems/demo-vm/rules.md", "Prepare only.\n")
	write("systems/demo-vm/vibes.md", "Shared host.\n")
	write("systems/demo-vm/changes/.gitkeep", "")
}

func TestCLI_ValidatePauseResumeStatusAndVersion(t *testing.T) {
	t.Parallel()
	sysDir := t.TempDir()
	stateDir := t.TempDir()
	writeCLIFixture(t, sysDir)

	run := func(args ...string) string {
		var out, errBuf bytes.Buffer
		cmd := newRootCmd(&out, &errBuf)
		cmd.SetArgs(args)
		require.NoError(t, cmd.Execute(), "stderr: %s", errBuf.String())
		return out.String()
	}

	assert.Contains(t, run("version"), "aigency ")
	valOut := run("validate", "--systems-dir", sysDir)
	assert.Contains(t, valOut, "demo-vm")
	assert.Contains(t, valOut, "production_changes_enabled: false")

	assert.Contains(t, run("pause", "--state-dir", stateDir, "--reason", "test"), "AIgency paused")
	stOut := run("status", "--systems-dir", sysDir, "--state-dir", stateDir)
	assert.Contains(t, stOut, "paused: true")

	assert.Contains(t, run("resume", "--state-dir", stateDir), "AIgency resumed")
	stOut = run("status", "--systems-dir", sysDir, "--state-dir", stateDir)
	assert.Contains(t, stOut, "paused: false")
}
