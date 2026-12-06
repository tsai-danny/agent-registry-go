package store

import (
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/tsai-danny/agent-registry-go/internal/domain"
)

func TestCreateAndGetTaskUpdatesActivity(t *testing.T) {
	st := New(fixedFetcher(nil, nil), StoreConfig{CardCacheTTL: time.Minute, StaleFailThreshold: 3})
	task := &domain.Task{ID: "t1", AgentID: "a", BoundEndpoint: "http://x", State: a2a.TaskStateWorking}
	st.CreateTask(task)

	got, ok := st.GetTask("t1")
	if !ok {
		t.Fatal("task not found")
	}
	if got.State != a2a.TaskStateWorking {
		t.Fatalf("state: %s", got.State)
	}
	if got.LastActivityAt.IsZero() {
		t.Fatal("activity not set")
	}
}

func TestUpdateTaskState(t *testing.T) {
	st := New(fixedFetcher(nil, nil), StoreConfig{CardCacheTTL: time.Minute, StaleFailThreshold: 3})
	st.CreateTask(&domain.Task{ID: "t", State: a2a.TaskStateSubmitted})
	st.UpdateTaskState("t", TaskObservation{State: a2a.TaskStateCompleted})
	got, _ := st.PeekTask("t")
	if got.State != a2a.TaskStateCompleted {
		t.Fatalf("state: %s", got.State)
	}
}

func TestExpiredLifetime(t *testing.T) {
	now := time.Now()
	tk := &domain.Task{
		CreatedAt:      now.Add(-4 * time.Hour),
		LastActivityAt: now,
	}
	if !Expired(tk, now, 3*time.Hour, 30*time.Minute) {
		t.Fatal("expected expired by lifetime")
	}
}

func TestExpiredIdle(t *testing.T) {
	now := time.Now()
	tk := &domain.Task{
		CreatedAt:      now.Add(-time.Hour),
		LastActivityAt: now.Add(-31 * time.Minute),
	}
	if !Expired(tk, now, 3*time.Hour, 30*time.Minute) {
		t.Fatal("expected expired by idle")
	}
}

func TestNotExpired(t *testing.T) {
	now := time.Now()
	tk := &domain.Task{
		CreatedAt:      now.Add(-time.Hour),
		LastActivityAt: now.Add(-time.Minute),
	}
	if Expired(tk, now, 3*time.Hour, 30*time.Minute) {
		t.Fatal("did not expect expired")
	}
}

func TestMarkExpired(t *testing.T) {
	st := New(fixedFetcher(nil, nil), StoreConfig{CardCacheTTL: time.Minute, StaleFailThreshold: 3})
	st.CreateTask(&domain.Task{ID: "t"})
	st.MarkExpired("t")
	tk, _ := st.PeekTask("t")
	if !tk.Expired {
		t.Fatal("expected task marked expired")
	}
}

func TestDeleteTaskRemovesSubscription(t *testing.T) {
	st := New(fixedFetcher(nil, nil), StoreConfig{CardCacheTTL: time.Minute, StaleFailThreshold: 3})
	st.CreateTask(&domain.Task{ID: "t"})
	st.SetSubscription(&domain.Subscription{TaskID: "t", CallbackURL: "http://cb"})
	st.DeleteTask("t")
	if _, ok := st.GetTask("t"); ok {
		t.Fatal("task should be gone")
	}
	if _, ok := st.GetSubscription("t"); ok {
		t.Fatal("subscription should be gone")
	}
}
