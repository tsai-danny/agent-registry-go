// Package service is the registry orchestration core. It implements the
// behaviours the MCP tools and resource delegate to: search_agents,
// invoke_agent, input_prompt, cancel_task, and the resource read with a
// bounded hold (PRD §4, §5). It holds no transport of its own beyond the
// injected sysone decider and the per-task A2A clients.
package service

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"

	a2aclient "github.com/tsai-danny/agent-registry-go/internal/a2a"
	"github.com/tsai-danny/agent-registry-go/internal/config"
	"github.com/tsai-danny/agent-registry-go/internal/domain"
	"github.com/tsai-danny/agent-registry-go/internal/store"
	decider "github.com/tsai-danny/agent-registry-go/internal/sysone"
)

// Decider ranks agents for a prompt (search_agents backend).
type Decider interface {
	Decide(ctx context.Context, prompt string, opts []decider.Option) ([]decider.Candidate, error)
}

// A2AClient is the subset of the A2A client the service needs. Injecting it
// keeps the service transport-agnostic and unit-testable.
type A2AClient interface {
	Endpoint() string
	SendMessage(ctx context.Context, prompt string, push *a2a.PushConfig) (*a2aclient.CreateResult, error)
	GetTask(ctx context.Context, taskID a2a.TaskID) (*domain.Task, error)
	SendInput(ctx context.Context, taskID a2a.TaskID, contextID, input string) (*domain.Task, error)
	Cancel(ctx context.Context, taskID a2a.TaskID) (*domain.Task, error)
}

// A2AFactory builds a client for an endpoint. Defaults to the real client.
type A2AFactory func(endpoint string) A2AClient

// Service is the orchestration core.
type Service struct {
	st    *store.Store
	cfg   config.Config
	dec   Decider
	newAI A2AFactory
	// clients is the shared A2A connection cache when built by New; nil for
	// injected factories.
	clients *a2aclient.Clients
}

// New builds a Service with the real A2A client factory (fresh shared cache).
func New(st *store.Store, cfg config.Config, dec Decider) *Service {
	return NewWithClients(st, cfg, dec, a2aclient.NewClients())
}

// NewWithClients builds a Service with the real A2A client factory over a
// caller-owned shared connection cache, so the store can evict endpoints and
// the GC canceller can reuse connections.
func NewWithClients(st *store.Store, cfg config.Config, dec Decider, shared *a2aclient.Clients) *Service {
	svc := NewWithA2A(st, cfg, dec, func(endpoint string) A2AClient {
		return a2aclient.NewShared(endpoint, shared)
	})
	svc.clients = shared
	return svc
}

// NewWithA2A builds a Service with an injected A2A client factory (tests).
func NewWithA2A(st *store.Store, cfg config.Config, dec Decider, newAI A2AFactory) *Service {
	return &Service{st: st, cfg: cfg, dec: dec, newAI: newAI}
}

// A2AClients returns the shared A2A connection cache (nil when a test factory
// is injected). The GC canceller uses it so best-effort cancels reuse existing
// connections instead of re-dialing.
func (s *Service) A2AClients() *a2aclient.Clients { return s.clients }

// Close releases all cached A2A connections.
func (s *Service) Close() {
	if s.clients != nil {
		s.clients.Close()
	}
}

// SearchResult is the ordered candidate list for search_agents.
type SearchResult struct {
	Candidates  []Candidate `json:"candidates"`
	NoGoodMatch bool        `json:"no_good_match,omitempty"`
	// StaleAgents lists registered agents dropped from the candidate pool
	// because their card refresh kept failing (PRD §3.4). They are reported
	// instead of being silently discarded.
	StaleAgents []string `json:"stale_agents,omitempty"`
}

// Candidate is one ranked agent with a freshness hint.
type Candidate struct {
	AgentID     string `json:"agent_id"`
	Description string `json:"description"`
	CardAgeSec  int64  `json:"card_age_sec,omitempty"`
}

// Search ranks agents for a natural-language prompt (PRD §4.1).
func (s *Service) Search(ctx context.Context, prompt string) (*SearchResult, error) {
	agents := s.st.List()
	if len(agents) == 0 {
		return &SearchResult{NoGoodMatch: true}, nil
	}

	opts := make([]decider.Option, 0, len(agents))
	desc := make(map[string]string, len(agents))
	age := make(map[string]int64, len(agents))
	var stale []string
	for _, a := range agents {
		// Lazy refresh: a query kicks an async refresh for stale/cold cards
		// without blocking the search (PRD §3.4, stale-while-revalidate).
		s.st.KickRefresh(a.ID)
		snap, ok := s.st.CardSnapshot(a.ID)
		if !ok {
			continue
		}
		// Drop stale agents beyond threshold, but report them (PRD §3.4).
		if a.Stale {
			stale = append(stale, a.ID)
			continue
		}
		d := cardDescription(snap.Card)
		opts = append(opts, decider.Option{Key: a.ID, Description: d})
		desc[a.ID] = d
		age[a.ID] = int64(snap.Age.Seconds())
	}
	if len(opts) == 0 {
		return &SearchResult{NoGoodMatch: true, StaleAgents: stale}, nil
	}

	ranked, err := s.dec.Decide(ctx, prompt, opts)
	if err != nil {
		return nil, err
	}

	topK := s.cfg.SearchTopK
	if topK <= 0 {
		topK = 3
	}
	out := &SearchResult{Candidates: make([]Candidate, 0, topK), StaleAgents: stale}
	for _, c := range ranked {
		// Filter before truncating so a dropped candidate never consumes a
		// top-k slot (PRD §4.1): unknown keys, zero/negative probability,
		// below search_min_score, and cards beyond 2x TTL.
		if _, known := desc[c.AgentID]; !known {
			continue
		}
		if c.Score <= 0 || c.Score < s.cfg.SearchMinScore {
			continue
		}
		if snap, ok := s.st.CardSnapshot(c.AgentID); ok && snap.TooOld {
			continue
		}
		out.Candidates = append(out.Candidates, Candidate{
			AgentID:     c.AgentID,
			Description: desc[c.AgentID],
			CardAgeSec:  age[c.AgentID],
		})
		if len(out.Candidates) >= topK {
			break
		}
	}
	if len(out.Candidates) == 0 {
		out.NoGoodMatch = true
	}
	return out, nil
}

// InvokeResult is returned by invoke_agent.
type InvokeResult struct {
	TaskID      string        `json:"task_id,omitempty"`
	ResourceURI string        `json:"resource_uri,omitempty"`
	State       a2a.TaskState `json:"state"`
	// IsMessage is true when the agent replied with a Message instead of a
	// Task; no task record is created and Messages carries the reply.
	Messages  []*a2a.Message `json:"messages,omitempty"`
	IsMessage bool           `json:"is_message,omitempty"`
}

// Invoke creates a task on the RR-selected endpoint (PRD §4.3). Errors are
// forwarded as-is; the registry does not switch endpoints or retry.
func (s *Service) Invoke(ctx context.Context, agentID, prompt, creatorHint string, pushURL string) (*InvokeResult, error) {
	// invoke_agent goes through the same freshness path (PRD §3.4).
	_, _ = s.st.EnsureFreshCard(ctx, agentID)
	// A stale agent (card refresh kept failing) is refused instead of creating
	// a task against an endpoint we can no longer describe (PRD §3.4).
	if a, ok := s.st.Get(agentID); ok && a.Stale {
		return nil, domain.NewError(domain.CodeAgentStale,
			"agent "+agentID+" is stale: its card refresh kept failing; retry after it recovers", true)
	}
	// PickEndpoint selects and validates atomically under the store lock, so
	// no separate re-check is needed (a concurrent Update can only swap the
	// list wholesale; the selected endpoint is still a valid one).
	endpoint, err := s.st.PickEndpoint(agentID)
	if err != nil {
		return nil, err
	}

	// Request push only when a callback destination is available. A full URL
	// may be supplied; otherwise build it from CallbackBaseURL (PRD §5.4).
	// The task id is needed for the built URL, so it is generated first.
	taskID := a2aclient.NewTaskID()
	var push *a2a.PushConfig
	if pushURL != "" {
		push = &a2a.PushConfig{URL: pushURL}
	} else if s.cfg.CallbackBaseURL != "" {
		push = &a2a.PushConfig{URL: strings.TrimSuffix(s.cfg.CallbackBaseURL, "/") + "/push/" + taskID}
	}
	// A per-task random bearer token authenticates the callback: the A2A server
	// echoes it in the Authorization header (PRD §5.4). It is not the task id,
	// so knowing the task id alone is not enough to forge a push.
	pushToken := ""
	if push != nil {
		tok, err := domain.NewPushToken()
		if err != nil {
			return nil, domain.NewError(domain.CodeInternalError,
				"cannot generate push token: "+err.Error(), true)
		}
		pushToken = tok
		push.Auth = &a2a.PushAuthInfo{Scheme: "Bearer", Credentials: tok}
	}

	cli := s.newAI(endpoint)
	res, err := cli.SendMessage(ctx, prompt, push)
	if err != nil {
		return nil, err
	}

	// The agent answered with a Message instead of a Task: there is no A2A
	// task to track, so do not create a registry task record (a record with
	// an empty A2ATaskID could never be read back). Return the message as a
	// completed result directly.
	if res.IsMessage {
		return &InvokeResult{
			State:       res.State,
			Messages:    res.Messages,
			IsMessage:   true,
			ResourceURI: "",
		}, nil
	}

	t := &domain.Task{
		ID:              taskID,
		AgentID:         agentID,
		BoundEndpoint:   endpoint,
		State:           res.State,
		StatusUpdatedAt: res.StatusUpdatedAt,
		Artifacts:       res.Artifacts,
		Messages:        res.Messages,
		CreatorHint:     creatorHint,
		A2ATaskID:       res.A2ATaskID,
		ContextID:       res.ContextID,
		PushConfig:      push,
	}
	s.st.CreateTask(t)
	if push != nil {
		s.st.SetSubscription(&domain.Subscription{
			TaskID:      taskID,
			CallbackURL: push.URL,
			PushToken:   pushToken,
		})
	}
	return &InvokeResult{
		TaskID:      taskID,
		ResourceURI: "agent://" + taskID,
		State:       res.State,
	}, nil
}

// InputResult is the outcome of input_prompt. IsMessage is true when the agent
// answered with a Message instead of a Task; the task keeps its last observed
// state and the reply is reported inline (PRD §4.4, §13.4).
type InputResult struct {
	Task      *domain.Task
	IsMessage bool
}

// Input forwards input to an input-required task at its bound endpoint
// (PRD §4.4). No owner check (stateless capability token).
func (s *Service) Input(ctx context.Context, taskID, input string) (*InputResult, error) {
	t, ok := s.st.GetTask(taskID)
	if !ok {
		return nil, taskNotFound()
	}
	if t.Terminal() {
		return nil, domain.NewError(domain.CodeAlreadyTerminal, "task "+taskID+" is already terminal", false)
	}
	if err := s.checkBound(t); err != nil {
		return nil, err
	}
	cli := s.newAI(t.BoundEndpoint)
	updated, err := cli.SendInput(ctx, t.A2ATaskID, t.ContextID, input)
	if err != nil {
		return nil, err
	}
	// A Message-only reply carries no state: keep the last observed one instead
	// of fabricating a state (PRD §4.4). The next read polls the real state.
	isMessage := updated.State == a2a.TaskStateUnspecified
	if isMessage {
		updated.State = t.State
	}
	s.st.UpdateTaskState(taskID, observationOf(updated))
	// Preserve registry-side binding fields; updated only carries A2A state.
	updated.ID = t.ID
	updated.AgentID = t.AgentID
	updated.BoundEndpoint = t.BoundEndpoint
	return &InputResult{Task: updated, IsMessage: isMessage}, nil
}

// Cancel cancels a task at its bound endpoint (PRD §4.5). Terminal tasks are
// idempotent (already_terminal), not an error.
func (s *Service) Cancel(ctx context.Context, taskID string) (*domain.Task, error) {
	t, ok := s.st.GetTask(taskID)
	if !ok {
		return nil, taskNotFound()
	}
	if t.Terminal() {
		return t, nil
	}
	if err := s.checkBound(t); err != nil {
		return nil, err
	}
	cli := s.newAI(t.BoundEndpoint)
	updated, err := cli.Cancel(ctx, t.A2ATaskID)
	if err != nil {
		return nil, err
	}
	s.st.UpdateTaskState(taskID, observationOf(updated))
	return updated, nil
}

// ReadResource returns a task snapshot, holding while submitted/working up to
// max_block_time (PRD §5.1–5.3). The hold polls tasks/get (source of truth),
// compares the last-seen (state, updated_at) pair to avoid spurious wakes, and
// listens on ctx.Done() so a client disconnect cancels the hold. The registry
// does not fork a goroutine per read.
func (s *Service) ReadResource(ctx context.Context, taskID string) (*domain.Envelope, error) {
	t, ok := s.st.GetTask(taskID)
	if !ok {
		return nil, taskNotFound()
	}

	// Terminal / input-required / auth-required: return immediately.
	if !holdable(t.State) {
		if !knownState(t.State) {
			return nil, domain.NewError(domain.CodeInternalError,
				"agent returned an unknown task state "+strconv.Quote(string(t.State)), false)
		}
		return s.snapshotEnvelope(t, nil), nil
	}

	deadline := time.Now().Add(s.cfg.MaxBlockTime)
	// poll_interval is the hold cadence (PRD §5.2): one poll per wake-up, so a
	// hold never turns into a request storm against the endpoint.
	pollStep := s.cfg.PollInterval
	if pollStep <= 0 {
		pollStep = 2 * time.Second
	}
	lastState := t.State
	lastUpdated := t.StatusUpdatedAt
	// The notify channel is an in-process hint: a push callback closes it to
	// wake the hold early. Polling tasks/get stays the source of truth, so a
	// push arriving in the ClearWaiter/RegisterWaiter gap is simply dropped and
	// covered by the next poll (documented tradeoff, PRD §5.4).
	notify := s.st.RegisterWaiter(t.ID)
	defer func() { s.st.ClearWaiter(t.ID, notify) }()

	// Poll once on entry so the hold starts from the freshest snapshot.
	var lastPollErr error
	first := true
	for {
		if !first {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return s.snapshotEnvelope(t, lastPollErr), nil
			}
			step := remaining
			if step > pollStep {
				step = pollStep
			}
			select {
			case <-ctx.Done():
				return nil, domain.NewError(domain.CodeRequestCanceled,
					"resource read canceled: "+ctx.Err().Error(), true)
			case <-notify:
				// Push callback woke us: re-poll immediately (source of truth).
				notify = s.st.RegisterWaiter(t.ID)
			case <-time.After(step):
			}
		}
		first = false

		updated, err := s.poll(ctx, t)
		if err != nil {
			// A non-retryable error (task_not_found / endpoint_gone) means the
			// task can never be served again: fail fast. A transient endpoint
			// failure keeps the hold alive until the deadline (PRD §5.2).
			if !retryableErr(err) {
				return nil, err
			}
			lastPollErr = err
			continue
		}
		lastPollErr = nil
		if !knownState(updated.State) {
			return nil, domain.NewError(domain.CodeInternalError,
				"agent returned an unknown task state "+strconv.Quote(string(updated.State)), false)
		}
		// Wake only when the upstream state or its timestamp moved (PRD §5.2).
		if updated.State != lastState || !updated.StatusUpdatedAt.Equal(lastUpdated) {
			return s.snapshotEnvelope(updated, nil), nil
		}
		t = updated
	}
}

// retryableErr reports whether a registry error is worth retrying.
func retryableErr(err error) bool {
	var re *domain.RegistryError
	if errors.As(err, &re) {
		return re.Retryable
	}
	return false
}

// knownState reports whether st is one of the A2A task states the registry
// understands. An unknown value must not be passed through as an empty state
// (PRD §5.2).
func knownState(st a2a.TaskState) bool {
	switch st {
	case a2a.TaskStateSubmitted, a2a.TaskStateWorking, a2a.TaskStateInputRequired,
		a2a.TaskStateCompleted, a2a.TaskStateCanceled, a2a.TaskStateFailed,
		a2a.TaskStateRejected, a2a.TaskStateAuthRequired:
		return true
	}
	return false
}

// observationOf converts an A2A-observed task into the store's single
// mutation input shape.
func observationOf(t *domain.Task) store.TaskObservation {
	return store.TaskObservation{
		State:           t.State,
		Artifacts:       t.Artifacts,
		Messages:        t.Messages,
		StatusUpdatedAt: t.StatusUpdatedAt,
	}
}

// checkBound validates a task's bound endpoint with the correct error code:
// a deleted/missing agent is task_not_found (the task can no longer be
// served), while a removed endpoint is endpoint_gone (PRD §3.3, §6.3).
func (s *Service) checkBound(t *domain.Task) error {
	switch s.st.CheckEndpoint(t.AgentID, t.BoundEndpoint) {
	case store.EndpointOK:
		return nil
	case store.AgentGone:
		return domain.NewError(domain.CodeTaskNotFound,
			"task "+t.ID+" is no longer servable: agent "+t.AgentID+" was deleted", false)
	default: // EndpointRemoved
		return domain.NewError(domain.CodeEndpointGone,
			"bound endpoint "+t.BoundEndpoint+" was removed", false)
	}
}

// poll fetches the current task state from the bound endpoint.
func (s *Service) poll(ctx context.Context, t *domain.Task) (*domain.Task, error) {
	if err := s.checkBound(t); err != nil {
		return nil, err
	}
	cli := s.newAI(t.BoundEndpoint)
	updated, err := cli.GetTask(ctx, t.A2ATaskID)
	if err != nil {
		return nil, err
	}
	s.st.UpdateTaskState(t.ID, observationOf(updated))
	// Preserve registry-side binding fields; updated only carries A2A state.
	updated.ID = t.ID
	updated.AgentID = t.AgentID
	updated.BoundEndpoint = t.BoundEndpoint
	return updated, nil
}

// holdable reports whether a read should hold (submitted/working).
func holdable(st a2a.TaskState) bool {
	return st == a2a.TaskStateSubmitted || st == a2a.TaskStateWorking
}

func (s *Service) snapshotEnvelope(t *domain.Task, pollErr error) *domain.Envelope {
	// updated_at is the last upstream state change (A2A status timestamp),
	// falling back to creation time when the server omits it. Registry reads
	// must not move it forward (PRD §5.2 spurious-wake semantics).
	updated := t.StatusUpdatedAt
	if updated.IsZero() {
		updated = t.CreatedAt
	}
	env := &domain.Envelope{
		State:     t.State,
		Message:   "task " + t.ID + " state " + t.State.String(),
		Artifacts: t.Artifacts,
		Messages:  t.Messages,
		UpdatedAt: updated.UTC().Format(time.RFC3339),
	}
	// auth-required is a terminal-style error for agent-in-loop callers: the
	// registry cannot handle it and no tool can resolve it (PRD §6.2).
	if t.State == a2a.TaskStateAuthRequired {
		env.Error = &domain.ErrorInfo{
			Code:      domain.CodeAuthRequired,
			Message:   "task requires authentication; the registry does not handle auth-required (agent-in-loop only)",
			Retryable: false,
		}
	}
	// A hold that ended on the deadline after transient poll failures reports
	// the last poll error alongside the last known snapshot (PRD §5.2).
	if pollErr != nil && env.Error == nil {
		var re *domain.RegistryError
		if errors.As(pollErr, &re) {
			env.Error = &domain.ErrorInfo{Code: re.Code, Message: re.Message, Retryable: re.Retryable}
		} else {
			env.Error = &domain.ErrorInfo{
				Code:      domain.CodeEndpointUnavailable,
				Message:   pollErr.Error(),
				Retryable: true,
			}
		}
	}
	return env
}

func taskNotFound() error {
	return domain.NewError(domain.CodeTaskNotFound,
		"task not found (it may have expired, been GC'd, or the registry restarted)", false)
}

// cardDescription builds the option description from card desc + skills.
func cardDescription(card *a2a.AgentCard) string {
	if card == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(card.Description)
	if len(card.Skills) > 0 {
		b.WriteString("; skills: ")
		for i, sk := range card.Skills {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(sk.Name)
			if sk.Description != "" {
				b.WriteString(" (")
				b.WriteString(sk.Description)
				b.WriteString(")")
			}
		}
	}
	return b.String()
}
