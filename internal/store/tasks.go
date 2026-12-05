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

// UpdateTaskState applies a fresh A2A observation to the task.
func (s *Store) UpdateTaskState(id string, state a2a.TaskState, artifacts []*a2a.Artifact, msgs []*a2a.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[id]
	if !ok {
		return
	}
	t.State = state
	if artifacts != nil {
		t.Artifacts = artifacts
	}
	if msgs != nil {
		t.Messages = msgs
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

// NotifyWaiters is the wake mechanism for resource holds. It is a no-op here;
// the MCP layer polls tasks/get (source of truth) and uses push only as a hint.
// This hook exists so a future in-process notifier can be wired without
// changing the store API.
func (s *Store) NotifyWaiters(taskID string) {}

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
