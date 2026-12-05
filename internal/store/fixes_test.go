package store

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/tsai-danny/agent-registry-go/internal/domain"
)

func TestRegisterInvalidIDErrorCode(t *testing.T) {
	st := New(fixedFetcher(&a2a.AgentCard{Name: "x"}, nil), StoreConfig{CardCacheTTL: time.Minute, StaleFailThreshold: 3})
	_, err := st.Register(context.Background(), "bad id", []string{"http://x"})
	re, ok := err.(*domain.RegistryError)
	if !ok || re.Code != domain.CodeInvalidAgentID {
		t.Fatalf("expected invalid_agent_id, got %v", err)
	}
}

func TestEnsureFreshCardRefreshesWhenStale(t *testing.T) {
	var calls int32
	fetcher := func(ctx context.Context, endpoint string) (*a2a.AgentCard, error) {
		atomic.AddInt32(&calls, 1)
		return &a2a.AgentCard{Name: "fresh"}, nil
	}
	st := New(fetcher, StoreConfig{CardCacheTTL: 10 * time.Millisecond, StaleFailThreshold: 3})
	ctx := context.Background()
	if _, err := st.Register(ctx, "a", []string{"http://x"}); err != nil {
		t.Fatal(err)
	}
	start := atomic.LoadInt32(&calls)
	// Backdate the card so it is stale.
	st.mu.Lock()
	st.agents["a"].LastRefreshedAt = time.Now().Add(-time.Hour)
	st.mu.Unlock()

	if _, err := st.EnsureFreshCard(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	// The async refresh fires; poll until it completes.
	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt32(&calls) == start && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if atomic.LoadInt32(&calls) == start {
		t.Fatal("EnsureFreshCard did not trigger a refresh for a stale card")
	}
}

func TestAlreadyExistsIncludesDetails(t *testing.T) {
	st := New(fixedFetcher(&a2a.AgentCard{Name: "x"}, nil), StoreConfig{CardCacheTTL: time.Hour, StaleFailThreshold: 3})
	ctx := context.Background()
	if _, err := st.Register(ctx, "agent-1", []string{"http://a", "http://b"}); err != nil {
		t.Fatal(err)
	}
	_, err := st.Register(ctx, "agent-1", []string{"http://c"})
	re, ok := err.(*domain.RegistryError)
	if !ok || re.Code != domain.CodeAlreadyExists {
		t.Fatalf("expected already_exists, got %v", err)
	}
	// Message should mention the existing endpoint count (PRD §3.2).
	if !contains(re.Message, "2 endpoint") {
		t.Fatalf("expected endpoint count in message, got %q", re.Message)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
