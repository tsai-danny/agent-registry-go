package store

import (
	"context"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

func fixedFetcher(card *a2a.AgentCard, err error) CardFetcher {
	return func(ctx context.Context, endpoint string) (*a2a.AgentCard, error) {
		return card, err
	}
}

func TestRegisterRejectsInvalidID(t *testing.T) {
	st := New(fixedFetcher(&a2a.AgentCard{Name: "x"}, nil), StoreConfig{CardCacheTTL: time.Minute, StaleFailThreshold: 3})
	for _, id := range []string{"", "has space", "a/b", "a?b", "a%b", "a+b", "a#b"} {
		if _, err := st.Register(context.Background(), id, []string{"http://x"}); err == nil {
			t.Fatalf("expected error for id %q", id)
		}
	}
}

func TestRegisterValidCharset(t *testing.T) {
	st := New(fixedFetcher(&a2a.AgentCard{Name: "x"}, nil), StoreConfig{CardCacheTTL: time.Minute, StaleFailThreshold: 3})
	for _, id := range []string{"Agent-1", "agent_1", "a.b", "A1._-"} {
		if _, err := st.Register(context.Background(), id, []string{"http://x"}); err != nil {
			t.Fatalf("unexpected error for id %q: %v", id, err)
		}
	}
}

func TestRegisterConflict(t *testing.T) {
	st := New(fixedFetcher(&a2a.AgentCard{Name: "x"}, nil), StoreConfig{CardCacheTTL: time.Minute, StaleFailThreshold: 3})
	ctx := context.Background()
	if _, err := st.Register(ctx, "agent-1", []string{"http://x"}); err != nil {
		t.Fatal(err)
	}
	_, err := st.Register(ctx, "agent-1", []string{"http://y"})
	if err == nil {
		t.Fatal("expected already_exists")
	}
}

func TestTombstoneRefusesReuse(t *testing.T) {
	st := New(fixedFetcher(&a2a.AgentCard{Name: "x"}, nil), StoreConfig{CardCacheTTL: time.Minute, StaleFailThreshold: 3})
	ctx := context.Background()
	if _, err := st.Register(ctx, "a", []string{"http://x"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Delete("a"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Register(ctx, "a", []string{"http://z"}); err == nil {
		t.Fatal("expected tombstone to refuse reuse")
	}
}

func TestRoundRobin(t *testing.T) {
	st := New(fixedFetcher(&a2a.AgentCard{Name: "x"}, nil), StoreConfig{CardCacheTTL: time.Minute, StaleFailThreshold: 3})
	ctx := context.Background()
	eps := []string{"http://a", "http://b", "http://c"}
	if _, err := st.Register(ctx, "r", eps); err != nil {
		t.Fatal(err)
	}
	want := []string{"http://a", "http://b", "http://c", "http://a", "http://b"}
	for i, w := range want {
		got, err := st.PickEndpoint("r")
		if err != nil {
			t.Fatal(err)
		}
		if got != w {
			t.Fatalf("pick %d: got %s want %s", i, got, w)
		}
	}
}

func TestPickEndpointNoEndpoints(t *testing.T) {
	st := New(fixedFetcher(nil, nil), StoreConfig{CardCacheTTL: time.Minute, StaleFailThreshold: 3})
	ctx := context.Background()
	if _, err := st.Register(ctx, "e", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PickEndpoint("e"); err == nil {
		t.Fatal("expected endpoint_unavailable for no endpoints")
	}
}

func TestUpdateKeepsBoundEndpoint(t *testing.T) {
	st := New(fixedFetcher(&a2a.AgentCard{Name: "x"}, nil), StoreConfig{CardCacheTTL: time.Minute, StaleFailThreshold: 3})
	ctx := context.Background()
	if _, err := st.Register(ctx, "u", []string{"http://old"}); err != nil {
		t.Fatal(err)
	}
	ep, _ := st.PickEndpoint("u") // binds http://old for first task
	if _, err := st.Update(ctx, "u", []string{"http://new"}); err != nil {
		t.Fatal(err)
	}
	if st.CheckEndpoint("u", ep) != EndpointRemoved {
		// old endpoint was removed; bound task now returns endpoint_gone
		t.Fatal("expected old endpoint to be gone after update")
	}
	// New tasks use new endpoint.
	got, _ := st.PickEndpoint("u")
	if got != "http://new" {
		t.Fatalf("new pick: got %s want http://new", got)
	}
}
