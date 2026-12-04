// Package slack sends AIgency's outbound Slack bot notices in the three
// permitted cases (Q16): a card needs a person, a production change went live,
// or a change was undone.
package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"slop-cannon/internal/agents"
	"slop-cannon/internal/domain"
)

const defaultBaseURL = "https://slack.com/api"

// Notifier posts formatted, secret-redacted notices to one Slack channel.
type Notifier struct {
	token   string
	channel string
	baseURL string
	http    *http.Client
}

// NewNotifier creates a Slack bot notifier targeting channelID.
func NewNotifier(token, channelID, baseURL string, httpClient *http.Client) *Notifier {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = defaultBaseURL
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	return &Notifier{
		token:   strings.TrimSpace(token),
		channel: strings.TrimSpace(channelID),
		baseURL: strings.TrimRight(baseURL, "/"),
		http:    httpClient,
	}
}

// NotifyNeedsPerson alerts operators that a card moved to Needs a person.
func (n *Notifier) NotifyNeedsPerson(ctx context.Context, systemID string, beadID domain.BeadID, title, reason, liveLogURL string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "*[Needs a person]* `%s` — %s (`%s`)\n", systemID, title, beadID)
	if strings.TrimSpace(reason) != "" {
		fmt.Fprintf(&b, "Reason: %s\n", strings.TrimSpace(reason))
	}
	if liveLogURL != "" {
		fmt.Fprintf(&b, "Live log: %s", liveLogURL)
	}
	return n.post(ctx, b.String())
}

// NotifyProductionLive announces that a reviewed change reached production and
// entered the 24-hour Watch.
func (n *Notifier) NotifyProductionLive(ctx context.Context, systemID string, beadID domain.BeadID, title, summary, prURL, liveLogURL string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "*[Production live — 24h Watch started]* `%s` — %s (`%s`)\n", systemID, title, beadID)
	if strings.TrimSpace(summary) != "" {
		fmt.Fprintf(&b, "%s\n", strings.TrimSpace(summary))
	}
	if prURL != "" {
		fmt.Fprintf(&b, "PR: %s\n", prURL)
	}
	if liveLogURL != "" {
		fmt.Fprintf(&b, "Live log: %s", liveLogURL)
	}
	return n.post(ctx, b.String())
}

// NotifyChangeUndone announces that an agent chose to undo/restore a production change.
func (n *Notifier) NotifyChangeUndone(ctx context.Context, systemID string, beadID domain.BeadID, title, reason, liveLogURL string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "*[Change undone]* `%s` — %s (`%s`)\n", systemID, title, beadID)
	if strings.TrimSpace(reason) != "" {
		fmt.Fprintf(&b, "Reason: %s\n", strings.TrimSpace(reason))
	}
	if liveLogURL != "" {
		fmt.Fprintf(&b, "Live log: %s", liveLogURL)
	}
	return n.post(ctx, b.String())
}

func (n *Notifier) post(ctx context.Context, text string) error {
	if n.token == "" || n.channel == "" {
		return errors.New("slack: token or post_channel is empty")
	}
	var sf *agents.SecretFilter
	clean := sf.Text(strings.TrimSpace(text))
	raw, err := json.Marshal(map[string]any{
		"channel":      n.channel,
		"text":         clean,
		"unfurl_links": false,
		"unfurl_media": false,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.baseURL+"/chat.postMessage", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+n.token)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	resp, err := n.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("slack: chat.postMessage HTTP %d", resp.StatusCode)
	}
	var out struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return fmt.Errorf("slack: decoding response: %w", err)
	}
	if !out.OK {
		return fmt.Errorf("slack: chat.postMessage error: %s", out.Error)
	}
	return nil
}
