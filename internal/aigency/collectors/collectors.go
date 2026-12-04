// Package collectors fetches raw, unfiltered read-only evidence for each
// onboarded system (ADR 0004 & ADR 0006). Go never filters application errors
// or applies numeric thresholds; every source reading is explicitly tagged
// "ok", "couldnt_check", or "not_configured" and passed to the Watcher agent.
package collectors

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"slop-cannon/internal/agents"
	acfg "slop-cannon/internal/aigency/config"
	"slop-cannon/internal/proc"
)

// SourceStatus marks whether a read-only collector succeeded, failed, or is
// not configured on the target system yet.
type SourceStatus string

// SourceStatus values indicating whether a source succeeded, failed, or is unconfigured.
const (
	StatusOK            SourceStatus = "ok"
	StatusCouldntCheck  SourceStatus = "couldnt_check"
	StatusNotConfigured SourceStatus = "not_configured"
)

// Reading is the unfiltered output of one read-only evidence source.
type Reading struct {
	Source      string       `json:"source"`
	Target      string       `json:"target,omitempty"`
	Status      SourceStatus `json:"status"`
	Error       string       `json:"error,omitempty"`
	CollectedAt time.Time    `json:"collected_at"`
	WindowStart time.Time    `json:"window_start,omitempty"`
	Payload     any          `json:"payload,omitempty"`
}

// Bundle is the full unfiltered evidence snapshot handed to the Watcher for one system.
type Bundle struct {
	SystemID    string    `json:"system_id"`
	SystemKind  string    `json:"system_kind"`
	CollectedAt time.Time `json:"collected_at"`
	WindowStart time.Time `json:"window_start"`
	Readings    []Reading `json:"readings"`
}

// CouldntCheckSources returns the source names whose readings failed.
func (b *Bundle) CouldntCheckSources() []string {
	var out []string
	for _, r := range b.Readings {
		if r.Status == StatusCouldntCheck {
			label := r.Source
			if r.Target != "" {
				label += ":" + r.Target
			}
			out = append(out, label)
		}
	}
	return out
}

// NotConfiguredSources returns the source names explicitly marked not configured.
func (b *Bundle) NotConfiguredSources() []string {
	var out []string
	for _, r := range b.Readings {
		if r.Status == StatusNotConfigured {
			label := r.Source
			if r.Target != "" {
				label += ":" + r.Target
			}
			out = append(out, label)
		}
	}
	return out
}

// RedactedJSON marshals the bundle as indented JSON with secrets masked.
func (b *Bundle) RedactedJSON() (string, error) {
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return "", err
	}
	var sf *agents.SecretFilter
	return sf.Text(string(raw)), nil
}

// Baseline is the before-change snapshot captured right before merge or
// production apply (ADR 0006), including dependent sites for WordPress systems.
type Baseline struct {
	SystemID   string    `json:"system_id"`
	CapturedAt time.Time `json:"captured_at"`
	Primary    Bundle    `json:"primary"`
	Dependents []Bundle  `json:"dependents,omitempty"`
}

// Collector runs read-only evidence collection with injectable seams for tests.
type Collector struct {
	HTTP            *http.Client
	Exec            func(context.Context, proc.Spec) (proc.Result, error)
	Env             func(string) string
	Now             func() time.Time
	AirtableBaseURL string
	SentryBaseURL   string
	SlackBaseURL    string
}

// New returns a Collector configured for production HTTP, subprocess, and env access.
func New() *Collector {
	return &Collector{
		HTTP:            &http.Client{Timeout: 25 * time.Second},
		Exec:            proc.Run,
		Env:             os.Getenv,
		Now:             func() time.Time { return time.Now().UTC() },
		AirtableBaseURL: "https://api.airtable.com/v0",
		SentryBaseURL:   "https://sentry.io/api/0",
		SlackBaseURL:    "https://slack.com/api",
	}
}

func (c *Collector) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 25 * time.Second}
}

func (c *Collector) execFn() func(context.Context, proc.Spec) (proc.Result, error) {
	if c.Exec != nil {
		return c.Exec
	}
	return proc.Run
}

func (c *Collector) env(name string) string {
	if strings.TrimSpace(name) == "" {
		return ""
	}
	if c.Env != nil {
		return c.Env(name)
	}
	return os.Getenv(name)
}

func (c *Collector) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

// CollectSystem gathers every configured read-only signal for sys over [since, now].
func (c *Collector) CollectSystem(ctx context.Context, cfg *acfg.Bundle, sys *acfg.SystemConfig, since time.Time) Bundle {
	now := c.now()
	if since.IsZero() {
		since = now.Add(-24 * time.Hour)
	}
	b := Bundle{
		SystemID:    sys.ID,
		SystemKind:  string(sys.Kind),
		CollectedAt: now,
		WindowStart: since,
	}

	// Common sources across all system kinds (ADR 0004).
	b.Readings = append(b.Readings, c.collectAirtable(ctx, cfg.Root.Airtable, sys))

	channels := sys.Slack.ReadChannels
	if len(channels) == 0 {
		channels = cfg.Root.Slack.DefaultReadChannels
	}
	for _, ch := range channels {
		b.Readings = append(b.Readings, c.collectSlackChannel(ctx, cfg.Root.Slack, ch, since))
	}

	// System-kind-specific sources.
	switch sys.Kind {
	case acfg.KindSite:
		b.Readings = append(b.Readings, c.collectSentry(ctx, cfg.Root.Sentry, sys)...)
		for _, repo := range sys.Repos {
			b.Readings = append(b.Readings, c.collectGitHubRepo(ctx, cfg.Root.GitHub, repo))
		}
		b.Readings = append(b.Readings, c.collectCloudRunLogs(ctx, sys, since))
		for _, u := range sys.SiteWalk.ProdURLs {
			b.Readings = append(b.Readings, c.probeHTTP(ctx, "http_probe", u))
		}
	case acfg.KindWordPress:
		b.Readings = append(b.Readings, c.collectWordPress(ctx, cfg, sys, since)...)
	case acfg.KindVM:
		b.Readings = append(b.Readings, c.collectVMHealth(ctx, cfg.Root.VMSSH, sys))
		b.Readings = append(b.Readings, c.collectVMLogs(ctx, sys, since))
	}

	return b
}

// CaptureBaseline captures a 24-hour before-change baseline snapshot for sys,
// plus baselines for every dependent site when sys is a WordPress install (ADR 0006).
func (c *Collector) CaptureBaseline(ctx context.Context, cfg *acfg.Bundle, sys *acfg.SystemConfig) Baseline {
	now := c.now()
	since := now.Add(-24 * time.Hour)
	base := Baseline{
		SystemID:   sys.ID,
		CapturedAt: now,
		Primary:    c.CollectSystem(ctx, cfg, sys, since),
	}
	if sys.Kind == acfg.KindWordPress {
		for _, dep := range cfg.DependentsOf(sys.ID) {
			if dep.Kind == acfg.KindSite {
				base.Dependents = append(base.Dependents, c.CollectSystem(ctx, cfg, dep, since))
			}
		}
	}
	return base
}

func redactString(s string) string {
	var sf *agents.SecretFilter
	return sf.Text(s)
}

func couldntCheck(source, target string, now time.Time, err error) Reading {
	msg := ""
	if err != nil {
		msg = redactString(err.Error())
	}
	return Reading{
		Source:      source,
		Target:      target,
		Status:      StatusCouldntCheck,
		Error:       msg,
		CollectedAt: now,
	}
}

func notConfigured(source, target string, now time.Time, reason string) Reading {
	return Reading{
		Source:      source,
		Target:      target,
		Status:      StatusNotConfigured,
		Error:       reason,
		CollectedAt: now,
	}
}

func formatHTTPError(source string, status int) error {
	return fmt.Errorf("%s: HTTP %d", source, status)
}
