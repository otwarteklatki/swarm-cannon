// Package clickup implements AIgency's ClickUp API v2 polling client and
// two-way board synchronizer (ADR 0003).
package clickup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultBaseURL = "https://api.clickup.com/api/v2"

// RateLimiter enforces a conservative token bucket (default 90 req/min,
// safely below ClickUp Business's 100 req/min per-token quota).
type RateLimiter struct {
	mu       sync.Mutex
	maxPerMin int
	stamps   []time.Time
	now      func() time.Time
}

// NewRateLimiter creates a sliding-window limiter capped at maxPerMin calls/minute.
func NewRateLimiter(maxPerMin int) *RateLimiter {
	if maxPerMin <= 0 {
		maxPerMin = 90
	}
	return &RateLimiter{
		maxPerMin: maxPerMin,
		now:       time.Now,
	}
}

// Wait blocks until one request slot is available or ctx is canceled.
func (r *RateLimiter) Wait(ctx context.Context) error {
	for {
		r.mu.Lock()
		now := r.now()
		cutoff := now.Add(-time.Minute)
		kept := r.stamps[:0]
		for _, ts := range r.stamps {
			if ts.After(cutoff) {
				kept = append(kept, ts)
			}
		}
		r.stamps = kept
		if len(r.stamps) < r.maxPerMin {
			r.stamps = append(r.stamps, now)
			r.mu.Unlock()
			return nil
		}
		waitDur := r.stamps[0].Add(time.Minute).Sub(now)
		r.mu.Unlock()
		if waitDur <= 0 {
			continue
		}
		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// User is a ClickUp user returned by /user, task creators, or comments.
type User struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	Email    string `json:"email"`
}

// ListSchema captures the statuses and custom fields discovered on the ClickUp list.
type ListSchema struct {
	ListID   string
	Statuses map[string]string            // lower(status name) -> canonical status name
	Fields   map[string]CustomFieldSchema // lower(field name) -> schema
}

// CustomFieldSchema describes one UI-created custom field and any dropdown options.
type CustomFieldSchema struct {
	ID      string
	Name    string
	Type    string
	Options map[string]string // lower(option name) -> option UUID
}

// Task is a ClickUp task returned by the v2 API.
type Task struct {
	ID                  string             `json:"id"`
	Name                string             `json:"name"`
	MarkdownDescription string             `json:"markdown_description,omitempty"`
	TextContent         string             `json:"text_content,omitempty"`
	Status              TaskStatus         `json:"status"`
	Creator             User               `json:"creator"`
	DateUpdated         string             `json:"date_updated"`
	URL                 string             `json:"url"`
	CustomFields        []TaskCustomField  `json:"custom_fields,omitempty"`
}

// TaskStatus is the status block on a ClickUp task.
type TaskStatus struct {
	Status string `json:"status"`
	Type   string `json:"type"`
}

// TaskCustomField is one populated custom field value on a ClickUp task.
type TaskCustomField struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	Value      any    `json:"value"`
	TypeConfig struct {
		Options []struct {
			ID         string `json:"id"`
			Name       string `json:"name"`
			OrderIndex int    `json:"orderindex"`
		} `json:"options"`
	} `json:"type_config"`
}

// FieldString extracts a human-readable string value from custom field name.
func (t Task) FieldString(fieldName string) string {
	for _, cf := range t.CustomFields {
		if !strings.EqualFold(cf.Name, fieldName) || cf.Value == nil {
			continue
		}
		if cf.Type == "drop_down" {
			// ClickUp returns drop_down values as orderindex (number or string) or option UUID.
			valStr := fmt.Sprint(cf.Value)
			for _, opt := range cf.TypeConfig.Options {
				if opt.ID == valStr || strconv.Itoa(opt.OrderIndex) == valStr {
					return opt.Name
				}
			}
		}
		return fmt.Sprint(cf.Value)
	}
	return ""
}

// UpdatedMS parses DateUpdated (epoch milliseconds string) into int64.
func (t Task) UpdatedMS() int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(t.DateUpdated), 10, 64)
	return n
}

// Comment is one ClickUp task comment.
type Comment struct {
	ID          string `json:"id"`
	CommentText string `json:"comment_text"`
	User        User   `json:"user"`
	Date        string `json:"date"`
}

// RichTextBlock is one element of ClickUp's structured comment array.
type RichTextBlock struct {
	Text       string            `json:"text"`
	Attributes map[string]any    `json:"attributes,omitempty"`
}

// Client talks to ClickUp API v2 with a Personal API token (no Bearer prefix).
type Client struct {
	token   string
	baseURL string
	http    *http.Client
	limiter *RateLimiter
}

// NewClient constructs a ClickUp API v2 client.
func NewClient(token, baseURL string, httpClient *http.Client) *Client {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = defaultBaseURL
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 25 * time.Second}
	}
	return &Client{
		token:   strings.TrimSpace(token),
		baseURL: strings.TrimRight(baseURL, "/"),
		http:    httpClient,
		limiter: NewRateLimiter(90),
	}
}

func (c *Client) doJSON(ctx context.Context, method, path string, reqBody, respDst any) error {
	if c.token == "" {
		return errors.New("clickup: empty API token")
	}
	if err := c.limiter.Wait(ctx); err != nil {
		return err
	}
	var body io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("clickup: encoding request: %w", err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return err
	}
	// ClickUp Personal API tokens go directly in Authorization with NO "Bearer " prefix.
	req.Header.Set("Authorization", c.token)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusTooManyRequests {
		return fmt.Errorf("clickup: rate limited (HTTP 429) on %s %s", method, path)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("clickup: %s %s returned HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	if respDst != nil {
		if err := json.NewDecoder(resp.Body).Decode(respDst); err != nil {
			return fmt.Errorf("clickup: decoding %s %s: %w", method, path, err)
		}
	}
	return nil
}

// Self returns the authenticated AIgency ClickUp user (GET /user).
func (c *Client) Self(ctx context.Context) (User, error) {
	var resp struct {
		User User `json:"user"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/user", nil, &resp); err != nil {
		return User{}, err
	}
	return resp.User, nil
}

// DiscoverList fetches the List's configured statuses and custom field IDs.
func (c *Client) DiscoverList(ctx context.Context, listID string) (*ListSchema, error) {
	var listResp struct {
		Statuses []struct {
			Status string `json:"status"`
		} `json:"statuses"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/list/"+url.PathEscape(listID), nil, &listResp); err != nil {
		return nil, err
	}
	var fieldsResp struct {
		Fields []struct {
			ID         string `json:"id"`
			Name       string `json:"name"`
			Type       string `json:"type"`
			TypeConfig struct {
				Options []struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"options"`
			} `json:"type_config"`
		} `json:"fields"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/list/"+url.PathEscape(listID)+"/field", nil, &fieldsResp); err != nil {
		return nil, err
	}
	schema := &ListSchema{
		ListID:   listID,
		Statuses: make(map[string]string, len(listResp.Statuses)),
		Fields:   make(map[string]CustomFieldSchema, len(fieldsResp.Fields)),
	}
	for _, s := range listResp.Statuses {
		schema.Statuses[strings.ToLower(strings.TrimSpace(s.Status))] = s.Status
	}
	for _, f := range fieldsResp.Fields {
		fs := CustomFieldSchema{
			ID:      f.ID,
			Name:    f.Name,
			Type:    f.Type,
			Options: make(map[string]string, len(f.TypeConfig.Options)),
		}
		for _, opt := range f.TypeConfig.Options {
			fs.Options[strings.ToLower(strings.TrimSpace(opt.Name))] = opt.ID
		}
		schema.Fields[strings.ToLower(strings.TrimSpace(f.Name))] = fs
	}
	return schema, nil
}

// PollTasks lists tasks updated after updatedAfterMS (inclusive of closed tasks).
func (c *Client) PollTasks(ctx context.Context, listID string, updatedAfterMS int64) ([]Task, error) {
	var all []Task
	for page := 0; page < 20; page++ {
		q := url.Values{}
		q.Set("include_closed", "true")
		q.Set("page", strconv.Itoa(page))
		if updatedAfterMS > 0 {
			q.Set("date_updated_gt", strconv.FormatInt(updatedAfterMS, 10))
		}
		var resp struct {
			Tasks    []Task `json:"tasks"`
			LastPage bool   `json:"last_page"`
		}
		path := fmt.Sprintf("/list/%s/task?%s", url.PathEscape(listID), q.Encode())
		if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
			return nil, err
		}
		all = append(all, resp.Tasks...)
		if resp.LastPage || len(resp.Tasks) == 0 {
			break
		}
	}
	return all, nil
}

// CreateTask creates a new task using markdown_description (never plain description).
func (c *Client) CreateTask(ctx context.Context, listID, name, markdownDesc, status string) (Task, error) {
	body := map[string]any{
		"name":                 name,
		"markdown_description": markdownDesc,
	}
	if status != "" {
		body["status"] = status
	}
	var out Task
	if err := c.doJSON(ctx, http.MethodPost, "/list/"+url.PathEscape(listID)+"/task", body, &out); err != nil {
		return Task{}, err
	}
	return out, nil
}

// UpdateTaskStatus moves taskID to status.
func (c *Client) UpdateTaskStatus(ctx context.Context, taskID, status string) error {
	return c.doJSON(ctx, http.MethodPut, "/task/"+url.PathEscape(taskID), map[string]any{
		"status": status,
	}, nil)
}

// UpdateTaskMarkdown updates a task's title and/or markdown_description.
func (c *Client) UpdateTaskMarkdown(ctx context.Context, taskID, name, markdownDesc string) error {
	body := map[string]any{}
	if name != "" {
		body["name"] = name
	}
	if markdownDesc != "" {
		body["markdown_description"] = markdownDesc
	}
	return c.doJSON(ctx, http.MethodPut, "/task/"+url.PathEscape(taskID), body, nil)
}

// SetCustomField sets a custom field value on taskID.
func (c *Client) SetCustomField(ctx context.Context, taskID, fieldID string, value any) error {
	path := fmt.Sprintf("/task/%s/field/%s", url.PathEscape(taskID), url.PathEscape(fieldID))
	return c.doJSON(ctx, http.MethodPost, path, map[string]any{"value": value}, nil)
}

// PostRichComment posts a structured rich-text comment array (avoiding ClickUp's
// plain comment_text raw-markdown quirk).
func (c *Client) PostRichComment(ctx context.Context, taskID string, blocks []RichTextBlock) error {
	return c.doJSON(ctx, http.MethodPost, "/task/"+url.PathEscape(taskID)+"/comment", map[string]any{
		"comment":    blocks,
		"notify_all": false,
	}, nil)
}

// PostTextComment posts a simple formatted comment using the rich-text array form.
func (c *Client) PostTextComment(ctx context.Context, taskID, text string) error {
	return c.PostRichComment(ctx, taskID, []RichTextBlock{{Text: text + "\n"}})
}

// ListComments lists comments on taskID.
func (c *Client) ListComments(ctx context.Context, taskID string) ([]Comment, error) {
	var resp struct {
		Comments []Comment `json:"comments"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/task/"+url.PathEscape(taskID)+"/comment", nil, &resp); err != nil {
		return nil, err
	}
	return resp.Comments, nil
}

// StatusChangeActor returns the ClickUp user ID that most recently changed
// taskID's status (from ClickUp's task status history / activity endpoint), or 0
// when unavailable.
func (c *Client) StatusChangeActor(ctx context.Context, taskID string) (int64, error) {
	var resp struct {
		History []struct {
			Field string `json:"field"`
			User  User   `json:"user"`
			After struct {
				Status string `json:"status"`
			} `json:"after"`
		} `json:"history"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/task/"+url.PathEscape(taskID)+"/history", nil, &resp); err != nil {
		return 0, err
	}
	for i := len(resp.History) - 1; i >= 0; i-- {
		h := resp.History[i]
		if strings.EqualFold(h.Field, "status") && h.User.ID != 0 {
			return h.User.ID, nil
		}
	}
	return 0, nil
}
