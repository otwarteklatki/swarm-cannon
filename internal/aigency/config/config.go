// Package config loads and validates AIgency's root configuration
// (aigency.toml) and per-system folders (systems/<id>/).
package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"

	"slop-cannon/internal/agents"
	scfg "slop-cannon/internal/config"
)

// SystemKind identifies what kind of infrastructure a system represents.
type SystemKind string

// Supported SystemKind values.
const (
	KindSite      SystemKind = "site"
	KindWordPress SystemKind = "wordpress"
	KindVM        SystemKind = "vm"
)

// Autonomy controls whether AIgency applies approved changes automatically or
// prepares them for a human operator.
type Autonomy string

// Supported Autonomy values.
const (
	AutonomyActsAlone   Autonomy = "acts_alone"
	AutonomyPrepareOnly Autonomy = "prepare_only"
)

var (
	systemIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	cvePattern      = regexp.MustCompile(`\bCVE-\d{4}-\d{4,}\b`)
)

// RootConfig mirrors aigency.toml in the systems repository.
type RootConfig struct {
	SchemaVersion            int           `toml:"schema_version"`
	ProductionChangesEnabled bool          `toml:"production_changes_enabled"`
	Ammo                     int           `toml:"ammo"`
	WatcherInterval          string        `toml:"watcher_interval"`
	WatchDuration            string        `toml:"watch_duration"`
	DailyWalkHourUTC         int           `toml:"daily_walk_hour_utc"`
	MaxReviewRounds          int           `toml:"max_review_rounds"`
	WordPressMaintenanceRepo string        `toml:"wordpress_maintenance_repo"`
	ClickUp                  ClickUpConfig `toml:"clickup"`
	Airtable                 AirtableCfg   `toml:"airtable"`
	Slack                    SlackConfig   `toml:"slack"`
	GitHub                   GitHubConfig  `toml:"github"`
	Sentry                   SentryRootCfg `toml:"sentry"`
	LiveLog                  LiveLogConfig `toml:"live_log"`
	VMSSH                    VMSSHConfig   `toml:"vm_ssh"`

	watcherIntervalDur time.Duration
	watchDurationDur   time.Duration
	clickUpPollDur     time.Duration
}

// WatcherIntervalDuration returns the parsed watcher scan interval.
func (r *RootConfig) WatcherIntervalDuration() time.Duration { return r.watcherIntervalDur }

// WatchDurationValue returns the parsed post-change watch window duration.
func (r *RootConfig) WatchDurationValue() time.Duration { return r.watchDurationDur }

// ClickUpPollDuration returns the parsed ClickUp polling interval.
func (r *RootConfig) ClickUpPollDuration() time.Duration { return r.clickUpPollDur }

// IsOperator reports whether userID is on the allowlist of ClickUp operators.
func (r *RootConfig) IsOperator(userID int64) bool {
	return slices.Contains(r.ClickUp.OperatorUserIDs, userID)
}

// ClickUpConfig configures ClickUp board polling, operator allowlist, and schema names.
type ClickUpConfig struct {
	TeamID          string          `toml:"team_id"`
	ListID          string          `toml:"list_id"`
	PollInterval    string          `toml:"poll_interval"`
	TokenEnv        string          `toml:"token_env"`
	OperatorUserIDs []int64         `toml:"operator_user_ids"`
	Statuses        ClickUpStatuses `toml:"statuses"`
	Fields          ClickUpFields   `toml:"fields"`
}

// ClickUpStatuses maps logical AIgency board columns to ClickUp status names.
type ClickUpStatuses struct {
	Found       string `toml:"found"`
	Working     string `toml:"working"`
	InReview    string `toml:"in_review"`
	GoingLive   string `toml:"going_live"`
	Watching    string `toml:"watching"`
	Done        string `toml:"done"`
	NeedsPerson string `toml:"needs_person"`
}

// ClickUpFields maps logical AIgency card metadata fields to ClickUp custom field names.
type ClickUpFields struct {
	System   string `toml:"system"`
	Source   string `toml:"source"`
	Severity string `toml:"severity"`
	PR       string `toml:"pr"`
	LiveLog  string `toml:"live_log"`
	BeadID   string `toml:"bead_id"`
}

// AirtableCfg configures read-only access to the security incident register.
type AirtableCfg struct {
	BaseID         string `toml:"base_id"`
	IncidentsTable string `toml:"incidents_table"`
	TokenEnv       string `toml:"token_env"`
}

// SlackConfig configures Slack alert channels and the outbound notification channel.
type SlackConfig struct {
	PostChannel         string   `toml:"post_channel"`
	TokenEnv            string   `toml:"token_env"`
	DefaultReadChannels []string `toml:"default_read_channels"`
}

// GitHubConfig configures GitHub bot token lookup, PR labels, and branch naming.
type GitHubConfig struct {
	TokenEnv     string `toml:"token_env"`
	SystemsRepo  string `toml:"systems_repo"`
	PRLabel      string `toml:"pr_label"`
	BranchPrefix string `toml:"branch_prefix"`
}

// SentryRootCfg configures the default Sentry organization and auth token env var.
type SentryRootCfg struct {
	DefaultOrg string `toml:"default_org"`
	TokenEnv   string `toml:"token_env"`
}

// LiveLogConfig configures the loopback read-only live-log HTTP server and public base URL.
type LiveLogConfig struct {
	ListenAddr string `toml:"listen_addr"`
	BaseURL    string `toml:"base_url"`
}

// VMSSHConfig configures separate read-only watcher and write agent VM SSH identities.
type VMSSHConfig struct {
	WatcherUser   string `toml:"watcher_user"`
	WatcherKeyEnv string `toml:"watcher_key_env"`
	AgentUser     string `toml:"agent_user"`
	AgentKeyEnv   string `toml:"agent_key_env"`
	KnownHostsEnv string `toml:"known_hosts_env"`
}

// SystemConfig mirrors systems/<id>/system.toml plus loaded markdown briefs.
type SystemConfig struct {
	ID         string         `toml:"id"`
	Name       string         `toml:"name"`
	Kind       SystemKind     `toml:"kind"`
	Autonomy   Autonomy       `toml:"autonomy"`
	DependsOn  []string       `toml:"depends_on"`
	MatchTerms []string       `toml:"match_terms"`
	Slack      SystemSlack    `toml:"slack"`
	Sentry     SystemSentry   `toml:"sentry"`
	GCP        SystemGCP      `toml:"gcp"`
	Repos      []RepoConfig   `toml:"repos"`
	Services   []ServiceCfg   `toml:"services"`
	SiteWalk   SiteWalkConfig `toml:"site_walk"`
	WordPress  WPConfig       `toml:"wordpress"`
	Staging    StagingConfig  `toml:"staging"`
	VM         VMConfig       `toml:"vm"`

	// Loaded from sibling files under systems/<id>/.
	Dir        string `toml:"-"`
	Rules      string `toml:"-"`
	Vibes      string `toml:"-"`
	Flows      string `toml:"-"`
	ChangesDir string `toml:"-"`
}

// SystemSlack lists Slack alert channels watched for a specific system.
type SystemSlack struct {
	ReadChannels []string `toml:"read_channels"`
}

// SystemSentry configures Sentry organization and project slugs for a system.
type SystemSentry struct {
	Org      string   `toml:"org"`
	Projects []string `toml:"projects"`
}

// SystemGCP identifies the Google Cloud project, region, and zone for a system.
type SystemGCP struct {
	Project string `toml:"project"`
	Region  string `toml:"region"`
	Zone    string `toml:"zone"`
}

// RepoConfig describes one GitHub repository belonging to a site system.
type RepoConfig struct {
	Repo           string   `toml:"repo"`
	DefaultBranch  string   `toml:"default_branch"`
	CheckCommand   string   `toml:"check_command"`
	DeployTriggers []string `toml:"deploy_triggers"`
	HasCI          bool     `toml:"has_ci"`
	HasDependabot  bool     `toml:"has_dependabot"`
}

// ServiceCfg describes one deployed Cloud Run or web service endpoint.
type ServiceCfg struct {
	Name string `toml:"name"`
	URL  string `toml:"url"`
	Role string `toml:"role"`
}

// SiteWalkConfig configures staging and production browser Site walks.
type SiteWalkConfig struct {
	ProdURLs              []string `toml:"prod_urls"`
	AllowedOrigins        []string `toml:"allowed_origins"`
	StagingAllowedOrigins []string `toml:"staging_allowed_origins"`
	StagingServeCommand   string   `toml:"staging_serve_command"`
	WPEnvVar              string   `toml:"wp_env_var"`
	WPBlogSubdomain       string   `toml:"wp_blog_subdomain"`
	ReadyPath             string   `toml:"ready_path"`
	Viewports             []string `toml:"viewports"`
}

// WPConfig describes a production WordPress install on a host VM.
type WPConfig struct {
	Install            string   `toml:"install"`
	Path               string   `toml:"path"`
	Hostname           string   `toml:"hostname"`
	Multisite          bool     `toml:"multisite"`
	LiveBlogs          []string `toml:"live_blogs"`
	DebugLog           string   `toml:"debug_log"`
	DebugLogConfigured bool     `toml:"debug_log_configured"`
}

// StagingConfig describes the staging twin of a WordPress install.
type StagingConfig struct {
	Install           string `toml:"install"`
	Path              string `toml:"path"`
	Hostname          string `toml:"hostname"`
	Provisioned       bool   `toml:"provisioned"`
	GraphQLSecretName string `toml:"graphql_secret_name"`
}

// VMConfig describes a virtual machine host and its SSH access settings.
type VMConfig struct {
	Instance       string `toml:"instance"`
	Zone           string `toml:"zone"`
	Project        string `toml:"project"`
	HostEnv        string `toml:"host_env"`
	SSHUser        string `toml:"ssh_user"`
	WatcherSSHUser string `toml:"watcher_ssh_user"`
}

// Bundle is the fully loaded and validated systems repository configuration.
type Bundle struct {
	SystemsDir string
	Root       RootConfig
	Systems    []*SystemConfig
	byID       map[string]*SystemConfig
}

// System looks up a system by ID.
func (b *Bundle) System(id string) (*SystemConfig, bool) {
	s, ok := b.byID[id]
	return s, ok
}

// DependentsOf returns every system whose depends_on contains systemID, sorted by ID.
func (b *Bundle) DependentsOf(systemID string) []*SystemConfig {
	var out []*SystemConfig
	for _, s := range b.Systems {
		if slices.Contains(s.DependsOn, systemID) {
			out = append(out, s)
		}
	}
	return out
}

// Load reads aigency.toml and every systems/<id>/ folder under dir,
// validating schema, dependencies, required briefs, and secret/CVE hygiene.
func Load(dir string) (*Bundle, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("aigency config: resolving %q: %w", dir, err)
	}
	rootPath := filepath.Join(abs, "aigency.toml")
	rootBytes, err := os.ReadFile(rootPath)
	if err != nil {
		return nil, fmt.Errorf("aigency config: reading %s: %w", rootPath, err)
	}
	if err := checkHygiene(rootPath, string(rootBytes)); err != nil {
		return nil, err
	}

	var root RootConfig
	if err := decodeStrictTOML(rootBytes, &root); err != nil {
		return nil, fmt.Errorf("aigency config: parsing %s: %w", rootPath, err)
	}
	if err := validateRoot(&root); err != nil {
		return nil, fmt.Errorf("aigency config: %s: %w", rootPath, err)
	}

	sysRoot := filepath.Join(abs, "systems")
	entries, err := os.ReadDir(sysRoot)
	if err != nil {
		return nil, fmt.Errorf("aigency config: reading %s: %w", sysRoot, err)
	}

	b := &Bundle{
		SystemsDir: abs,
		Root:       root,
		byID:       make(map[string]*SystemConfig),
	}
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		sys, err := loadSystem(filepath.Join(sysRoot, entry.Name()), entry.Name())
		if err != nil {
			return nil, err
		}
		b.Systems = append(b.Systems, sys)
		b.byID[sys.ID] = sys
	}
	sort.Slice(b.Systems, func(i, j int) bool { return b.Systems[i].ID < b.Systems[j].ID })
	if len(b.Systems) == 0 {
		return nil, errors.New("aigency config: no system folders found under systems/")
	}
	if err := validateDeps(b); err != nil {
		return nil, err
	}
	return b, nil
}

func decodeStrictTOML(data []byte, dst any) error {
	dec := toml.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func validateRoot(r *RootConfig) error {
	if r.SchemaVersion != 1 {
		return fmt.Errorf("unsupported schema_version %d (want 1)", r.SchemaVersion)
	}
	if r.Ammo <= 0 {
		return fmt.Errorf("ammo must be > 0 (got %d)", r.Ammo)
	}
	if r.DailyWalkHourUTC < 0 || r.DailyWalkHourUTC > 23 {
		return fmt.Errorf("daily_walk_hour_utc must be 0..23 (got %d)", r.DailyWalkHourUTC)
	}
	if r.MaxReviewRounds <= 0 {
		return fmt.Errorf("max_review_rounds must be > 0 (got %d)", r.MaxReviewRounds)
	}
	var err error
	if r.watcherIntervalDur, err = parsePosDuration("watcher_interval", r.WatcherInterval, 15*time.Minute); err != nil {
		return err
	}
	if r.watchDurationDur, err = parsePosDuration("watch_duration", r.WatchDuration, 24*time.Hour); err != nil {
		return err
	}
	if r.clickUpPollDur, err = parsePosDuration("clickup.poll_interval", r.ClickUp.PollInterval, 30*time.Second); err != nil {
		return err
	}
	if strings.TrimSpace(r.LiveLog.ListenAddr) == "" {
		r.LiveLog.ListenAddr = "127.0.0.1:8787"
	}
	if strings.TrimSpace(r.GitHub.PRLabel) == "" {
		r.GitHub.PRLabel = "aigency"
	}
	if strings.TrimSpace(r.GitHub.BranchPrefix) == "" {
		r.GitHub.BranchPrefix = "aigency/"
	}
	return nil
}

func parsePosDuration(field, raw string, fallback time.Duration) (time.Duration, error) {
	if strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s %q must be a positive Go duration", field, raw)
	}
	return d, nil
}

func loadSystem(dir, folderName string) (*SystemConfig, error) {
	tomlPath := filepath.Join(dir, "system.toml")
	raw, err := os.ReadFile(tomlPath)
	if err != nil {
		return nil, fmt.Errorf("aigency config: reading %s: %w", tomlPath, err)
	}
	if err := checkHygiene(tomlPath, string(raw)); err != nil {
		return nil, err
	}
	var s SystemConfig
	if err := decodeStrictTOML(raw, &s); err != nil {
		return nil, fmt.Errorf("aigency config: parsing %s: %w", tomlPath, err)
	}
	s.Dir = dir
	if !systemIDPattern.MatchString(s.ID) {
		return nil, fmt.Errorf("aigency config: %s: invalid id %q", tomlPath, s.ID)
	}
	if s.ID != folderName {
		return nil, fmt.Errorf("aigency config: %s: id %q does not match folder name %q", tomlPath, s.ID, folderName)
	}
	if strings.TrimSpace(s.Name) == "" {
		return nil, fmt.Errorf("aigency config: %s: empty name", tomlPath)
	}
	switch s.Autonomy {
	case AutonomyActsAlone, AutonomyPrepareOnly:
	default:
		return nil, fmt.Errorf("aigency config: %s: invalid autonomy %q", tomlPath, s.Autonomy)
	}
	if len(s.MatchTerms) == 0 {
		return nil, fmt.Errorf("aigency config: %s: match_terms must not be empty", tomlPath)
	}

	rules, err := readRequiredFile(filepath.Join(dir, "rules.md"))
	if err != nil {
		return nil, err
	}
	vibes, err := readRequiredFile(filepath.Join(dir, "vibes.md"))
	if err != nil {
		return nil, err
	}
	s.Rules = rules
	s.Vibes = vibes

	switch s.Kind {
	case KindSite:
		if len(s.Repos) == 0 {
			return nil, fmt.Errorf("aigency config: %s: site requires at least one [[repos]] entry", tomlPath)
		}
		for _, r := range s.Repos {
			if strings.TrimSpace(r.Repo) == "" || strings.TrimSpace(r.DefaultBranch) == "" {
				return nil, fmt.Errorf("aigency config: %s: repo entry missing repo or default_branch", tomlPath)
			}
		}
		if len(s.SiteWalk.ProdURLs) == 0 {
			return nil, fmt.Errorf("aigency config: %s: site requires site_walk.prod_urls", tomlPath)
		}
		for _, vp := range s.SiteWalk.Viewports {
			if _, _, err := scfg.ParseViewport(vp); err != nil {
				return nil, fmt.Errorf("aigency config: %s: site_walk viewport %q: %w", tomlPath, vp, err)
			}
		}
		flows, err := readRequiredFile(filepath.Join(dir, "flows.md"))
		if err != nil {
			return nil, err
		}
		s.Flows = flows
	case KindWordPress:
		if strings.TrimSpace(s.WordPress.Install) == "" || strings.TrimSpace(s.WordPress.Path) == "" || strings.TrimSpace(s.WordPress.Hostname) == "" {
			return nil, fmt.Errorf("aigency config: %s: wordpress requires install, path, and hostname", tomlPath)
		}
		s.ChangesDir = filepath.Join(dir, "changes")
		if info, err := os.Stat(s.ChangesDir); err != nil || !info.IsDir() {
			return nil, fmt.Errorf("aigency config: %s: wordpress system requires changes/ directory", dir)
		}
	case KindVM:
		if strings.TrimSpace(s.VM.Instance) == "" || strings.TrimSpace(s.VM.Zone) == "" || strings.TrimSpace(s.VM.Project) == "" {
			return nil, fmt.Errorf("aigency config: %s: vm requires instance, zone, and project", tomlPath)
		}
		s.ChangesDir = filepath.Join(dir, "changes")
		if info, err := os.Stat(s.ChangesDir); err != nil || !info.IsDir() {
			return nil, fmt.Errorf("aigency config: %s: vm system requires changes/ directory", dir)
		}
	default:
		return nil, fmt.Errorf("aigency config: %s: invalid kind %q", tomlPath, s.Kind)
	}
	return &s, nil
}

func readRequiredFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("aigency config: reading required file %s: %w", path, err)
	}
	text := string(data)
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("aigency config: required file %s is empty", path)
	}
	if err := checkHygiene(path, text); err != nil {
		return "", err
	}
	return text, nil
}

// checkHygiene refuses accidental embedded secrets or specific CVE identifiers
// in repository configuration and briefs.
func checkHygiene(path, text string) error {
	var sf *agents.SecretFilter
	if sf.Text(text) != text {
		return fmt.Errorf("aigency config: %s appears to contain a literal secret value (use an *_env name instead)", path)
	}
	if m := cvePattern.FindString(text); m != "" {
		return fmt.Errorf("aigency config: %s references %s (specific vulnerabilities do not belong in the systems repo)", path, m)
	}
	return nil
}

func validateDeps(b *Bundle) error {
	for _, s := range b.Systems {
		for _, dep := range s.DependsOn {
			if _, ok := b.byID[dep]; !ok {
				return fmt.Errorf("aigency config: system %q depends_on unknown system %q", s.ID, dep)
			}
		}
	}
	// Cycle detection via 3-color DFS.
	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	color := make(map[string]int, len(b.Systems))
	var dfs func(id string) error
	dfs = func(id string) error {
		color[id] = visiting
		for _, dep := range b.byID[id].DependsOn {
			switch color[dep] {
			case visiting:
				return fmt.Errorf("aigency config: dependency cycle involving %q and %q", id, dep)
			case unvisited:
				if err := dfs(dep); err != nil {
					return err
				}
			}
		}
		color[id] = visited
		return nil
	}
	for _, s := range b.Systems {
		if color[s.ID] == unvisited {
			if err := dfs(s.ID); err != nil {
				return err
			}
		}
	}
	return nil
}
