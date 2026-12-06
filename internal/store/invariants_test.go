package store

import (
	"context"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/tsai-danny/agent-registry-go/internal/domain"
)

// Invariant: every store map is emptied when its resource is terminated.
// Covers the "map only grows" class of leaks (waiters, rrCounters, subs).
func TestResourceTerminationEmptiesMaps(t *testing.T) {
	st := New(func(ctx context.Context, e string) (*a2a.AgentCard, error) {
		return &a2a.AgentCard{Name: "c"}, nil
	}, StoreConfig{CardCacheTTL: time.Hour, StaleFailThreshold: 3})

	// Agent lifecycle: register → RR cursor exists → delete → cursor gone.
	if _, err := st.Register(context.Background(), "a1", []string{"http://x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PickEndpoint("a1"); err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	if _, ok := st.rrCounters["a1"]; !ok {
		st.mu.Unlock()
		t.Fatal("expected rr counter after pick")
	}
	st.mu.Unlock()
	if err := st.Delete("a1"); err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	if _, ok := st.rrCounters["a1"]; ok {
		st.mu.Unlock()
		t.Fatal("rr counter leaked after agent delete")
	}
	st.mu.Unlock()

	// Task lifecycle: create → waiter + subscription exist → delete → gone.
	st.CreateTask(&domain.Task{ID: "t1", AgentID: "a1", State: a2a.TaskStateWorking})
	st.SetSubscription(&domain.Subscription{TaskID: "t1"})
	st.RegisterWaiter("t1")
	st.mu.Lock()
	if len(st.waiters) != 1 || len(st.subs) != 1 || len(st.tasks) != 1 {
		st.mu.Unlock()
		t.Fatal("expected task, waiter, and subscription registered")
	}
	st.mu.Unlock()
	st.DeleteTask("t1")
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.tasks) != 0 || len(st.waiters) != 0 || len(st.subs) != 0 {
		t.Fatalf("leak after DeleteTask: tasks=%d waiters=%d subs=%d",
			len(st.tasks), len(st.waiters), len(st.subs))
	}
}

// Invariant: CheckEndpoint distinguishes the three states so error
// classification is never ambiguous (PRD §3.3, §6.3).
func TestCheckEndpointThreeStates(t *testing.T) {
	st := New(func(ctx context.Context, e string) (*a2a.AgentCard, error) {
		return &a2a.AgentCard{Name: "c"}, nil
	}, StoreConfig{CardCacheTTL: time.Hour, StaleFailThreshold: 3})
	if _, err := st.Register(context.Background(), "a1", []string{"http://x", "http://y"}); err != nil {
		t.Fatal(err)
	}
	if got := st.CheckEndpoint("a1", "http://x"); got != EndpointOK {
		t.Fatalf("expected EndpointOK, got %v", got)
	}
	if _, err := st.Update(context.Background(), "a1", []string{"http://y"}); err != nil {
		t.Fatal(err)
	}
	if got := st.CheckEndpoint("a1", "http://x"); got != EndpointRemoved {
		t.Fatalf("expected EndpointRemoved, got %v", got)
	}
	if err := st.Delete("a1"); err != nil {
		t.Fatal(err)
	}
	if got := st.CheckEndpoint("a1", "http://y"); got != AgentGone {
		t.Fatalf("expected AgentGone, got %v", got)
	}
	if got := st.CheckEndpoint("missing", "http://y"); got != AgentGone {
		t.Fatalf("expected AgentGone for unknown agent, got %v", got)
	}
}

// Invariant: StatusUpdatedAt tracks the upstream timestamp and is not moved
// forward by registry activity (PRD §5.2, §5.5).
func TestStatusUpdatedAtIndependentOfActivity(t *testing.T) {
	st := New(nil, StoreConfig{CardCacheTTL: time.Hour, StaleFailThreshold: 3})
	upstream := time.Now().Add(-time.Minute)
	st.CreateTask(&domain.Task{ID: "t1", AgentID: "a1", State: a2a.TaskStateWorking})
	st.UpdateTaskState("t1", TaskObservation{State: a2a.TaskStateCompleted, StatusUpdatedAt: upstream})

	tk, ok := st.PeekTask("t1")
	if !ok {
		t.Fatal("task missing")
	}
	if !tk.StatusUpdatedAt.Equal(upstream) {
		t.Fatalf("expected status updated %v, got %v", upstream, tk.StatusUpdatedAt)
	}
	// A read updates LastActivityAt but must not touch StatusUpdatedAt.
	st.GetTask("t1")
	tk, _ = st.PeekTask("t1")
	if !tk.StatusUpdatedAt.Equal(upstream) {
		t.Fatal("read moved StatusUpdatedAt forward")
	}
	if !tk.LastActivityAt.After(upstream) {
		t.Fatal("expected LastActivityAt to advance on read")
	}
}
