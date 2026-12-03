package collectors

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	acfg "slop-cannon/internal/aigency/config"
)

// SentryIssue is a compact representation of an unresolved Sentry issue.
type SentryIssue struct {
	ID        string `json:"id"`
	ShortID   string `json:"shortId"`
	Title     string `json:"title"`
	Culprit   string `json:"culprit"`
	Level     string `json:"level"`
	Count     string `json:"count"`
	UserCount int    `json:"userCount"`
	FirstSeen string `json:"firstSeen"`
	LastSeen  string `json:"lastSeen"`
	Permalink string `json:"permalink"`
}

func (c *Collector) collectSentry(ctx context.Context, root acfg.SentryRootCfg, sys *acfg.SystemConfig) []Reading {
	now := c.now()
	if len(sys.Sentry.Projects) == 0 {
		return []Reading{notConfigured("sentry", sys.ID, now, "no Sentry projects configured for system")}
	}
	org := strings.TrimSpace(sys.Sentry.Org)
	if org == "" {
		org = strings.TrimSpace(root.DefaultOrg)
	}
	tok := strings.TrimSpace(c.env(root.TokenEnv))
	if tok == "" {
		return []Reading{couldntCheck("sentry", org, now, fmt.Errorf("missing env %s", root.TokenEnv))}
	}
	baseURL := strings.TrimRight(c.SentryBaseURL, "/")
	if baseURL == "" {
		baseURL = "https://sentry.io/api/0"
	}

	out := make([]Reading, 0, len(sys.Sentry.Projects))
	for _, proj := range sys.Sentry.Projects {
		target := org + "/" + proj
		endpoint := fmt.Sprintf("%s/projects/%s/%s/issues/?query=%s&statsPeriod=24h",
			baseURL, url.PathEscape(org), url.PathEscape(proj), url.QueryEscape("is:unresolved"))
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			out = append(out, couldntCheck("sentry", target, now, err))
			continue
		}
		req.Header.Set("Authorization", "Bearer "+tok)

		resp, err := c.httpClient().Do(req)
		if err != nil {
			out = append(out, couldntCheck("sentry", target, now, err))
			continue
		}
		var issues []SentryIssue
		decErr := json.NewDecoder(resp.Body).Decode(&issues)
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			out = append(out, couldntCheck("sentry", target, now, formatHTTPError("sentry", resp.StatusCode)))
			continue
		}
		if decErr != nil {
			out = append(out, couldntCheck("sentry", target, now, decErr))
			continue
		}
		for i := range issues {
			issues[i].Title = redactString(issues[i].Title)
			issues[i].Culprit = redactString(issues[i].Culprit)
		}
		out = append(out, Reading{
			Source:      "sentry",
			Target:      target,
			Status:      StatusOK,
			CollectedAt: now,
			Payload:     issues,
		})
	}
	return out
}

// SlackMessage is a compact message returned by conversations.history.
type SlackMessage struct {
	TS   string `json:"ts"`
	User string `json:"user,omitempty"`
	Bot  string `json:"bot_id,omitempty"`
	Text string `json:"text"`
}

type slackHistoryResp struct {
	OK       bool           `json:"ok"`
	Error    string         `json:"error,omitempty"`
	Messages []SlackMessage `json:"messages"`
}

func (c *Collector) collectSlackChannel(ctx context.Context, cfg acfg.SlackConfig, channelID string, since time.Time) Reading {
	now := c.now()
	tok := strings.TrimSpace(c.env(cfg.TokenEnv))
	if tok == "" {
		return couldntCheck("slack", channelID, now, fmt.Errorf("missing env %s", cfg.TokenEnv))
	}
	baseURL := strings.TrimRight(c.SlackBaseURL, "/")
	if baseURL == "" {
		baseURL = "https://slack.com/api"
	}
	q := url.Values{}
	q.Set("channel", channelID)
	q.Set("limit", "100")
	if !since.IsZero() {
		q.Set("oldest", strconv.FormatInt(since.Unix(), 10))
	}
	endpoint := baseURL + "/conversations.history?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return couldntCheck("slack", channelID, now, err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return couldntCheck("slack", channelID, now, err)
	}
	var payload slackHistoryResp
	decErr := json.NewDecoder(resp.Body).Decode(&payload)
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return couldntCheck("slack", channelID, now, formatHTTPError("slack", resp.StatusCode))
	}
	if decErr != nil {
		return couldntCheck("slack", channelID, now, decErr)
	}
	if !payload.OK {
		return couldntCheck("slack", channelID, now, fmt.Errorf("slack api: %s", payload.Error))
	}

	syncFailure := false
	for i := range payload.Messages {
		payload.Messages[i].Text = redactString(truncate(payload.Messages[i].Text, 1200))
		lower := strings.ToLower(payload.Messages[i].Text)
		if strings.Contains(lower, "sync failed") || strings.Contains(lower, "airtable sync") || strings.Contains(lower, "triage failed") {
			syncFailure = true
		}
	}

	return Reading{
		Source:      "slack",
		Target:      channelID,
		Status:      StatusOK,
		CollectedAt: now,
		WindowStart: since,
		Payload: map[string]any{
			"messages":              payload.Messages,
			"sync_failure_detected": syncFailure,
		},
	}
}
