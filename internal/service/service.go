// Package service is the registry orchestration core. It implements the
// behaviours the MCP tools and resource delegate to: search_agents,
// invoke_agent, input_prompt, cancel_task, and the resource read with a
// bounded hold (PRD §4, §5). It holds no transport of its own beyond the
// injected sysone decider and the per-task A2A clients.
package service

import (
	"context"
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
}

// New builds a Service with the real A2A client factory (shared cache).
func New(st *store.Store, cfg config.Config, dec Decider) *Service {
	shared := a2aclient.NewClients()
	return NewWithA2A(st, cfg, dec, func(endpoint string) A2AClient {
		return a2aclient.NewShared(endpoint, shared)
	})
}

// NewWithA2A builds a Service with an injected A2A client factory (tests).
func NewWithA2A(st *store.Store, cfg config.Config, dec Decider, newAI A2AFactory) *Service {
	return &Service{st: st, cfg: cfg, dec: dec, newAI: newAI}
}

// SearchResult is the ordered candidate list for search_agents.
type SearchResult struct {
	Candidates  []Candidate `json:"candidates"`
	NoGoodMatch bool        `json:"no_good_match,omitempty"`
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
	for _, a := range agents {
		// Lazy refresh: a query kicks an async refresh for stale/cold cards
		// without blocking the search (PRD §3.4, stale-while-revalidate).
		s.st.KickRefresh(a.ID)
		snap, ok := s.st.CardSnapshot(a.ID)
		if !ok {
			continue
		}
		// Drop stale agents beyond threshold (PRD §3.4).
		if a.Stale {
			continue
		}
		d := cardDescription(snap.Card)
		opts = append(opts, decider.Option{Key: a.ID, Description: d})
		desc[a.ID] = d
		age[a.ID] = int64(snap.Age.Seconds())
	}
	if len(opts) == 0 {
		return &SearchResult{NoGoodMatch: true}, nil
	}

	ranked, err := s.dec.Decide(ctx, prompt, opts)
	if err != nil {
		return nil, err
	}

	topK := s.cfg.SearchTopK
	if topK <= 0 {
		topK = 3
	}
	out := &SearchResult{Candidates: make([]Candidate, 0, topK)}
	for i, c := range ranked {
		if i >= topK {
			break
		}
		snap, ok := s.st.CardSnapshot(c.AgentID)
		// Exclude candidates beyond 2x TTL (PRD §3.4).
		if ok && snap.TooOld {
			continue
		}
		out.Candidates = append(out.Candidates, Candidate{
			AgentID:     c.AgentID,
			Description: desc[c.AgentID],
			CardAgeSec:  age[c.AgentID],
		})
	}
	if len(out.Candidates) == 0 {
		out.NoGoodMatch = true
	}
	return out, nil
}

// InvokeResult is returned by invoke_agent.
type InvokeResult struct {
	TaskID      string        `json:"task_id"`
	ResourceURI string        `json:"resource_uri"`
	State       a2a.TaskState `json:"state"`
}

// Invoke creates a task on the RR-selected endpoint (PRD §4.3). Errors are
// forwarded as-is; the registry does not switch endpoints or retry.
func (s *Service) Invoke(ctx context.Context, agentID, prompt, creatorHint string, pushURL string) (*InvokeResult, error) {
	// invoke_agent goes through the same freshness path (PRD §3.4).
	_, _ = s.st.EnsureFreshCard(ctx, agentID)
	endpoint, err := s.st.PickEndpoint(agentID)
	if err != nil {
		return nil, err
	}
	// If the bound endpoint was removed, surface endpoint_gone (PRD §3.3).
	if !s.st.EndpointStillValid(agentID, endpoint) {
		return nil, domain.NewError(domain.CodeEndpointGone,
			"endpoint "+endpoint+" was removed from agent "+agentID, false)
	}

	// Request push only when a callback destination is available. A full URL
	// may be supplied; otherwise build it from CallbackBaseURL (PRD §5.4).
	// The task id is needed for the built URL, so it is generated first.
	taskID := a2aclient.NewTaskID()
	var push *a2a.PushConfig
	if pushURL != "" {
		push = &a2a.PushConfig{URL: pushURL}
	} else if s.cfg.CallbackBaseURL != "" {
		push = &a2a.PushConfig{URL: s.cfg.CallbackBaseURL + "/push/" + taskID}
	}
	// A per-task token lets the callback verify the push really came from the
	// A2A server we sent the task to (A2A-Notification-Token).
	if push != nil {
		push.Token = taskID
	}

	cli := s.newAI(endpoint)
	res, err := cli.SendMessage(ctx, prompt, push)
	if err != nil {
		return nil, err
	}

	t := &domain.Task{
		ID:            taskID,
		AgentID:       agentID,
		BoundEndpoint: endpoint,
		State:         res.State,
		Artifacts:     res.Artifacts,
		Messages:      res.Messages,
		CreatorHint:   creatorHint,
		A2ATaskID:     res.A2ATaskID,
		ContextID:     res.ContextID,
		PushConfig:    push,
	}
	s.st.CreateTask(t)
	if push != nil {
		s.st.SetSubscription(&domain.Subscription{TaskID: taskID, CallbackURL: push.URL})
	}
	return &InvokeResult{
		TaskID:      taskID,
		ResourceURI: "agent://" + taskID,
		State:       res.State,
	}, nil
}

// Input forwards input to an input-required task at its bound endpoint
// (PRD §4.4). No owner check (stateless capability token).
func (s *Service) Input(ctx context.Context, taskID, input string) (*domain.Task, error) {
	t, ok := s.st.GetTask(taskID)
	if !ok {
		return nil, taskNotFound()
	}
	if t.Terminal() {
		return nil, domain.NewError(domain.CodeAlreadyTerminal, "task "+taskID+" is already terminal", false)
	}
	if !s.st.EndpointStillValid(t.AgentID, t.BoundEndpoint) {
		return nil, domain.NewError(domain.CodeEndpointGone,
			"bound endpoint "+t.BoundEndpoint+" was removed", false)
	}
	cli := s.newAI(t.BoundEndpoint)
	updated, err := cli.SendInput(ctx, t.A2ATaskID, t.ContextID, input)
	if err != nil {
		return nil, err
	}
	s.st.UpdateTaskState(taskID, updated.State, updated.Artifacts, updated.Messages)
	return updated, nil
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
	if !s.st.EndpointStillValid(t.AgentID, t.BoundEndpoint) {
		return nil, domain.NewError(domain.CodeEndpointGone,
			"bound endpoint "+t.BoundEndpoint+" was removed", false)
	}
	cli := s.newAI(t.BoundEndpoint)
	updated, err := cli.Cancel(ctx, t.A2ATaskID)
	if err != nil {
		return nil, err
	}
	s.st.UpdateTaskState(taskID, updated.State, updated.Artifacts, updated.Messages)
	return updated, nil
}

// ReadResource returns a task snapshot, holding while submitted/working up to
// max_block_time (PRD §5.1–5.3). The hold polls tasks/get (source of truth),
// compares last-seen state to avoid spurious wakes, and listens on ctx.Done()
// so a client disconnect cancels the hold. The registry does not fork a
// goroutine per read.
func (s *Service) ReadResource(ctx context.Context, taskID string) (*domain.Envelope, error) {
	t, ok := s.st.GetTask(taskID)
	if !ok {
		return nil, taskNotFound()
	}

	// Terminal / input-required / auth-required: return immediately.
	if !holdable(t.State) {
		return s.snapshotEnvelope(t), nil
	}

	deadline := time.Now().Add(s.cfg.MaxBlockTime)
	// Poll frequently enough to observe changes within the block window.
	pollStep := s.cfg.MaxBlockTime / 4
	if pollStep > 500*time.Millisecond {
		pollStep = 500 * time.Millisecond
	}
	if pollStep <= 0 {
		pollStep = 10 * time.Millisecond
	}
	lastState := t.State
	// The notify channel is an in-process hint: a push callback closes it to
	// wake the hold early. Polling tasks/get stays the source of truth, so a
	// push arriving in the ClearWaiter/RegisterWaiter gap is simply dropped and
	// covered by the next poll (documented tradeoff, PRD §5.4).
	notify := s.st.RegisterWaiter(t.ID)
	defer s.st.ClearWaiter(t.ID)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return s.snapshotEnvelope(t), nil
		}
		step := remaining
		if step > pollStep {
			step = pollStep
		}
		select {
		case <-ctx.Done():
			return nil, domain.NewError("request_canceled",
				"resource read canceled: "+ctx.Err().Error(), true)
		case <-notify:
			// Push callback woke us: re-poll immediately (source of truth).
			notify = s.st.RegisterWaiter(t.ID)
		case <-time.After(step):
		}

		updated, err := s.poll(ctx, t)
		if err != nil {
			return nil, err
		}
		if updated.State != lastState {
			return s.snapshotEnvelope(updated), nil
		}
		t = updated
	}
}

// poll fetches the current task state from the bound endpoint.
func (s *Service) poll(ctx context.Context, t *domain.Task) (*domain.Task, error) {
	if !s.st.EndpointStillValid(t.AgentID, t.BoundEndpoint) {
		return nil, domain.NewError(domain.CodeEndpointGone,
			"bound endpoint "+t.BoundEndpoint+" was removed", false)
	}
	cli := s.newAI(t.BoundEndpoint)
	updated, err := cli.GetTask(ctx, t.A2ATaskID)
	if err != nil {
		return nil, err
	}
	s.st.UpdateTaskState(t.ID, updated.State, updated.Artifacts, updated.Messages)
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

func (s *Service) snapshotEnvelope(t *domain.Task) *domain.Envelope {
	return &domain.Envelope{
		State:     t.State,
		Message:   "task " + t.ID + " state " + t.State.String(),
		Artifacts: t.Artifacts,
		Messages:  t.Messages,
		UpdatedAt: t.LastActivityAt.UTC().Format(time.RFC3339),
	}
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
