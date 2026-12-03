package clickup

import (
	"context"
	"fmt"
	"strings"
	"sync"

	acfg "slop-cannon/internal/aigency/config"
	"slop-cannon/internal/aigency/state"
	"slop-cannon/internal/domain"
)

// ControlTaskTitle is the pinned ClickUp card that exposes pause/resume controls (ADR 0003).
const ControlTaskTitle = "[AIgency Control] Service status"

// Controller handles validated operator commands from ClickUp.
type Controller interface {
	Pause(ctx context.Context, by, reason string) error
	Resume(ctx context.Context, by string) error
	HandleStop(ctx context.Context, beadID domain.BeadID, operator, reason string) error
	HandleRetry(ctx context.Context, beadID domain.BeadID, operator, note string) error
	HandleSteer(ctx context.Context, beadID domain.BeadID, operator, comment string) error
	HandleHumanClose(ctx context.Context, beadID domain.BeadID, operator string) error
	QueueHumanTask(ctx context.Context, task Task) error
	IsPaused() bool
}

// BeadStatusToClickUp maps an AIgency bead status onto one of the 7 ClickUp statuses (ADR 0003).
func BeadStatusToClickUp(beadStatus string, s acfg.ClickUpStatuses) string {
	switch beadStatus {
	case state.StatusOpen:
		return s.Found
	case state.StatusInProgress, state.StatusChangesRequested:
		return s.Working
	case state.StatusInReview, state.StatusApproved, state.StatusEscalated:
		return s.InReview
	case state.StatusDelivering, state.StatusApplying:
		return s.GoingLive
	case state.StatusWatching:
		return s.Watching
	case state.StatusClosed:
		return s.Done
	case state.StatusNeedsHuman, state.StatusFailed, state.StatusPrepared:
		return s.NeedsPerson
	default:
		return s.Found
	}
}

// Synchronizer keeps ClickUp and central beads in step, enforcing:
//  1. operator_user_ids allowlist on every board control (add, steer, /stop, /retry, pause/resume)
//  2. Ignoring AIgency's own user on comments and rejecting self-closure on High/Critical cards
//  3. Verifying ClickUp history actor is an allowlisted human before counting Done on High/Critical cards
type Synchronizer struct {
	client     *Client
	cfg        *acfg.Bundle
	store      *state.Store
	ctrl       Controller
	selfUserID int64
	schema     *ListSchema

	mu           sync.Mutex
	seenComments map[string]bool
	seenNewTasks map[string]bool
}

// NewSynchronizer constructs a ClickUp board Synchronizer.
func NewSynchronizer(client *Client, cfg *acfg.Bundle, store *state.Store, ctrl Controller) *Synchronizer {
	return &Synchronizer{
		client:       client,
		cfg:          cfg,
		store:        store,
		ctrl:         ctrl,
		seenComments: map[string]bool{},
		seenNewTasks: map[string]bool{},
	}
}

// Init discovers AIgency's ClickUp user ID and validates all 7 required statuses
// and 6 custom fields on the configured List.
func (s *Synchronizer) Init(ctx context.Context) error {
	if strings.TrimSpace(s.cfg.Root.ClickUp.ListID) == "" {
		return fmt.Errorf("clickup: list_id is empty in aigency.toml")
	}
	me, err := s.client.Self(ctx)
	if err != nil {
		return fmt.Errorf("clickup: fetching self user: %w", err)
	}
	s.selfUserID = me.ID

	schema, err := s.client.DiscoverList(ctx, s.cfg.Root.ClickUp.ListID)
	if err != nil {
		return fmt.Errorf("clickup: discovering list %s: %w", s.cfg.Root.ClickUp.ListID, err)
	}
	st := s.cfg.Root.ClickUp.Statuses
	for _, req := range []string{st.Found, st.Working, st.InReview, st.GoingLive, st.Watching, st.Done, st.NeedsPerson} {
		if _, ok := schema.Statuses[strings.ToLower(req)]; !ok {
			return fmt.Errorf("clickup: list %s is missing required status %q", s.cfg.Root.ClickUp.ListID, req)
		}
	}
	fl := s.cfg.Root.ClickUp.Fields
	for _, req := range []string{fl.System, fl.Source, fl.Severity, fl.PR, fl.LiveLog, fl.BeadID} {
		if _, ok := schema.Fields[strings.ToLower(req)]; !ok {
			return fmt.Errorf("clickup: list %s is missing required custom field %q", s.cfg.Root.ClickUp.ListID, req)
		}
	}
	s.schema = schema
	return nil
}

// EnsureControlTask finds or creates the pinned "[AIgency Control] Service status" card.
func (s *Synchronizer) EnsureControlTask(ctx context.Context) (string, error) {
	if id := s.store.Snapshot().ControlTaskID; id != "" {
		return id, nil
	}
	tasks, err := s.client.PollTasks(ctx, s.cfg.Root.ClickUp.ListID, 0)
	if err != nil {
		return "", err
	}
	for _, t := range tasks {
		if strings.EqualFold(strings.TrimSpace(t.Name), ControlTaskTitle) {
			_ = s.store.SetControlTaskID(t.ID)
			return t.ID, nil
		}
	}
	status := s.cfg.Root.ClickUp.Statuses.Working
	if s.ctrl != nil && s.ctrl.IsPaused() {
		status = s.cfg.Root.ClickUp.Statuses.NeedsPerson
	}
	desc := "Pinned AIgency control card.\n\n- Comment `/pause` (or move to `Needs a person`) to pause all agent firings, Watcher scans, auto-merges, and production applies.\n- Comment `/resume` (or move to `Working`) to resume.\n- Only allowlisted operators may control AIgency.\n"
	created, err := s.client.CreateTask(ctx, s.cfg.Root.ClickUp.ListID, ControlTaskTitle, desc, status)
	if err != nil {
		return "", err
	}
	_ = s.store.SetControlTaskID(created.ID)
	return created.ID, nil
}

// SyncOnce polls ClickUp for updated tasks since the last watermark and applies
// operator controls, human-added task intake, and High/Critical closure checks.
func (s *Synchronizer) SyncOnce(ctx context.Context) error {
	if s.schema == nil {
		if err := s.Init(ctx); err != nil {
			return err
		}
	}
	controlID, err := s.EnsureControlTask(ctx)
	if err != nil {
		return err
	}
	watermark := s.store.Snapshot().LastClickUpPollMS
	tasks, err := s.client.PollTasks(ctx, s.cfg.Root.ClickUp.ListID, watermark)
	if err != nil {
		return err
	}

	var maxUpdated int64
	for _, t := range tasks {
		if u := t.UpdatedMS(); u > maxUpdated {
			maxUpdated = u
		}
		if t.ID == controlID || strings.EqualFold(strings.TrimSpace(t.Name), ControlTaskTitle) {
			if err := s.handleControlTask(ctx, t); err != nil {
				return err
			}
			continue
		}
		if err := s.handleCardTask(ctx, t); err != nil {
			return err
		}
	}
	if maxUpdated > watermark {
		_ = s.store.SetLastClickUpPollMS(maxUpdated)
	}
	return nil
}

func (s *Synchronizer) handleControlTask(ctx context.Context, t Task) error {
	comments, err := s.client.ListComments(ctx, t.ID)
	if err != nil {
		return err
	}
	for _, cm := range comments {
		if s.markSeenComment(cm.ID) {
			continue
		}
		if cm.User.ID == s.selfUserID {
			continue
		}
		cmd := strings.ToLower(strings.TrimSpace(cm.CommentText))
		if !strings.HasPrefix(cmd, "/pause") && !strings.HasPrefix(cmd, "/resume") {
			continue
		}
		if !s.cfg.Root.IsOperator(cm.User.ID) {
			_ = s.client.PostTextComment(ctx, t.ID, s.unauthorizedMessage())
			continue
		}
		actor := operatorLabel(cm.User)
		if strings.HasPrefix(cmd, "/pause") {
			reason := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(cm.CommentText), "/pause"))
			if err := s.ctrl.Pause(ctx, actor, reason); err != nil {
				return err
			}
			_ = s.client.UpdateTaskStatus(ctx, t.ID, s.cfg.Root.ClickUp.Statuses.NeedsPerson)
			_ = s.client.PostTextComment(ctx, t.ID, fmt.Sprintf("AIgency paused by %s. All agent firings, Watcher scans, auto-merges, and production applies are halted; board sync continues.", actor))
		} else {
			if err := s.ctrl.Resume(ctx, actor); err != nil {
				return err
			}
			_ = s.client.UpdateTaskStatus(ctx, t.ID, s.cfg.Root.ClickUp.Statuses.Working)
			_ = s.client.PostTextComment(ctx, t.ID, fmt.Sprintf("AIgency resumed by %s.", actor))
		}
	}
	return nil
}

func (s *Synchronizer) handleCardTask(ctx context.Context, t Task) error {
	fl := s.cfg.Root.ClickUp.Fields
	st := s.cfg.Root.ClickUp.Statuses
	beadID := domain.BeadID(strings.TrimSpace(t.FieldString(fl.BeadID)))

	// 1. New task without a Bead ID -> human task intake (only from allowlisted operators).
	if beadID == "" {
		if t.Creator.ID == s.selfUserID || s.markSeenNewTask(t.ID) {
			return nil
		}
		if !s.cfg.Root.IsOperator(t.Creator.ID) {
			return s.client.PostTextComment(ctx, t.ID, s.unauthorizedMessage())
		}
		return s.ctrl.QueueHumanTask(ctx, t)
	}

	// 2. High/Critical closure verification (ADR 0003 / Q28).
	severity := strings.TrimSpace(t.FieldString(fl.Severity))
	if strings.EqualFold(t.Status.Status, st.Done) && state.IsHighOrCritical(severity) {
		actorID, err := s.client.StatusChangeActor(ctx, t.ID)
		if err != nil || actorID == 0 || actorID == s.selfUserID || !s.cfg.Root.IsOperator(actorID) {
			// Bounce back to Needs a person: only an allowlisted human may close High/Critical findings!
			_ = s.client.UpdateTaskStatus(ctx, t.ID, st.NeedsPerson)
			_ = s.client.PostTextComment(ctx, t.ID,
				fmt.Sprintf("Moved back to `%s`: **%s** findings count as Done only when moved by an allowlisted human operator (and closed in Rahela's security register).", st.NeedsPerson, severity))
			return nil
		}
		if err := s.ctrl.HandleHumanClose(ctx, beadID, fmt.Sprintf("clickup:%d", actorID)); err != nil {
			return err
		}
	}

	// 3. Comments: /stop, /retry, and steering (only from allowlisted operators; ignore self).
	comments, err := s.client.ListComments(ctx, t.ID)
	if err != nil {
		return err
	}
	for _, cm := range comments {
		if s.markSeenComment(cm.ID) {
			continue
		}
		if cm.User.ID == s.selfUserID {
			continue
		}
		text := strings.TrimSpace(cm.CommentText)
		if text == "" {
			continue
		}
		if !s.cfg.Root.IsOperator(cm.User.ID) {
			_ = s.client.PostTextComment(ctx, t.ID, s.unauthorizedMessage())
			continue
		}
		actor := operatorLabel(cm.User)
		lower := strings.ToLower(text)
		switch {
		case strings.HasPrefix(lower, "/stop"):
			reason := strings.TrimSpace(text[len("/stop"):])
			if err := s.ctrl.HandleStop(ctx, beadID, actor, reason); err != nil {
				return err
			}
			_ = s.client.UpdateTaskStatus(ctx, t.ID, st.NeedsPerson)
		case strings.HasPrefix(lower, "/retry"):
			note := strings.TrimSpace(text[len("/retry"):])
			if err := s.ctrl.HandleRetry(ctx, beadID, actor, note); err != nil {
				return err
			}
		default:
			if err := s.ctrl.HandleSteer(ctx, beadID, actor, text); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Synchronizer) markSeenComment(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seenComments[id] {
		return true
	}
	s.seenComments[id] = true
	return false
}

func (s *Synchronizer) markSeenNewTask(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seenNewTasks[id] {
		return true
	}
	s.seenNewTasks[id] = true
	return false
}

func (s *Synchronizer) unauthorizedMessage() string {
	return "AIgency did not act on this control: only allowlisted operators configured in `aigency.toml` (`operator_user_ids`) can add tasks, steer, stop, retry, pause, or resume AIgency."
}

func operatorLabel(u User) string {
	if strings.TrimSpace(u.Username) != "" {
		return fmt.Sprintf("%s (%d)", u.Username, u.ID)
	}
	return fmt.Sprintf("user:%d", u.ID)
}
