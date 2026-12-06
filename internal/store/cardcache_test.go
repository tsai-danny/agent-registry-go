package store

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/tsai-danny/agent-registry-go/internal/domain"
)

func TestColdCacheRefreshesSync(t *testing.T) {
	var calls int32
	fetcher := func(ctx context.Context, endpoint string) (*a2a.AgentCard, error) {
		atomic.AddInt32(&calls, 1)
		return &a2a.AgentCard{Name: "card"}, nil
	}
	st := New(fetcher, StoreConfig{CardCacheTTL: time.Hour, StaleFailThreshold: 3})
	if _, err := st.Register(context.Background(), "a", []string{"http://x"}); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected 1 sync fetch on register, got %d", got)
	}
	snap, ok := st.CardSnapshot("a")
	if !ok || snap.Card == nil || snap.Missing {
		t.Fatalf("expected warm card after register: %+v", snap)
	}
}

func TestStaleCardTriggersAsyncRefresh(t *testing.T) {
	var calls int32
	fetcher := func(ctx context.Context, endpoint string) (*a2a.AgentCard, error) {
		atomic.AddInt32(&calls, 1)
		return &a2a.AgentCard{Name: "card"}, nil
	}
	st := New(fetcher, StoreConfig{CardCacheTTL: 10 * time.Millisecond, StaleFailThreshold: 3})
	ctx := context.Background()
	if _, err := st.Register(ctx, "a", []string{"http://x"}); err != nil {
		t.Fatal(err)
	}
	// Force the cached card to look stale.
	st.mu.Lock()
	st.agents["a"].LastRefreshedAt = time.Now().Add(-time.Hour)
	st.mu.Unlock()

	start := calls
	// ensureFreshCard should return immediately (stale card) and kick async.
	done := make(chan struct{})
	go func() {
		_, _ = st.ensureFreshCard(ctx, "a")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ensureFreshCard blocked on stale refresh")
	}
	// Async refresh should eventually fire.
	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt32(&calls) == start && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if atomic.LoadInt32(&calls) == start {
		t.Fatal("async refresh did not fire")
	}
}

func TestRefreshFailureMarksStale(t *testing.T) {
	fetcher := func(ctx context.Context, endpoint string) (*a2a.AgentCard, error) {
		return nil, context.DeadlineExceeded
	}
	st := New(fetcher, StoreConfig{CardCacheTTL: time.Hour, StaleFailThreshold: 2})
	ctx := context.Background()
	// Register with a failing fetcher: cold refresh fails but agent exists.
	if _, err := st.Register(ctx, "a", []string{"http://x"}); err != nil {
		t.Fatal(err)
	}
	// Drive failures up to threshold via sync refresh.
	_, _ = st.refreshSync(ctx, "a")
	_, _ = st.refreshSync(ctx, "a")
	st.mu.Lock()
	stale := st.agents["a"].Stale
	fails := st.agents["a"].RefreshFailCount
	st.mu.Unlock()
	if !stale || fails < 2 {
		t.Fatalf("expected stale after threshold: stale=%v fails=%d", stale, fails)
	}
}

func TestSingleFlightCoalesces(t *testing.T) {
	var calls int32
	fetcher := func(ctx context.Context, endpoint string) (*a2a.AgentCard, error) {
		atomic.AddInt32(&calls, 1)
		return &a2a.AgentCard{Name: "card"}, nil
	}
	st := New(fetcher, StoreConfig{CardCacheTTL: time.Hour, StaleFailThreshold: 3})
	ctx := context.Background()
	// Seed a stale card so refresh takes the async single-flight path.
	st.mu.Lock()
	st.agents["a"] = &domain.Agent{
		ID:              "a",
		Endpoints:       []string{"http://x"},
		Card:            &a2a.AgentCard{Name: "old"},
		LastRefreshedAt: time.Now().Add(-2 * time.Hour),
	}
	st.mu.Unlock()

	const n = 8
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			_, _ = st.ensureFreshCard(ctx, "a")
		}()
	}
	wg.Wait()

	// All concurrent callers coalesce onto a single background refresh. The
	// refresh runs asynchronously, so wait for it to land before asserting.
	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt32(&calls) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected single-flight (1 fetch), got %d", got)
	}
}
