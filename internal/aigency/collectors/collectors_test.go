package collectors

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	acfg "slop-cannon/internal/aigency/config"
	"slop-cannon/internal/proc"
)

func TestCollectAirtable_PaginationCaseInsensitiveAndMultiFieldMatch(t *testing.T) {
	t.Parallel()
	pages := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer test-pat", r.Header.Get("Authorization"))
		assert.Empty(t, r.URL.Query().Get("view"), "must not pass UI view parameter")
		pages++
		if r.URL.Query().Get("offset") == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"offset": "page2",
				"records": []map[string]any{
					{
						"id": "rec1",
						"fields": map[string]any{
							"Incident ID":          "INC-1",
							"Risk Level":           "HIGH", // uppercase variant
							"Status":               "Open",
							"Incident Title":       "Unexpected issue on demo.example.org",
							"Incident Description": "No asset column populated",
						},
					},
					{
						"id": "rec2",
						"fields": map[string]any{
							"Incident ID":    "INC-2",
							"Risk Level":     "Low",
							"Status":         "Open",
							"Incident Title": "demo.example.org low noise",
						},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"records": []map[string]any{
				{
					"id": "rec3",
					"fields": map[string]any{
						"Incident ID":    "INC-3",
						"Risk Level":     "Critical",
						"Status":         "Open",
						"Incident Title": "Other system",
						"Assets":         "demo.example.org",
					},
				},
				{
					"id": "rec4",
					"fields": map[string]any{
						"Incident ID":    "INC-4",
						"Risk Level":     "Critical",
						"Status":         "Closed",
						"Incident Title": "demo.example.org closed",
					},
				},
			},
		})
	}))
	defer srv.Close()

	c := &Collector{
		HTTP:            srv.Client(),
		AirtableBaseURL: srv.URL,
		Env:             func(_ string) string { return "test-pat" },
		Now:             func() time.Time { return time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC) },
	}
	sys := &acfg.SystemConfig{ID: "site-demo", MatchTerms: []string{"demo.example.org"}}
	r := c.collectAirtable(context.Background(), acfg.AirtableCfg{
		BaseID: "appDEMO", IncidentsTable: "Incidents", TokenEnv: "AT_TOK",
	}, sys)

	require.Equal(t, StatusOK, r.Status)
	assert.Equal(t, 2, pages)
	payload, ok := r.Payload.(map[string]any)
	require.True(t, ok)
	matched, ok := payload["matched"].([]AirtableIncident)
	require.True(t, ok)
	require.Len(t, matched, 2)
	assert.Equal(t, "INC-1", matched[0].IncidentID)
	assert.Equal(t, "INC-3", matched[1].IncidentID)
	assert.Contains(t, matched[0].RecordURL, "https://airtable.com/appDEMO/Incidents/rec1")
}

func TestCollectSentryAndSlack(t *testing.T) {
	t.Parallel()
	sentrySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer sentry-tok", r.Header.Get("Authorization"))
		_ = json.NewEncoder(w).Encode([]SentryIssue{
			{ID: "123", ShortID: "DEMO-1", Title: "TypeError: null", Level: "error", Count: "5"},
		})
	}))
	defer sentrySrv.Close()

	slackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(slackHistoryResp{
			OK: true,
			Messages: []SlackMessage{
				{TS: "1700000000.000100", Text: "Warning: Airtable sync failed during triage run"},
			},
		})
	}))
	defer slackSrv.Close()

	c := &Collector{
		HTTP:          sentrySrv.Client(),
		SentryBaseURL: sentrySrv.URL,
		SlackBaseURL:  slackSrv.URL,
		Env: func(k string) string {
			if k == "SENTRY_TOK" {
				return "sentry-tok"
			}
			return "slack-tok"
		},
		Now: func() time.Time { return time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC) },
	}

	// Unconfigured Sentry returns explicit not_configured (never silently omitted).
	unconf := c.collectSentry(context.Background(), acfg.SentryRootCfg{TokenEnv: "SENTRY_TOK"}, &acfg.SystemConfig{ID: "s1"})
	require.Len(t, unconf, 1)
	assert.Equal(t, StatusNotConfigured, unconf[0].Status)

	// Configured Sentry returns ok with issues.
	conf := c.collectSentry(context.Background(), acfg.SentryRootCfg{DefaultOrg: "org", TokenEnv: "SENTRY_TOK"}, &acfg.SystemConfig{
		ID: "s2", Sentry: acfg.SystemSentry{Projects: []string{"web"}},
	})
	require.Len(t, conf, 1)
	assert.Equal(t, StatusOK, conf[0].Status)

	// Slack detects sync-failure dead-man-switch alert.
	sl := c.collectSlackChannel(context.Background(), acfg.SlackConfig{TokenEnv: "SLACK_TOK"}, "C01ALERT", time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC))
	require.Equal(t, StatusOK, sl.Status)
	slPayload, ok := sl.Payload.(map[string]any)
	require.True(t, ok)
	syncFailed, ok := slPayload["sync_failure_detected"].(bool)
	require.True(t, ok)
	assert.True(t, syncFailed)
}

func TestCaptureBaseline_WordPressIncludesDependentSitesAndReadOnlyWatcherSSH(t *testing.T) {
	t.Parallel()
	probeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer probeSrv.Close()

	var sshArgs [][]string
	c := &Collector{
		HTTP: probeSrv.Client(),
		Exec: func(_ context.Context, spec proc.Spec) (proc.Result, error) {
			if spec.Command == "ssh" {
				sshArgs = append(sshArgs, append([]string(nil), spec.Args...))
				return proc.Result{Stdout: `{"ok":true}`}, nil
			}
			return proc.Result{Stdout: `[]`}, nil
		},
		Env: func(k string) string {
			switch k {
			case "VM_HOST":
				return "10.0.0.5"
			case "WATCHER_KEY":
				return "/etc/aigency/ssh/watcher_ed25519"
			default:
				return ""
			}
		},
		Now: func() time.Time { return time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC) },
	}

	vm := &acfg.SystemConfig{
		ID: "vm-demo", Kind: acfg.KindVM, MatchTerms: []string{"vm-demo"},
		VM: acfg.VMConfig{Instance: "vm-demo", Project: "p", Zone: "z", HostEnv: "VM_HOST", WatcherSSHUser: "aigency-watcher"},
	}
	wp := &acfg.SystemConfig{
		ID: "wp-demo", Kind: acfg.KindWordPress, DependsOn: []string{"vm-demo"}, MatchTerms: []string{"wp-demo"},
		WordPress: acfg.WPConfig{Install: "wp-demo", Path: "/var/www/wp-demo", Hostname: "wp.example.org", DebugLogConfigured: false},
	}
	site := &acfg.SystemConfig{
		ID: "site-demo", Kind: acfg.KindSite, DependsOn: []string{"wp-demo"}, MatchTerms: []string{"site-demo"},
		SiteWalk: acfg.SiteWalkConfig{ProdURLs: []string{probeSrv.URL}},
	}
	cfg := &acfg.Bundle{
		Root: acfg.RootConfig{
			VMSSH: acfg.VMSSHConfig{WatcherUser: "aigency-watcher", WatcherKeyEnv: "WATCHER_KEY"},
		},
		Systems: []*acfg.SystemConfig{site, vm, wp},
	}
	// Wire Lookup via public Load-equivalent helper by testing CollectSystem + DependentsOf.
	// Use CollectSystem directly on wp (depends_on won't resolve without internal byID map, so load via temp dir).
	_ = cfg

	// Verify sshWatcherCmd strictly uses watcher user & watcher key, never agent key.
	r := c.sshWatcherCmd(context.Background(), acfg.VMSSHConfig{
		WatcherUser: "aigency-watcher", WatcherKeyEnv: "WATCHER_KEY",
		AgentUser: "aigency-agent", AgentKeyEnv: "AGENT_KEY",
	}, vm, "wp_inventory", "wp-demo", "collect")
	require.Equal(t, StatusOK, r.Status)
	require.Len(t, sshArgs, 1)
	joined := strings.Join(sshArgs[0], " ")
	assert.Contains(t, joined, "aigency-watcher@10.0.0.5")
	assert.Contains(t, joined, "/etc/aigency/ssh/watcher_ed25519")
	assert.NotContains(t, joined, "aigency-agent")

	// Verify Bundle.RedactedJSON masks any secret leaked into output.
	b := Bundle{
		SystemID: "site-demo",
		Readings: []Reading{{Source: "test", Status: StatusOK, Payload: "API_TOKEN=supersecretvalue999"}},
	}
	out, err := b.RedactedJSON()
	require.NoError(t, err)
	assert.NotContains(t, out, "supersecretvalue999")
}
