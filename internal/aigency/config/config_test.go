package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeFixture(t *testing.T, dir string) {
	t.Helper()
	mustWrite := func(rel, content string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}

	mustWrite("aigency.toml", `
schema_version = 1
production_changes_enabled = false
ammo = 3
watcher_interval = "15m"
watch_duration = "24h"
daily_walk_hour_utc = 6
max_review_rounds = 3
wordpress_maintenance_repo = "example/wp-maint"

[clickup]
team_id = "1001"
list_id = "2002"
poll_interval = "30s"
token_env = "AIGENCY_CLICKUP_TOKEN"
operator_user_ids = [101, 102]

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

[airtable]
base_id = "appEXAMPLE"
incidents_table = "Incidents"
token_env = "AIGENCY_AIRTABLE_TOKEN"

[slack]
post_channel = "C01POST"
token_env = "AIGENCY_SLACK_TOKEN"
default_read_channels = ["C01ALERT"]

[github]
token_env = "AIGENCY_GITHUB_TOKEN"
systems_repo = "example/systems"
pr_label = "aigency"
branch_prefix = "aigency/"

[sentry]
default_org = "example-org"
token_env = "AIGENCY_SENTRY_TOKEN"

[live_log]
listen_addr = "127.0.0.1:8787"
base_url = "https://logs.example.org"

[vm_ssh]
watcher_user = "aigency-watcher"
watcher_key_env = "AIGENCY_WATCHER_SSH_KEY"
agent_user = "aigency-agent"
agent_key_env = "AIGENCY_AGENT_SSH_KEY"
known_hosts_env = "AIGENCY_SSH_KNOWN_HOSTS"
`)

	mustWrite("systems/vm-demo/system.toml", `
id = "vm-demo"
name = "VM Demo"
kind = "vm"
autonomy = "prepare_only"
depends_on = []
match_terms = ["vm-demo"]

[vm]
instance = "vm-demo"
zone = "europe-west3-a"
project = "demo-proj"
host_env = "DEMO_VM_HOST"
ssh_user = "aigency-agent"
watcher_ssh_user = "aigency-watcher"
`)
	mustWrite("systems/vm-demo/rules.md", "Never mutate directly.\n")
	mustWrite("systems/vm-demo/vibes.md", "Shared VM.\n")
	mustWrite("systems/vm-demo/changes/.gitkeep", "")

	mustWrite("systems/wp-demo/system.toml", `
id = "wp-demo"
name = "WP Demo"
kind = "wordpress"
autonomy = "acts_alone"
depends_on = ["vm-demo"]
match_terms = ["wp-demo", "wp-demo.example.org"]

[wordpress]
install = "wp-demo"
path = "/var/www/wp-demo"
hostname = "wp-demo.example.org"
multisite = true
live_blogs = ["site.wp-demo.example.org"]
debug_log = "/var/log/wp/wp-demo-debug.log"
debug_log_configured = true

[staging]
install = "staging-wp-demo"
path = "/var/www/staging-wp-demo"
hostname = "staging-wp-demo.example.org"
provisioned = true
`)
	mustWrite("systems/wp-demo/rules.md", "Staging first.\n")
	mustWrite("systems/wp-demo/vibes.md", "Serves demo sites.\n")
	mustWrite("systems/wp-demo/changes/.gitkeep", "")

	mustWrite("systems/site-demo/system.toml", `
id = "site-demo"
name = "Site Demo"
kind = "site"
autonomy = "acts_alone"
depends_on = ["wp-demo"]
match_terms = ["demo.example.org", "site-demo"]

[[repos]]
repo = "example/site-demo"
default_branch = "main"
check_command = "npm test"
deploy_triggers = ["site-demo-prod"]
has_ci = true
has_dependabot = true

[[services]]
name = "site-demo-main"
url = "https://demo.example.org"
role = "prod"

[site_walk]
prod_urls = ["https://demo.example.org"]
allowed_origins = ["https://demo.example.org"]
staging_serve_command = "npm start"
wp_env_var = "WORDPRESS_URL"
ready_path = "/"
viewports = ["1280x800", "390x844"]
`)
	mustWrite("systems/site-demo/rules.md", "Stop before checkout.\n")
	mustWrite("systems/site-demo/vibes.md", "Peak season in Q4.\n")
	mustWrite("systems/site-demo/flows.md", "1. Open home page.\n")
}

func TestLoad_ValidBundleAndDependents(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFixture(t, dir)

	b, err := Load(dir)
	require.NoError(t, err)
	assert.False(t, b.Root.ProductionChangesEnabled)
	assert.Equal(t, 15*time.Minute, b.Root.WatcherIntervalDuration())
	assert.Equal(t, 24*time.Hour, b.Root.WatchDurationValue())
	assert.Equal(t, 30*time.Second, b.Root.ClickUpPollDuration())
	assert.True(t, b.Root.IsOperator(101))
	assert.False(t, b.Root.IsOperator(999))
	require.Len(t, b.Systems, 3)

	deps := b.DependentsOf("wp-demo")
	require.Len(t, deps, 1)
	assert.Equal(t, "site-demo", deps[0].ID)

	site, ok := b.System("site-demo")
	require.True(t, ok)
	assert.Contains(t, site.Flows, "Open home page")
}

func TestLoad_RejectsUnknownFieldCycleSecretAndCVE(t *testing.T) {
	t.Parallel()

	t.Run("unknown field", func(t *testing.T) {
		dir := t.TempDir()
		writeFixture(t, dir)
		p := filepath.Join(dir, "systems/site-demo/system.toml")
		orig, err := os.ReadFile(p)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(p, append(orig, []byte("\nextra_bogus = 1\n")...), 0o644))
		_, err = Load(dir)
		require.Error(t, err)
	})

	t.Run("dependency cycle", func(t *testing.T) {
		dir := t.TempDir()
		writeFixture(t, dir)
		p := filepath.Join(dir, "systems/vm-demo/system.toml")
		raw, err := os.ReadFile(p)
		require.NoError(t, err)
		updated := string(raw)
		require.NoError(t, os.WriteFile(p, []byte(updated[:len(updated)]+"\n"), 0o644))
		// Rewrite depends_on to create vm-demo -> site-demo -> wp-demo -> vm-demo.
		updated = `
id = "vm-demo"
name = "VM Demo"
kind = "vm"
autonomy = "prepare_only"
depends_on = ["site-demo"]
match_terms = ["vm-demo"]

[vm]
instance = "vm-demo"
zone = "europe-west3-a"
project = "demo-proj"
`
		require.NoError(t, os.WriteFile(p, []byte(updated), 0o644))
		_, err = Load(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cycle")
	})

	t.Run("rejects literal secret", func(t *testing.T) {
		dir := t.TempDir()
		writeFixture(t, dir)
		p := filepath.Join(dir, "systems/site-demo/rules.md")
		require.NoError(t, os.WriteFile(p, []byte("API_TOKEN=supersecretvalue12345\n"), 0o644))
		_, err := Load(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "secret")
	})

	t.Run("rejects CVE identifier", func(t *testing.T) {
		dir := t.TempDir()
		writeFixture(t, dir)
		p := filepath.Join(dir, "systems/wp-demo/vibes.md")
		require.NoError(t, os.WriteFile(p, []byte("Tracking CVE-2026-12345 here.\n"), 0o644))
		_, err := Load(dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "CVE-2026-12345")
	})
}
