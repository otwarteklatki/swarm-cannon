// Package daemon runs AIgency as one continuous always-on service covering
// all onboarded systems over a single central .beads/ tracker (ADR 0001).
package daemon

import (
	"sort"
	"sync"

	acfg "slop-cannon/internal/aigency/config"
	"slop-cannon/internal/domain"
)

// WorkKind determines global scheduling priority across the shared ammo pool (ADR 0001).
type WorkKind int

// WorkKind values in global scheduling priority order (lowest number runs first).
const (
	WorkArbitrate       WorkKind = iota // Highest: unblock disputed cards
	WorkApply                           // Post-merge production apply
	WorkReview                          // Independent tester review
	WorkSiteWalkStaging                 // Staging browser verification during review
	WorkEngineer                        // Engineer code or staging server work
	WorkWatchScan                       // 15-minute read-only Watcher scan
	WorkSiteWalkProd                    // Post-deploy & daily production Site walk
)

func (k WorkKind) String() string {
	switch k {
	case WorkArbitrate:
		return "arbitrate"
	case WorkApply:
		return "apply"
	case WorkReview:
		return "review"
	case WorkSiteWalkStaging:
		return "site_walk_staging"
	case WorkEngineer:
		return "engineer"
	case WorkWatchScan:
		return "watch_scan"
	case WorkSiteWalkProd:
		return "site_walk_prod"
	default:
		return "unknown"
	}
}

// Job is one unit of agent work competing for the global ammo pool.
type Job struct {
	ID         string
	Kind       WorkKind
	SystemID   string
	SystemKind acfg.SystemKind
	BeadID     domain.BeadID
	Priority   int // Secondary priority within the same WorkKind (lower is more urgent).
}

// serializesServerChange reports whether this job holds the per-system server
// lock (ADR 0001: at most 1 active server change per wordpress/vm system).
func (j Job) serializesServerChange() bool {
	if j.SystemKind != acfg.KindWordPress && j.SystemKind != acfg.KindVM {
		return false
	}
	switch j.Kind {
	case WorkEngineer, WorkReview, WorkSiteWalkStaging, WorkApply:
		return true
	default:
		return false
	}
}

// Scheduler coordinates AIgency's global ammo pool, priority ordering,
// per-system server-change serialization, and pause-everything gating.
type Scheduler struct {
	ammo   int
	paused func() bool

	mu              sync.Mutex
	queue           []Job
	queuedIDs       map[string]bool
	active          map[string]Job
	activeServerSys map[string]string // systemID -> active job ID
}

// NewScheduler creates a priority Scheduler bounded by ammo concurrent slots.
func NewScheduler(ammo int, paused func() bool) *Scheduler {
	if ammo <= 0 {
		ammo = 1
	}
	return &Scheduler{
		ammo:            ammo,
		paused:          paused,
		queuedIDs:       map[string]bool{},
		active:          map[string]Job{},
		activeServerSys: map[string]string{},
	}
}

// Enqueue adds j if no job with the same ID is already queued or active.
func (s *Scheduler) Enqueue(j Job) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.queuedIDs[j.ID] {
		return false
	}
	if _, running := s.active[j.ID]; running {
		return false
	}
	s.queuedIDs[j.ID] = true
	s.queue = append(s.queue, j)
	s.sortLocked()
	return true
}

// Next pops the highest-priority eligible job if ammo is available, the daemon
// is not paused (ADR 0001: pause halts every agent firing including Watcher),
// and the job does not collide with an active server change on the same system.
func (s *Scheduler) Next() (Job, bool) {
	if s.paused != nil && s.paused() {
		return Job{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.active) >= s.ammo {
		return Job{}, false
	}
	for i, j := range s.queue {
		if j.serializesServerChange() {
			if _, busy := s.activeServerSys[j.SystemID]; busy {
				continue
			}
		}
		// Remove index i from queue and mark active.
		s.queue = append(s.queue[:i], s.queue[i+1:]...)
		delete(s.queuedIDs, j.ID)
		s.active[j.ID] = j
		if j.serializesServerChange() {
			s.activeServerSys[j.SystemID] = j.ID
		}
		return j, true
	}
	return Job{}, false
}

// Complete releases the ammo slot and any per-system server lock held by jobID.
func (s *Scheduler) Complete(jobID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.active[jobID]
	if !ok {
		return
	}
	delete(s.active, jobID)
	if j.serializesServerChange() && s.activeServerSys[j.SystemID] == jobID {
		delete(s.activeServerSys, j.SystemID)
	}
}

// CancelBead drops any queued jobs belonging to beadID.
func (s *Scheduler) CancelBead(beadID domain.BeadID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.queue[:0]
	removed := 0
	for _, j := range s.queue {
		if j.BeadID == beadID {
			delete(s.queuedIDs, j.ID)
			removed++
			continue
		}
		kept = append(kept, j)
	}
	s.queue = kept
	return removed
}

// Stats returns counts of active and queued jobs.
func (s *Scheduler) Stats() (active int, queued int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.active), len(s.queue)
}

func (s *Scheduler) sortLocked() {
	sort.SliceStable(s.queue, func(i, j int) bool {
		if s.queue[i].Kind != s.queue[j].Kind {
			return s.queue[i].Kind < s.queue[j].Kind
		}
		return s.queue[i].Priority < s.queue[j].Priority
	})
}
