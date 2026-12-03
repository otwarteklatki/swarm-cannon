package clickup

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	acfg "slop-cannon/internal/aigency/config"
	"slop-cannon/internal/aigency/state"
	"slop-cannon/internal/domain"
)

type fakeController struct {
	mu          sync.Mutex
	paused      bool
	pausedBy    string
	resumedBy   string
	stopped     []domain.BeadID
	retried     []domain.BeadID
	steered     []string
	humanClosed []domain.BeadID
	humanTasks  []string
}

func (f *fakeController) Pause(_ context.Context, by, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paused = true
	f.pausedBy = by
	return nil
}
func (f *fakeController) Resume(_ context.Context, by string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paused = false
	f.resumedBy = by
	return nil
}
func (f *fakeController) HandleStop(_ context.Context, id domain.BeadID, _, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = append(f.stopped, id)
	return nil
}
func (f *fakeController) HandleRetry(_ context.Context, id domain.BeadID, _, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retried = append(f.retried, id)
	return nil
}
func (f *fakeController) HandleSteer(_ context.Context, _ domain.BeadID, _, comment string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.steered = append(f.steered, comment)
	return nil
}
func (f *fakeController) HandleHumanClose(_ context.Context, id domain.BeadID, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.humanClosed = append(f.humanClosed, id)
	return nil
}
func (f *fakeController) QueueHumanTask(_ context.Context, t Task) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.humanTasks = append(f.humanTasks, t.ID)
	return nil
}
func (f *fakeController) IsPaused() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.paused
}

func TestSynchronizer_AllowlistPauseControlsAndHighCriticalClosure(t *testing.T) {
	t.Parallel()
	const (
		botID     int64 = 999
		allowedID int64 = 101
		otherID   int64 = 555
	)

	var (
		mu             sync.Mutex
		statusUpdates  = map[string]string{}
		postedComments = map[string][]string{}
		historyActor   = map[string]int64{
			"task-self-closed":  botID,     // AIgency's own user -> MUST be bounced back!
			"task-human-closed": allowedID, // Allowlisted human -> accepted!
		}
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "test-cu-token", r.Header.Get("Authorization"), "must not use Bearer prefix")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			_ = json.NewEncoder(w).Encode(map[string]any{"user": User{ID: botID, Username: "AIgency"}})
		case r.Method == http.MethodGet && r.URL.Path == "/list/L1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"statuses": []map[string]string{
					{"status": "Found"}, {"status": "Working"}, {"status": "In review"},
					{"status": "Going live"}, {"status": "Watching"}, {"status": "Done"},
					{"status": "Needs a person"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/list/L1/field":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"fields": []map[string]any{
					{"id": "f-sys", "name": "System", "type": "drop_down"},
					{"id": "f-src", "name": "Source", "type": "drop_down"},
					{"id": "f-sev", "name": "Severity", "type": "drop_down"},
					{"id": "f-pr", "name": "PR", "type": "url"},
					{"id": "f-log", "name": "Live log", "type": "url"},
					{"id": "f-bid", "name": "Bead ID", "type": "short_text"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/list/L1/task":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"last_page": true,
				"tasks": []Task{
					{ID: "ctrl-1", Name: ControlTaskTitle, Status: TaskStatus{Status: "Working"}, DateUpdated: "1000"},
					{
						ID: "task-work", Name: "Fix error", Status: TaskStatus{Status: "Working"}, DateUpdated: "2000",
						CustomFields: []TaskCustomField{{Name: "Bead ID", Value: "ag-10"}},
					},
					{
						ID: "task-self-closed", Name: "High vuln 1", Status: TaskStatus{Status: "Done"}, DateUpdated: "3000",
						CustomFields: []TaskCustomField{
							{Name: "Bead ID", Value: "ag-20"},
							{Name: "Severity", Value: "High"},
						},
					},
					{
						ID: "task-human-closed", Name: "Critical vuln 2", Status: TaskStatus{Status: "Done"}, DateUpdated: "4000",
						CustomFields: []TaskCustomField{
							{Name: "Bead ID", Value: "ag-21"},
							{Name: "Severity", Value: "Critical"},
						},
					},
					{
						ID: "task-unauth-new", Name: "Random task", Creator: User{ID: otherID, Username: "Stranger"}, DateUpdated: "5000",
					},
					{
						ID: "task-auth-new", Name: "Real maintenance", Creator: User{ID: allowedID, Username: "Op"}, DateUpdated: "6000",
					},
				},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/comment"):
			tid := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/task/"), "/comment")
			var cms []Comment
			switch tid {
			case "ctrl-1":
				cms = []Comment{
					{ID: "c-unauth-pause", User: User{ID: otherID, Username: "Stranger"}, CommentText: "/pause"},
					{ID: "c-auth-pause", User: User{ID: allowedID, Username: "Op"}, CommentText: "/pause planned window"},
				}
			case "task-work":
				cms = []Comment{
					{ID: "c-bot", User: User{ID: botID, Username: "AIgency"}, CommentText: "/stop"}, // ignored!
					{ID: "c-unauth", User: User{ID: otherID, Username: "Stranger"}, CommentText: "/stop"},
					{ID: "c-steer", User: User{ID: allowedID, Username: "Op"}, CommentText: "Use Node 16"},
					{ID: "c-stop", User: User{ID: allowedID, Username: "Op"}, CommentText: "/stop wait for Monday"},
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"comments": cms})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/history"):
			tid := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/task/"), "/history")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"history": []map[string]any{
					{"field": "status", "user": User{ID: historyActor[tid]}},
				},
			})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/task/"):
			tid := strings.TrimPrefix(r.URL.Path, "/task/")
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			statusUpdates[tid] = body["status"]
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comment"):
			tid := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/task/"), "/comment")
			var body struct {
				Comment []RichTextBlock `json:"comment"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			var txt strings.Builder
			for _, blk := range body.Comment {
				txt.WriteString(blk.Text)
			}
			mu.Lock()
			postedComments[tid] = append(postedComments[tid], txt.String())
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	st, err := state.OpenStore(t.TempDir())
	require.NoError(t, err)
	ctrl := &fakeController{}
	cfg := &acfg.Bundle{
		Root: acfg.RootConfig{
			ClickUp: acfg.ClickUpConfig{
				ListID:          "L1",
				OperatorUserIDs: []int64{allowedID},
				Statuses: acfg.ClickUpStatuses{
					Found: "Found", Working: "Working", InReview: "In review",
					GoingLive: "Going live", Watching: "Watching", Done: "Done", NeedsPerson: "Needs a person",
				},
				Fields: acfg.ClickUpFields{
					System: "System", Source: "Source", Severity: "Severity",
					PR: "PR", LiveLog: "Live log", BeadID: "Bead ID",
				},
			},
		},
	}

	syncer := NewSynchronizer(NewClient("test-cu-token", srv.URL, srv.Client()), cfg, st, ctrl)
	require.NoError(t, syncer.SyncOnce(context.Background()))

	// 1. Authorized pause ran; unauthorized pause got a refusal comment.
	assert.True(t, ctrl.IsPaused())
	assert.Contains(t, ctrl.pausedBy, "Op")
	assert.Equal(t, "Needs a person", statusUpdates["ctrl-1"])

	// 2. Card controls: bot ignored, stranger refused, operator steer & /stop executed.
	assert.Equal(t, []string{"Use Node 16"}, ctrl.steered)
	assert.Equal(t, []domain.BeadID{"ag-10"}, ctrl.stopped)
	assert.Contains(t, strings.Join(postedComments["task-work"], "\n"), "only allowlisted operators")

	// 3. New tasks: stranger refused, operator queued.
	assert.Equal(t, []string{"task-auth-new"}, ctrl.humanTasks)
	assert.Contains(t, strings.Join(postedComments["task-unauth-new"], "\n"), "only allowlisted operators")

	// 4. High/Critical closure: AIgency self-close bounced back to Needs a person; human close accepted.
	assert.Equal(t, "Needs a person", statusUpdates["task-self-closed"])
	assert.Equal(t, []domain.BeadID{"ag-21"}, ctrl.humanClosed)
	assert.NotContains(t, ctrl.humanClosed, domain.BeadID("ag-20"))
}

func TestBeadStatusToClickUp(t *testing.T) {
	t.Parallel()
	st := acfg.ClickUpStatuses{
		Found: "Found", Working: "Working", InReview: "In review",
		GoingLive: "Going live", Watching: "Watching", Done: "Done", NeedsPerson: "Needs a person",
	}
	assert.Equal(t, "Found", BeadStatusToClickUp(state.StatusOpen, st))
	assert.Equal(t, "Working", BeadStatusToClickUp(state.StatusChangesRequested, st))
	assert.Equal(t, "In review", BeadStatusToClickUp(state.StatusEscalated, st))
	assert.Equal(t, "Going live", BeadStatusToClickUp(state.StatusApplying, st))
	assert.Equal(t, "Watching", BeadStatusToClickUp(state.StatusWatching, st))
	assert.Equal(t, "Needs a person", BeadStatusToClickUp(state.StatusPrepared, st))
	assert.Equal(t, "Done", BeadStatusToClickUp(state.StatusClosed, st))
}
