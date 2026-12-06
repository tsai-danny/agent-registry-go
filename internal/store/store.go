// Package store implements the single-point, in-memory state for the registry
// (PRD §7.1): agents with round-robin endpoints and a non-persistent card
// cache, tasks bound to an endpoint, and subscriptions. No Redis/DB/pub-sub.
package store

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/tsai-danny/agent-registry-go/internal/domain"
)

// CardFetcher refreshes an agent card from an endpoint. It is injected so the
// store stays free of transport concerns and tests can supply a fixture.
type CardFetcher func(ctx context.Context, endpoint string) (*a2a.AgentCard, error)

// Store is the in-memory registry state. It is safe for concurrent use.
type Store struct {
	mu sync.Mutex

	agents  map[string]*domain.Agent
	tasks   map[string]*domain.Task
	subs    map[string]*domain.Subscription
	waiters map[string]*waiter

	// rrCounters is the per-agent round-robin cursor (monotonic; mod len).
	rrCounters map[string]uint64

	fetcher CardFetcher

	// single-flight for card refresh, keyed by agent id.
	inflight map[string]*refreshCall

	cfg StoreConfig
}

// StoreConfig captures the cache/GC knobs the store needs.
type StoreConfig struct {
	CardCacheTTL       time.Duration
	StaleFailThreshold int
	// TombstoneTTL is how long a deleted agent's id stays reserved before the
	// tombstone is dropped (PRD §3.3). Non-positive disables reclamation.
	TombstoneTTL time.Duration
	// EndpointRetired, when set, is notified for every endpoint that disappears
	// (agent delete or endpoint list replacement) so the caller can drop any
	// cached connection to it.
	EndpointRetired func(endpoint string)
}

type refreshCall struct {
	done chan struct{}
	card *a2a.AgentCard
	err  error
}

// New creates an empty Store.
func New(fetcher CardFetcher, cfg StoreConfig) *Store {
	return &Store{
		agents:     make(map[string]*domain.Agent),
		tasks:      make(map[string]*domain.Task),
		subs:       make(map[string]*domain.Subscription),
		waiters:    make(map[string]*waiter),
		rrCounters: make(map[string]uint64),
		inflight:   make(map[string]*refreshCall),
		fetcher:    fetcher,
		cfg:        cfg,
	}
}

// validIDCharset reports whether id consists solely of URL-safe unreserved
// characters [A-Za-z0-9._-] and is non-empty (PRD §3.2).
func validIDCharset(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'A' && r <= 'Z':
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
		case r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

// Register adds a new agent. It rejects invalid ids, conflicts (already_exists,
// including tombstoned ids), and returns the agent. The card is fetched
// synchronously so the cache is warm on return.
func (s *Store) Register(ctx context.Context, id string, endpoints []string) (*domain.Agent, error) {
	if !validIDCharset(id) {
		return nil, domain.NewError(domain.CodeInvalidAgentID,
			"agent id must be non-empty and contain only [A-Za-z0-9._-]", false)
	}
	s.mu.Lock()
	if existing, ok := s.agents[id]; ok {
		s.mu.Unlock()
		if existing.Active() {
			return nil, s.alreadyExistsErr(existing)
		}
		// Tombstoned: refuse reuse (PRD §3.2).
		return nil, domain.NewError(domain.CodeAlreadyExists,
			"agent id "+id+" was deleted and cannot be reused (tombstone)", false)
	}
	a := &domain.Agent{ID: id, Endpoints: append([]string(nil), endpoints...)}
	s.agents[id] = a
	s.mu.Unlock()

	// Warm the cache synchronously (best-effort; failure marks stale). Use an
	// independent timeout so a client disconnect on the request ctx does not
	// fail the first refresh.
	warmCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = s.ensureFreshCard(warmCtx, id)
	return a, nil
}

// alreadyExistsErr builds the already_exists error with hints (PRD §3.2).
// Caller must hold no lock.
func (s *Store) alreadyExistsErr(existing *domain.Agent) error {
	s.mu.Lock()
	n := len(existing.Endpoints)
	last := existing.LastRefreshedAt
	var approx []string
	for id := range s.agents {
		if id != existing.ID && equalFold(id, existing.ID) {
			approx = append(approx, id)
		}
	}
	s.mu.Unlock()
	msg := "agent id already exists"
	if n > 0 {
		msg += fmt.Sprintf(" (existing agent has %d endpoint(s), last refreshed %s)",
			n, last.UTC().Format(time.RFC3339))
	}
	if len(approx) > 0 {
		msg += "; did you mean one of " + joinComma(approx) + "?"
	}
	return domain.NewError(domain.CodeAlreadyExists, msg, false)
}

// Get returns a copy snapshot of the agent.
func (s *Store) Get(id string) (*domain.Agent, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.agents[id]
	if !ok || !a.Active() {
		return nil, false
	}
	cp := *a
	return &cp, true
}

// List returns active agents (id + endpoints + card age), for the REST API.
func (s *Store) List() []*domain.Agent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*domain.Agent, 0, len(s.agents))
	for _, a := range s.agents {
		if a.Active() {
			cp := *a
			out = append(out, &cp)
		}
	}
	return out
}

// Update replaces an agent's endpoints and forces a card refresh (PRD §3.3,
// §3.4). Existing tasks keep their bound_endpoint; only new tasks use new
// endpoints. The refresh bypasses the cache TTL and waits synchronously; a
// failure is reported as endpoint_unavailable (retryable) so the caller can
// correct the endpoint list with another update.
func (s *Store) Update(ctx context.Context, id string, endpoints []string) (*domain.Agent, error) {
	s.mu.Lock()
	a, ok := s.agents[id]
	if !ok || !a.Active() {
		s.mu.Unlock()
		return nil, domain.NewError(domain.CodeAgentNotFound, "agent "+id+" not found", false)
	}
	old := a.Endpoints
	a.Endpoints = append([]string(nil), endpoints...)
	s.retireEndpointsLocked(old, a.Endpoints)
	s.mu.Unlock()

	if _, err := s.forceRefresh(ctx, id); err != nil {
		s.mu.Lock()
		cp := *a
		s.mu.Unlock()
		// Endpoints are already overwritten; surface the refresh failure rather
		// than pretending the update succeeded.
		return &cp, err
	}
	s.mu.Lock()
	cp := *a
	s.mu.Unlock()
	return &cp, nil
}

// retireEndpointsLocked notifies the caller about endpoints that disappeared.
// Caller must hold s.mu.
func (s *Store) retireEndpointsLocked(old, cur []string) {
	if s.cfg.EndpointRetired == nil {
		return
	}
	for _, e := range old {
		found := false
		for _, c := range cur {
			if c == e {
				found = true
				break
			}
		}
		if !found {
			s.cfg.EndpointRetired(e)
		}
	}
}

// ReapTombstones drops tombstones older than TombstoneTTL (PRD §3.3) and
// returns how many were removed. The id becomes reusable afterwards.
func (s *Store) ReapTombstones(now time.Time) int {
	if s.cfg.TombstoneTTL <= 0 {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for id, a := range s.agents {
		if a.Active() || a.DeletedAt.IsZero() {
			continue
		}
		if now.Sub(a.DeletedAt) <= s.cfg.TombstoneTTL {
			continue
		}
		delete(s.agents, id)
		delete(s.rrCounters, id)
		n++
	}
	return n
}

// Tombstones returns the ids currently tombstoned with their deletion time.
func (s *Store) Tombstones() map[string]time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]time.Time)
	for id, a := range s.agents {
		if !a.Active() && !a.DeletedAt.IsZero() {
			out[id] = a.DeletedAt
		}
	}
	return out
}

// Delete tombstones an agent (PRD §3.2): the id is retained and refused for
// reuse. Existing bound tasks keep working until terminal.
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.agents[id]
	if !ok || !a.Active() {
		return domain.NewError(domain.CodeAgentNotFound, "agent "+id+" not found", false)
	}
	a.DeletedAt = time.Now()
	s.retireEndpointsLocked(a.Endpoints, nil)
	// Reclaim the round-robin cursor; the id is tombstoned and can never be
	// reused, so the counter would leak otherwise.
	delete(s.rrCounters, id)
	return nil
}

// PickEndpoint chooses the next endpoint via round-robin (PRD §3.3). The cursor
// is per-agent and advances only on creation.
func (s *Store) PickEndpoint(id string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.agents[id]
	if !ok || !a.Active() {
		return "", domain.NewError(domain.CodeAgentNotFound, "agent "+id+" not found", false)
	}
	if len(a.Endpoints) == 0 {
		return "", domain.NewError(domain.CodeEndpointUnavailable, "agent "+id+" has no endpoints", true)
	}
	n := s.rrCounters[id]
	s.rrCounters[id] = n + 1
	return a.Endpoints[int(n%uint64(len(a.Endpoints)))], nil
}

// EndpointCheck is the three-state result of validating a bound endpoint
// (PRD §3.3, §6.3): the caller must distinguish "agent is gone" from
// "endpoint was removed" so the error code is not misclassified.
type EndpointCheck int

const (
	// EndpointOK: the agent is active and the endpoint is in its list.
	EndpointOK EndpointCheck = iota
	// EndpointRemoved: the agent is active but the endpoint was removed.
	EndpointRemoved
	// AgentGone: the agent was deleted (tombstoned) or never existed.
	AgentGone
)

// CheckEndpoint validates endpoint against the agent's current endpoint list.
func (s *Store) CheckEndpoint(agentID, endpoint string) EndpointCheck {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.agents[agentID]
	if !ok || !a.Active() {
		return AgentGone
	}
	for _, e := range a.Endpoints {
		if e == endpoint {
			return EndpointOK
		}
	}
	return EndpointRemoved
}

// EndpointStillValid reports whether endpoint is still in the agent's list.
// Note: returns false for both "agent gone" and "endpoint removed"; prefer
// CheckEndpoint when the distinction matters for error classification.
func (s *Store) EndpointStillValid(agentID, endpoint string) bool {
	return s.CheckEndpoint(agentID, endpoint) == EndpointOK
}

func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func joinComma(ss []string) string {
	out := ""
	for i, s := range ss {
		if i > 0 {
			out += ", "
		}
		out += s
	}
	return out
}
