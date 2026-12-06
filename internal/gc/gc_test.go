package gc

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/tsai-danny/agent-registry-go/internal/domain"
	"github.com/tsai-danny/agent-registry-go/internal/store"
)

func TestSweepExpiresIdleTask(t *testing.T) {
	st := store.New(nil, store.StoreConfig{CardCacheTTL: time.Hour, StaleFailThreshold: 3})
	// Create a task then backdate its activity beyond idle timeout.
	st.CreateTask(&domain.Task{ID: "t", State: a2a.TaskStateWorking})
	st.BackdateTaskActivity("t", 2*time.Hour, time.Hour)

	var cancelled int32
	r := New(st, func(ctx context.Context, tk *domain.Task) {
		atomic.AddInt32(&cancelled, 1)
	}, 3*time.Hour, 30*time.Minute, time.Minute, 10*time.Minute)
	r.sweep(context.Background())

	if atomic.LoadInt32(&cancelled) != 1 {
		t.Fatalf("expected 1 cancel, got %d", cancelled)
	}
	if _, ok := st.GetTask("t"); ok {
		t.Fatal("task should be GC'd")
	}
}

// Terminal tasks must be reclaimed once past terminal_retention, otherwise the
// task, its subscription and its waiter leak forever (PRD §4.6).
func TestSweepReclaimsTerminalPastRetention(t *testing.T) {
	st := store.New(nil, store.StoreConfig{CardCacheTTL: time.Hour, StaleFailThreshold: 3})
	st.CreateTask(&domain.Task{ID: "t", State: a2a.TaskStateCompleted})
	st.SetSubscription(&domain.Subscription{TaskID: "t", PushToken: "x"})
	st.BackdateTaskActivity("t", time.Hour, 4*time.Hour)

	var cancelled int32
	r := New(st, func(ctx context.Context, tk *domain.Task) {
		atomic.AddInt32(&cancelled, 1)
	}, 3*time.Hour, 30*time.Minute, time.Minute, 10*time.Minute)
	r.sweep(context.Background())

	if cancelled != 0 {
		t.Fatal("terminal task must not be cancelled")
	}
	if _, ok := st.GetTask("t"); ok {
		t.Fatal("terminal task past retention should be reclaimed")
	}
	if _, ok := st.GetSubscription("t"); ok {
		t.Fatal("subscription should be reclaimed with the task")
	}
}

// Within the retention window a terminal task stays readable.
func TestSweepKeepsTerminalWithinRetention(t *testing.T) {
	st := store.New(nil, store.StoreConfig{CardCacheTTL: time.Hour, StaleFailThreshold: 3})
	st.CreateTask(&domain.Task{ID: "t", State: a2a.TaskStateCompleted})
	st.BackdateTaskActivity("t", time.Minute, 4*time.Hour)

	r := New(st, nil, 3*time.Hour, 30*time.Minute, time.Minute, 10*time.Minute)
	r.sweep(context.Background())

	if _, ok := st.GetTask("t"); !ok {
		t.Fatal("terminal task within retention should remain readable")
	}
}

func TestSweepSkipsFresh(t *testing.T) {
	st := store.New(nil, store.StoreConfig{CardCacheTTL: time.Hour, StaleFailThreshold: 3})
	st.CreateTask(&domain.Task{ID: "t", State: a2a.TaskStateWorking})

	var cancelled int32
	r := New(st, func(ctx context.Context, tk *domain.Task) {
		atomic.AddInt32(&cancelled, 1)
	}, 3*time.Hour, 30*time.Minute, time.Minute, 10*time.Minute)
	r.sweep(context.Background())

	if cancelled != 0 {
		t.Fatal("fresh task should not be cancelled")
	}
	if _, ok := st.GetTask("t"); !ok {
		t.Fatal("fresh task should remain")
	}
}
