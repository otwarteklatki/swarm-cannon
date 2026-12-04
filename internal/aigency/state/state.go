// Package state defines AIgency's extended bead states, canonical metadata
// keys, state transitions, and persistent daemon state (including pause state
// and 24-hour watch pause extensions).
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"slop-cannon/internal/beads"
	"slop-cannon/internal/domain"
)

// Extended bead statuses AIgency registers alongside swarm-cannon's D-07 states.
const (
	StatusOpen             = string(domain.BeadStateOpen)
	StatusInProgress       = string(domain.BeadStateInProgress)
	StatusInReview         = string(domain.BeadStateInReview)
	StatusChangesRequested = string(domain.BeadStateChangesRequested)
	StatusApproved         = string(domain.BeadStateApproved)
	StatusDelivering       = string(domain.BeadStateDelivering)
	StatusApplying         = "applying"
	StatusWatching         = "watching"
	StatusPrepared         = "prepared"
	StatusEscalated        = string(domain.BeadStateEscalated)
	StatusNeedsHuman       = string(domain.BeadStateNeedsHuman)
	StatusFailed           = string(domain.BeadStateFailed)
	StatusClosed           = string(domain.BeadStateClosed)
)

// Canonical AIgency metadata keys written on beads in the central .beads/ store.
const (
	MetaSystem        = "sc_system"
	MetaWorkKind      = "sc_work_kind"
	MetaClickUpID     = "sc_clickup_id"
	MetaFingerprint   = "sc_fingerprint"
	MetaSeverity      = "sc_severity"
	MetaSource        = "sc_source"
	MetaAutonomy      = "sc_autonomy"
	MetaWatchUntil    = "sc_watch_until"
	MetaBaseline      = "sc_baseline"
	MetaAirtableURL   = "sc_airtable_url"
	MetaAirtableID    = "sc_airtable_id"
	MetaRepo          = "sc_repo"
	MetaWatchParent   = "sc_watch_parent"
	MetaLiveAt        = "sc_live_at"
	MetaScriptPath    = "sc_script_path"
	MetaAppliedPath   = "sc_applied_path"
	MetaNotConfigured = "sc_not_configured"
)

// Severity levels matching ClickUp's Severity dropdown and the High & Critical security view.
const (
	SeverityCritical = "Critical"
	SeverityHigh     = "High"
	SeverityMedium   = "Medium"
	SeverityLow      = "Low"
	SeverityInfo     = "Info"
)

// IsHighOrCritical reports whether severity requires human closure under Q28 / ADR 0003.
func IsHighOrCritical(severity string) bool {
	return severity == SeverityCritical || severity == SeverityHigh
}

// CustomStatuses returns the full set of custom bd statuses AIgency registers:
// swarm-cannon's D-07 statuses plus applying, watching, and prepared.
func CustomStatuses() []beads.CustomStatus {
	out := beads.WorkflowCustomStatuses()
	out = append(out,
		beads.CustomStatus{Name: StatusApplying, Category: domain.CategoryWIP},
		beads.CustomStatus{Name: StatusWatching, Category: domain.CategoryWIP},
		beads.CustomStatus{Name: StatusPrepared, Category: domain.CategoryFrozen},
	)
	return out
}

// ErrInvalidTransition is returned when a bead status edge is not allowed.
var ErrInvalidTransition = errors.New("aigency state: invalid status transition")

var allowedTransitions = map[string]map[string]bool{
	StatusOpen: {
		StatusInProgress: true,
		StatusNeedsHuman: true,
		StatusFailed:     true,
		StatusClosed:     true, // declined human task / duplicate resolved
	},
	StatusInProgress: {
		StatusOpen:       true, // released
		StatusInReview:   true,
		StatusNeedsHuman: true,
		StatusFailed:     true,
	},
	StatusInReview: {
		StatusChangesRequested: true,
		StatusApproved:         true,
		StatusEscalated:        true,
		StatusNeedsHuman:       true,
		StatusFailed:           true,
	},
	StatusChangesRequested: {
		StatusInProgress: true,
		StatusEscalated:  true,
		StatusNeedsHuman: true,
		StatusFailed:     true,
	},
	StatusEscalated: {
		StatusInReview:   true,
		StatusApproved:   true,
		StatusNeedsHuman: true,
		StatusFailed:     true,
	},
	StatusApproved: {
		StatusDelivering: true,
		StatusPrepared:   true, // prepare_only or production_changes_enabled = false
		StatusNeedsHuman: true,
		StatusFailed:     true,
	},
	StatusDelivering: {
		StatusInProgress:       true, // merge conflict
		StatusChangesRequested: true, // check failed
		StatusApplying:         true, // server-change PR merged -> production apply
		StatusWatching:         true, // site PR merged -> 24h watch
		StatusPrepared:         true, // production_changes_enabled = false / prepare_only
		StatusNeedsHuman:       true,
		StatusFailed:           true,
	},
	StatusApplying: {
		StatusWatching:   true,
		StatusNeedsHuman: true,
		StatusFailed:     true,
	},
	StatusWatching: {
		StatusClosed:     true, // 24h clean on normal card
		StatusNeedsHuman: true, // High/Critical closure, couldnt_check, or unresolved regression
		StatusFailed:     true,
	},
	StatusPrepared: {
		StatusOpen:       true, // /retry
		StatusDelivering: true, // go-live enabled / retry delivery
		StatusApplying:   true, // go-live enabled / retry apply
		StatusWatching:   true, // person applied prepare_only change and started watch
		StatusNeedsHuman: true,
		StatusClosed:     true, // human closed after applying manually
	},
	StatusNeedsHuman: {
		StatusOpen:       true, // /retry
		StatusInProgress: true,
		StatusDelivering: true,
		StatusApplying:   true,
		StatusClosed:     true, // allowlisted human moved High/Critical to Done
	},
	StatusFailed: {
		StatusOpen:       true, // /retry
		StatusNeedsHuman: true,
	},
}

// ValidateTransition checks whether moving a bead from -> to is permitted.
func ValidateTransition(from, to string) error {
	if from == to {
		return nil
	}
	nexts, ok := allowedTransitions[from]
	if !ok || !nexts[to] {
		return fmt.Errorf("%w: %q -> %q", ErrInvalidTransition, from, to)
	}
	return nil
}

// DaemonSnapshot is the durable state persisted to <state-dir>/daemon-state.json.
type DaemonSnapshot struct {
	Paused            bool              `json:"paused"`
	PausedAt          time.Time         `json:"paused_at,omitempty"`
	PausedBy          string            `json:"paused_by,omitempty"`
	PauseReason       string            `json:"pause_reason,omitempty"`
	ControlTaskID     string            `json:"control_task_id,omitempty"`
	LastClickUpPollMS int64             `json:"last_clickup_poll_ms,omitempty"`
	LastDailyWalk     map[string]string `json:"last_daily_walk,omitempty"`
	LastScanAt        map[string]string `json:"last_scan_at,omitempty"`
}

// Store persists DaemonSnapshot atomically on disk. Safe for concurrent use.
type Store struct {
	path string
	mu   sync.Mutex
	snap DaemonSnapshot
}

// OpenStore loads an existing daemon-state.json from stateDir or initializes a fresh one.
func OpenStore(stateDir string) (*Store, error) {
	if err := os.MkdirAll(stateDir, 0o750); err != nil {
		return nil, fmt.Errorf("aigency state: creating %s: %w", stateDir, err)
	}
	s := &Store{
		path: filepath.Join(stateDir, "daemon-state.json"),
		snap: DaemonSnapshot{
			LastDailyWalk: map[string]string{},
			LastScanAt:    map[string]string{},
		},
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return nil, fmt.Errorf("aigency state: reading %s: %w", s.path, err)
	}
	if err := json.Unmarshal(data, &s.snap); err != nil {
		return nil, fmt.Errorf("aigency state: decoding %s: %w", s.path, err)
	}
	if s.snap.LastDailyWalk == nil {
		s.snap.LastDailyWalk = map[string]string{}
	}
	if s.snap.LastScanAt == nil {
		s.snap.LastScanAt = map[string]string{}
	}
	return s, nil
}

// Snapshot returns a deep copy of the current durable daemon state.
func (s *Store) Snapshot() DaemonSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := s.snap
	cp.LastDailyWalk = cloneMap(s.snap.LastDailyWalk)
	cp.LastScanAt = cloneMap(s.snap.LastScanAt)
	return cp
}

// Paused reports whether the daemon is currently paused.
func (s *Store) Paused() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snap.Paused
}

// Pause marks the daemon paused (idempotent if already paused) and persists to disk.
func (s *Store) Pause(now time.Time, by, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.snap.Paused {
		s.snap.Paused = true
		s.snap.PausedAt = now.UTC()
	}
	if by != "" {
		s.snap.PausedBy = by
	}
	if reason != "" {
		s.snap.PauseReason = reason
	}
	return s.saveLocked()
}

// Resume clears the paused flag and returns how long the daemon was paused so
// active 24-hour watches can extend their deadlines by that duration (ADR 0006).
func (s *Store) Resume(now time.Time) (time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.snap.Paused {
		return 0, nil
	}
	var pausedFor time.Duration
	if !s.snap.PausedAt.IsZero() && now.After(s.snap.PausedAt) {
		pausedFor = now.Sub(s.snap.PausedAt)
	}
	s.snap.Paused = false
	s.snap.PausedAt = time.Time{}
	s.snap.PausedBy = ""
	s.snap.PauseReason = ""
	if err := s.saveLocked(); err != nil {
		return 0, err
	}
	return pausedFor, nil
}

// SetControlTaskID saves the pinned ClickUp control task ID.
func (s *Store) SetControlTaskID(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snap.ControlTaskID = id
	return s.saveLocked()
}

// SetLastClickUpPollMS updates the incremental ClickUp poll watermark.
func (s *Store) SetLastClickUpPollMS(ms int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ms > s.snap.LastClickUpPollMS {
		s.snap.LastClickUpPollMS = ms
		return s.saveLocked()
	}
	return nil
}

// RecordDailyWalk marks systemID walked for UTC date day (YYYY-MM-DD).
func (s *Store) RecordDailyWalk(systemID, day string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snap.LastDailyWalk[systemID] = day
	return s.saveLocked()
}

// RecordScan marks the latest Watcher scan timestamp for systemID.
func (s *Store) RecordScan(systemID string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snap.LastScanAt[systemID] = at.UTC().Format(time.RFC3339)
	return s.saveLocked()
}

func (s *Store) saveLocked() error {
	data, err := json.MarshalIndent(s.snap, "", "  ")
	if err != nil {
		return fmt.Errorf("aigency state: encoding state: %w", err)
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".daemon-state-*.tmp")
	if err != nil {
		return fmt.Errorf("aigency state: creating temp file: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("aigency state: writing temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("aigency state: closing temp file: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("aigency state: renaming temp file: %w", err)
	}
	return nil
}

func cloneMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
