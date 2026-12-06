package store

import (
	"context"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/tsai-danny/agent-registry-go/internal/domain"
)

// CardState is a snapshot of an agent's card freshness for search ranking.
type CardState struct {
	Card    *a2a.AgentCard
	Age     time.Duration
	Stale   bool
	TooOld  bool // beyond 2x TTL (PRD §3.4: down-weight or exclude)
	Missing bool // no card yet
}

// ensureFreshCard returns the agent's card, refreshing it if stale. When the
// cached card is past TTL it triggers a single-flight async refresh and returns
// the current (stale) card immediately — the query never blocks on refresh
// (PRD §3.4, stale-while-revalidate, lazy-only).
//
// On a cold cache (no card yet) it refreshes synchronously so the first query
// has data (PRD §3.5).
func (s *Store) ensureFreshCard(ctx context.Context, id string) (*a2a.AgentCard, error) {
	s.mu.Lock()
	a, ok := s.agents[id]
	if !ok || !a.Active() {
		s.mu.Unlock()
		return nil, domain.NewError(domain.CodeAgentNotFound, "agent "+id+" not found", false)
	}
	age := time.Since(a.LastRefreshedAt)
	card := a.Card
	cold := card == nil
	stale := age > s.cfg.CardCacheTTL
	s.mu.Unlock()

	if !cold && !stale {
		return card, nil
	}

	if cold {
		// Synchronous first fetch.
		return s.refreshSync(ctx, id)
	}

	// Warm-but-stale: kick async single-flight refresh, return stale card now.
	s.kickRefresh(id)
	return card, nil
}

// KickRefresh triggers an async single-flight refresh for an agent regardless
// of whether the cache is cold or stale, and returns immediately. Search uses
// this so a cold cache does not serially block on every agent's card fetch
// (PRD §3.4, stale-while-revalidate).
func (s *Store) KickRefresh(id string) {
	s.mu.Lock()
	_, ok := s.agents[id]
	s.mu.Unlock()
	if !ok {
		return
	}
	s.kickRefresh(id)
}

// EnsureFreshCard refreshes the agent's card if it is past TTL, returning the
// freshest available card without blocking on the refresh (PRD §3.4,
// stale-while-revalidate, lazy-only). It is the query-time entry point used by
// search_agents and invoke_agent.
func (s *Store) EnsureFreshCard(ctx context.Context, id string) (*a2a.AgentCard, error) {
	return s.ensureFreshCard(ctx, id)
}

// forceRefresh refreshes the card synchronously regardless of TTL (PRD §3.4:
// update_agent must not keep a stale card behind a new endpoint list). A
// failure is reported as endpoint_unavailable + retryable.
func (s *Store) forceRefresh(ctx context.Context, id string) (*a2a.AgentCard, error) {
	card, err := s.refreshSync(ctx, id)
	if err != nil {
		return nil, domain.NewError(domain.CodeEndpointUnavailable,
			"agent "+id+" card refresh failed after endpoint update: "+err.Error(), true)
	}
	return card, nil
}

// MarkStale forces the stale flag (test helper for the stale-agent paths).
func (s *Store) MarkStale(id string) {
	s.mu.Lock()
	if a, ok := s.agents[id]; ok {
		a.Stale = true
	}
	s.mu.Unlock()
}

// CardSnapshot returns freshness metadata for ranking without blocking.
func (s *Store) CardSnapshot(id string) (CardState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.agents[id]
	if !ok || !a.Active() {
		return CardState{}, false
	}
	age := time.Since(a.LastRefreshedAt)
	cs := CardState{
		Card:    a.Card,
		Age:     age,
		Stale:   a.Stale,
		Missing: a.Card == nil,
		TooOld:  age > 2*s.cfg.CardCacheTTL,
	}
	return cs, true
}

// refreshSync performs a blocking refresh with single-flight coalescing.
func (s *Store) refreshSync(ctx context.Context, id string) (*a2a.AgentCard, error) {
	call := s.beginRefresh(id)
	select {
	case <-call.done:
		return call.card, call.err
	case <-ctx.Done():
		// Wait for in-flight to finish to avoid leaking the goroutine, then
		// surface ctx error.
		<-call.done
		return nil, ctx.Err()
	}
}

// kickRefresh starts an async single-flight refresh if none is running.
func (s *Store) kickRefresh(id string) {
	s.mu.Lock()
	if _, running := s.inflight[id]; running {
		s.mu.Unlock()
		return
	}
	call := &refreshCall{done: make(chan struct{})}
	s.inflight[id] = call
	s.mu.Unlock()
	go s.runRefresh(id, call)
}

// beginRefresh returns an existing in-flight call or starts a new synchronous
// one tracked in the map.
func (s *Store) beginRefresh(id string) *refreshCall {
	s.mu.Lock()
	if c, ok := s.inflight[id]; ok {
		s.mu.Unlock()
		return c
	}
	call := &refreshCall{done: make(chan struct{})}
	s.inflight[id] = call
	s.mu.Unlock()
	go s.runRefresh(id, call)
	return call
}

// runRefresh fetches the card and records the result.
func (s *Store) runRefresh(id string, call *refreshCall) {
	s.mu.Lock()
	a, ok := s.agents[id]
	var endpoints []string
	if ok {
		endpoints = append([]string(nil), a.Endpoints...)
	}
	s.mu.Unlock()

	if !ok || len(endpoints) == 0 {
		call.err = domain.NewError(domain.CodeEndpointUnavailable, "agent "+id+" has no endpoints", true)
		close(call.done)
		s.clearInflight(id, call)
		return
	}

	// Try endpoints in order; they are homogeneous and interchangeable
	// (PRD §3.3). Only when all fail does this count as one refresh failure.
	// This is card-fetch tolerance and is unrelated to §4.3 (task creation
	// never switches endpoints or retries).
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	var card *a2a.AgentCard
	var err error
	for i, ep := range endpoints {
		card, err = s.fetcher(ctx, ep)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			break // no time left to try further endpoints
		}
		if i == len(endpoints)-1 {
			break
		}
	}
	cancel()

	s.mu.Lock()
	if a, ok := s.agents[id]; ok && a.Active() {
		if err != nil {
			a.RefreshFailCount++
			if a.RefreshFailCount >= s.cfg.StaleFailThreshold {
				a.Stale = true
			}
		} else {
			a.Card = card
			a.LastRefreshedAt = time.Now()
			a.Stale = false
			a.RefreshFailCount = 0
		}
	}
	s.mu.Unlock()

	call.card, call.err = card, err
	close(call.done)
	s.clearInflight(id, call)
}

func (s *Store) clearInflight(id string, call *refreshCall) {
	s.mu.Lock()
	if s.inflight[id] == call {
		delete(s.inflight, id)
	}
	s.mu.Unlock()
}

// BackdateTaskActivity shifts a task's activity/creation timestamps into the
// past for GC testing. It is a test helper.
func (s *Store) BackdateTaskActivity(id string, activityAgo, createdAgo time.Duration) {
	s.mu.Lock()
	if t, ok := s.tasks[id]; ok {
		now := time.Now()
		t.LastActivityAt = now.Add(-activityAgo)
		t.CreatedAt = now.Add(-createdAgo)
	}
	s.mu.Unlock()
}
