package store

import (
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/tsai-danny/agent-registry-go/internal/domain"
)

// CreateTask records a new task bound to endpoint.
func (s *Store) CreateTask(t *domain.Task) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if t.CreatedAt.IsZero() {
		t.CreatedAt = now
	}
	t.LastActivityAt = now
	s.tasks[t.ID] = t
	s.waiters[t.ID] = &waiter{ch: make(chan struct{})}
}

// waiter is one in-flight resource read's notify slot. The channel identifies
// the owner so a hold can only clear its own slot (PRD §5.2).
type waiter struct {
	ch chan struct{}
}

// Notify wakes all goroutines holding on a resource read for this task
// (push callback or a state change). It is an in-process hint only; polling
// tasks/get remains the source of truth (PRD §5.2, §5.4).
func (s *Store) Notify(taskID string) {
	s.mu.Lock()
	w, ok := s.waiters[taskID]
	if ok {
		delete(s.waiters, taskID)
		close(w.ch)
	}
	s.mu.Unlock()
}

// RegisterWaiter creates a notify channel for a task and returns it. If a
// waiter already exists it is closed first so no hold is left waiting forever.
func (s *Store) RegisterWaiter(taskID string) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.waiters[taskID]; ok {
		close(old.ch)
	}
	w := &waiter{ch: make(chan struct{})}
	s.waiters[taskID] = w
	return w.ch
}

// ClearWaiter removes the notify channel for a task (on hold exit). It only
// clears the slot when ch is still the registered one, so a hold that lost its
// slot to a newer hold cannot steal it back.
func (s *Store) ClearWaiter(taskID string, ch <-chan struct{}) {
	s.mu.Lock()
	if w, ok := s.waiters[taskID]; ok && w.ch == ch {
		delete(s.waiters, taskID)
	}
	s.mu.Unlock()
}

// GetTask returns the task and updates last activity (read/input/cancel).
func (s *Store) GetTask(id string) (*domain.Task, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[id]
	if !ok {
		return nil, false
	}
	t.LastActivityAt = time.Now()
	cp := *t
	return &cp, true
}

// PeekTask returns the task without touching activity (for GC checks).
func (s *Store) PeekTask(id string) (*domain.Task, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[id]
	if !ok {
		return nil, false
	}
	cp := *t
	return &cp, true
}

// TaskObservation is a fresh A2A observation of a task. It is the single
// input shape for state mutation: all writes to State/Artifacts/Messages/
// StatusUpdatedAt go through UpdateTaskState(TaskObservation{...}), so the
// time semantics (PRD §5.2, §5.5) cannot drift per call site.
type TaskObservation struct {
	State     a2a.TaskState
	Artifacts []*a2a.Artifact
	Messages  []*a2a.Message
	// StatusUpdatedAt is the A2A status timestamp (zero when the server
	// omits it). It backs the envelope's updated_at and is kept separate
	// from LastActivityAt so registry reads never move it forward.
	StatusUpdatedAt time.Time
}

// UpdateTaskState applies a fresh A2A observation to the task.
func (s *Store) UpdateTaskState(id string, obs TaskObservation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[id]
	if !ok {
		return
	}
	t.State = obs.State
	if obs.Artifacts != nil {
		t.Artifacts = obs.Artifacts
	}
	if obs.Messages != nil {
		t.Messages = obs.Messages
	}
	if !obs.StatusUpdatedAt.IsZero() {
		t.StatusUpdatedAt = obs.StatusUpdatedAt
	}
	t.LastActivityAt = time.Now()
}

// MarkExpired flags a task as expired (GC by lifetime/idle, PRD §4.6).
func (s *Store) MarkExpired(id string) {
	s.mu.Lock()
	if t, ok := s.tasks[id]; ok {
		t.Expired = true
	}
	s.mu.Unlock()
}

// DeleteTask removes a task (after GC or expiry).
func (s *Store) DeleteTask(id string) {
	s.mu.Lock()
	delete(s.tasks, id)
	delete(s.subs, id)
	if w, ok := s.waiters[id]; ok {
		close(w.ch)
		delete(s.waiters, id)
	}
	s.mu.Unlock()
}

// Tasks returns a snapshot of all tasks for GC scanning.
func (s *Store) Tasks() []*domain.Task {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*domain.Task, 0, len(s.tasks))
	for _, t := range s.tasks {
		cp := *t
		out = append(out, &cp)
	}
	return out
}

// SetSubscription records a push callback subscription for a task.
func (s *Store) SetSubscription(sub *domain.Subscription) {
	s.mu.Lock()
	s.subs[sub.TaskID] = sub
	s.mu.Unlock()
}

// GetSubscription returns the subscription for a task.
func (s *Store) GetSubscription(taskID string) (*domain.Subscription, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub, ok := s.subs[taskID]
	if !ok {
		return nil, false
	}
	cp := *sub
	return &cp, true
}

// Expired reports whether a task has exceeded its lifetime or idle threshold.
func Expired(t *domain.Task, now time.Time, maxLifetime, idleTimeout time.Duration) bool {
	if !t.CreatedAt.IsZero() && now.Sub(t.CreatedAt) > maxLifetime {
		return true
	}
	if !t.LastActivityAt.IsZero() && now.Sub(t.LastActivityAt) > idleTimeout {
		return true
	}
	return false
}
