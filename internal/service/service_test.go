package service

import (
	"context"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"

	a2aclient "github.com/tsai-danny/agent-registry-go/internal/a2a"
	"github.com/tsai-danny/agent-registry-go/internal/config"
	"github.com/tsai-danny/agent-registry-go/internal/domain"
	"github.com/tsai-danny/agent-registry-go/internal/store"
	decider "github.com/tsai-danny/agent-registry-go/internal/sysone"
)

// fakeDecider returns a fixed ranking.
type fakeDecider struct {
	ranked []decider.Candidate
	err    error
}

func (f *fakeDecider) Decide(ctx context.Context, prompt string, opts []decider.Option) ([]decider.Candidate, error) {
	return f.ranked, f.err
}

// fakeAI is an in-memory A2A client for tests.
type fakeAI struct {
	endpoint    string
	sendResult  *a2aclient.CreateResult
	sendErr     error
	getState    a2a.TaskState
	getErr      error
	cancelState a2a.TaskState
	cancelErr   error
	inputState  a2a.TaskState
	inputErr    error
}

func (f *fakeAI) Endpoint() string { return f.endpoint }
func (f *fakeAI) SendMessage(ctx context.Context, prompt string, push *a2a.PushConfig) (*a2aclient.CreateResult, error) {
	return f.sendResult, f.sendErr
}
func (f *fakeAI) GetTask(ctx context.Context, id a2a.TaskID) (*domain.Task, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	return &domain.Task{A2ATaskID: id, State: f.getState}, nil
}
func (f *fakeAI) SendInput(ctx context.Context, id a2a.TaskID, contextID, input string) (*domain.Task, error) {
	if f.inputErr != nil {
		return nil, f.inputErr
	}
	return &domain.Task{A2ATaskID: id, State: f.inputState}, nil
}
func (f *fakeAI) Cancel(ctx context.Context, id a2a.TaskID) (*domain.Task, error) {
	if f.cancelErr != nil {
		return nil, f.cancelErr
	}
	return &domain.Task{A2ATaskID: id, State: f.cancelState}, nil
}

func testCfg() config.Config {
	return config.Config{
		CardCacheTTL:       time.Hour,
		SearchTopK:         3,
		MaxBlockTime:       50 * time.Millisecond,
		StaleFailThreshold: 3,
	}
}

func newTestService(t *testing.T, ai A2AFactory, ranked []decider.Candidate) *Service {
	t.Helper()
	st := store.New(func(ctx context.Context, e string) (*a2a.AgentCard, error) {
		return &a2a.AgentCard{Name: "c", Description: "desc"}, nil
	}, store.StoreConfig{CardCacheTTL: time.Hour, StaleFailThreshold: 3})
	if _, err := st.Register(context.Background(), "agent-1", []string{"http://a"}); err != nil {
		t.Fatal(err)
	}
	return NewWithA2A(st, testCfg(), &fakeDecider{ranked: ranked}, ai)
}

func TestSearchOrdered(t *testing.T) {
	svc := newTestService(t, func(e string) A2AClient { return &fakeAI{endpoint: e} },
		[]decider.Candidate{{AgentID: "agent-1", Score: 0.9}})
	res, err := svc.Search(context.Background(), "do something")
	if err != nil {
		t.Fatal(err)
	}
	if res.NoGoodMatch || len(res.Candidates) != 1 || res.Candidates[0].AgentID != "agent-1" {
		t.Fatalf("unexpected: %+v", res)
	}
}

func TestSearchNoAgents(t *testing.T) {
	st := store.New(nil, store.StoreConfig{CardCacheTTL: time.Hour, StaleFailThreshold: 3})
	svc := NewWithA2A(st, testCfg(), &fakeDecider{}, func(e string) A2AClient { return &fakeAI{} })
	res, err := svc.Search(context.Background(), "x")
	if err != nil {
		t.Fatal(err)
	}
	if !res.NoGoodMatch {
		t.Fatal("expected no_good_match")
	}
}

func TestInvokeBindsEndpoint(t *testing.T) {
	ai := &fakeAI{sendResult: &a2aclient.CreateResult{A2ATaskID: "up-1", State: a2a.TaskStateWorking}}
	svc := newTestService(t, func(e string) A2AClient { ai.endpoint = e; return ai }, nil)
	res, err := svc.Invoke(context.Background(), "agent-1", "hi", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.ResourceURI != "agent://"+res.TaskID {
		t.Fatalf("uri: %s", res.ResourceURI)
	}
	if ai.endpoint != "http://a" {
		t.Fatalf("endpoint not bound: %s", ai.endpoint)
	}
}

func TestInvokeForwardsError(t *testing.T) {
	ai := &fakeAI{sendErr: domain.NewError(domain.CodeEndpointUnavailable, "boom", true)}
	svc := newTestService(t, func(e string) A2AClient { return ai }, nil)
	_, err := svc.Invoke(context.Background(), "agent-1", "hi", "", "")
	re, ok := err.(*domain.RegistryError)
	if !ok || re.Code != domain.CodeEndpointUnavailable || !re.Retryable {
		t.Fatalf("expected forwarded endpoint_unavailable: %v", err)
	}
}

func TestInvokeUnknownAgent(t *testing.T) {
	svc := newTestService(t, func(e string) A2AClient { return &fakeAI{} }, nil)
	_, err := svc.Invoke(context.Background(), "nope", "hi", "", "")
	if err == nil {
		t.Fatal("expected error for unknown agent")
	}
}

func TestReadResourceReturnsImmediatelyWhenTerminal(t *testing.T) {
	ai := &fakeAI{
		sendResult: &a2aclient.CreateResult{A2ATaskID: "up-1", State: a2a.TaskStateCompleted},
		getState:   a2a.TaskStateCompleted,
	}
	svc := newTestService(t, func(e string) A2AClient { return ai }, nil)
	if _, err := svc.Invoke(context.Background(), "agent-1", "hi", "", ""); err != nil {
		t.Fatal(err)
	}
	// Find the task id.
	var taskID string
	for _, tk := range svc.st.Tasks() {
		taskID = tk.ID
	}
	start := time.Now()
	env, err := svc.ReadResource(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	if env.State != a2a.TaskStateCompleted {
		t.Fatalf("state: %s", env.State)
	}
	if time.Since(start) > 20*time.Millisecond {
		t.Fatal("terminal read should not hold")
	}
}

func TestReadResourceHoldsThenReturnsOnChange(t *testing.T) {
	// First GetTask returns working, then completed.
	ai := &sequenceAI{states: []a2a.TaskState{a2a.TaskStateWorking, a2a.TaskStateCompleted}}
	svc := newTestService(t, func(e string) A2AClient { return ai }, nil)
	res, err := svc.Invoke(context.Background(), "agent-1", "hi", "", "")
	if err != nil {
		t.Fatal(err)
	}
	env, err := svc.ReadResource(context.Background(), res.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if env.State != a2a.TaskStateCompleted {
		t.Fatalf("expected completed after hold, got %s", env.State)
	}
}

func TestReadResourceMaxBlockSnapshot(t *testing.T) {
	// Always working: read should return a still-working snapshot at max block.
	ai := &sequenceAI{states: []a2a.TaskState{a2a.TaskStateWorking}}
	svc := newTestService(t, func(e string) A2AClient { return ai }, nil)
	res, err := svc.Invoke(context.Background(), "agent-1", "hi", "", "")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	env, err := svc.ReadResource(context.Background(), res.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if env.State != a2a.TaskStateWorking {
		t.Fatalf("state: %s", env.State)
	}
	if time.Since(start) < 40*time.Millisecond {
		t.Fatal("expected to hold ~max_block_time")
	}
}

func TestReadResourceNotFound(t *testing.T) {
	svc := newTestService(t, func(e string) A2AClient { return &fakeAI{} }, nil)
	_, err := svc.ReadResource(context.Background(), "missing")
	re, ok := err.(*domain.RegistryError)
	if !ok || re.Code != domain.CodeTaskNotFound {
		t.Fatalf("expected task_not_found: %v", err)
	}
}

func TestReadResourceEnvelopeHasMessagesAndTimestamp(t *testing.T) {
	ai := &fakeAI{
		sendResult: &a2aclient.CreateResult{A2ATaskID: "up-1", State: a2a.TaskStateCompleted},
		getState:   a2a.TaskStateCompleted,
	}
	svc := newTestService(t, func(e string) A2AClient { return ai }, nil)
	res, err := svc.Invoke(context.Background(), "agent-1", "hi", "", "")
	if err != nil {
		t.Fatal(err)
	}
	env, err := svc.ReadResource(context.Background(), res.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if env.UpdatedAt == "" {
		t.Fatal("expected updated_at to be set")
	}
}

func TestCancelTerminalIsIdempotent(t *testing.T) {
	ai := &fakeAI{sendResult: &a2aclient.CreateResult{A2ATaskID: "u", State: a2a.TaskStateCompleted}}
	svc := newTestService(t, func(e string) A2AClient { return ai }, nil)
	res, _ := svc.Invoke(context.Background(), "agent-1", "hi", "", "")
	// Cancel a terminal task: no error, returns task.
	if _, err := svc.Cancel(context.Background(), res.TaskID); err != nil {
		t.Fatalf("cancel terminal should be idempotent: %v", err)
	}
}

func TestInputForwards(t *testing.T) {
	ai := &fakeAI{
		sendResult: &a2aclient.CreateResult{A2ATaskID: "u", State: a2a.TaskStateInputRequired},
		inputState: a2a.TaskStateWorking,
	}
	svc := newTestService(t, func(e string) A2AClient { return ai }, nil)
	res, _ := svc.Invoke(context.Background(), "agent-1", "hi", "", "")
	in, err := svc.Input(context.Background(), res.TaskID, "here is input")
	if err != nil {
		t.Fatal(err)
	}
	if in.Task.State != a2a.TaskStateWorking {
		t.Fatalf("state: %s", in.Task.State)
	}
	if in.IsMessage {
		t.Fatal("task reply must not be flagged is_message")
	}
}

// sequenceAI returns queued states on successive GetTask calls.
type sequenceAI struct {
	states []a2a.TaskState
	idx    int
}

func (s *sequenceAI) Endpoint() string { return "http://a" }
func (s *sequenceAI) SendMessage(ctx context.Context, p string, push *a2a.PushConfig) (*a2aclient.CreateResult, error) {
	st := s.states[0]
	return &a2aclient.CreateResult{A2ATaskID: "u", State: st}, nil
}
func (s *sequenceAI) GetTask(ctx context.Context, id a2a.TaskID) (*domain.Task, error) {
	st := s.states[len(s.states)-1]
	if s.idx < len(s.states) {
		st = s.states[s.idx]
		s.idx++
	}
	return &domain.Task{A2ATaskID: id, State: st}, nil
}
func (s *sequenceAI) SendInput(ctx context.Context, id a2a.TaskID, contextID, in string) (*domain.Task, error) {
	return &domain.Task{A2ATaskID: id, State: a2a.TaskStateWorking}, nil
}
func (s *sequenceAI) Cancel(ctx context.Context, id a2a.TaskID) (*domain.Task, error) {
	return &domain.Task{A2ATaskID: id, State: a2a.TaskStateCanceled}, nil
}

// TestSearchFiltersBeforeTruncating guards PRD §4.1: zero-probability,
// below-threshold, unknown and too-old candidates must not consume a top-k
// slot.
func TestSearchFiltersBeforeTruncating(t *testing.T) {
	svc := newTestService(t, func(e string) A2AClient { return &fakeAI{endpoint: e} },
		[]decider.Candidate{
			{AgentID: "agent-1", Score: 0},   // zero probability: always dropped
			{AgentID: "ghost", Score: 0.9},   // not a registered agent: dropped
			{AgentID: "agent-1", Score: 0.8}, // valid
		})
	res, err := svc.Search(context.Background(), "x")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candidates) != 1 || res.Candidates[0].AgentID != "agent-1" {
		t.Fatalf("expected only the valid candidate, got %+v", res.Candidates)
	}
}

// TestSearchMinScoreThreshold guards the search_min_score knob (PRD §4.1).
func TestSearchMinScoreThreshold(t *testing.T) {
	svc := newTestService(t, func(e string) A2AClient { return &fakeAI{endpoint: e} },
		[]decider.Candidate{{AgentID: "agent-1", Score: 0.2}})
	svc.cfg.SearchMinScore = 0.5
	res, err := svc.Search(context.Background(), "x")
	if err != nil {
		t.Fatal(err)
	}
	if !res.NoGoodMatch || len(res.Candidates) != 0 {
		t.Fatalf("expected no_good_match below threshold, got %+v", res)
	}
}

// TestSearchReportsStaleAgents guards PRD §3.4: stale agents are reported
// instead of being silently dropped.
func TestSearchReportsStaleAgents(t *testing.T) {
	svc := newTestService(t, func(e string) A2AClient { return &fakeAI{endpoint: e} }, nil)
	svc.st.MarkStale("agent-1")
	res, err := svc.Search(context.Background(), "x")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.StaleAgents) != 1 || res.StaleAgents[0] != "agent-1" {
		t.Fatalf("expected stale_agents to list agent-1, got %+v", res)
	}
	if !res.NoGoodMatch {
		t.Fatal("expected no_good_match when every agent is stale")
	}
}

// TestInvokeStaleAgentRefused guards PRD §3.4: invoke_agent refuses a stale
// agent instead of creating a task.
func TestInvokeStaleAgentRefused(t *testing.T) {
	svc := newTestService(t, func(e string) A2AClient { return &fakeAI{} }, nil)
	svc.st.MarkStale("agent-1")
	_, err := svc.Invoke(context.Background(), "agent-1", "hi", "", "")
	re, ok := err.(*domain.RegistryError)
	if !ok || re.Code != domain.CodeAgentStale || !re.Retryable {
		t.Fatalf("expected retryable agent_stale, got %v", err)
	}
}

// TestInputMessageReplyKeepsLastState guards PRD §4.4: a Message-only reply
// must not fabricate a state.
func TestInputMessageReplyKeepsLastState(t *testing.T) {
	ai := &fakeAI{
		sendResult: &a2aclient.CreateResult{A2ATaskID: "u", State: a2a.TaskStateInputRequired},
		inputState: a2a.TaskStateUnspecified,
	}
	svc := newTestService(t, func(e string) A2AClient { return ai }, nil)
	res, err := svc.Invoke(context.Background(), "agent-1", "hi", "", "")
	if err != nil {
		t.Fatal(err)
	}
	in, err := svc.Input(context.Background(), res.TaskID, "here")
	if err != nil {
		t.Fatal(err)
	}
	if in.Task.State != a2a.TaskStateInputRequired {
		t.Fatalf("expected last observed state input-required, got %q", in.Task.State)
	}
	if !in.IsMessage {
		t.Fatal("message-only reply must be flagged is_message (PRD §4.4)")
	}
}

// TestReadResourceToleratesTransientPollError guards PRD §5.2: a retryable
// poll failure keeps the hold alive and is reported on the final snapshot.
func TestReadResourceToleratesTransientPollError(t *testing.T) {
	ai := &flakyAI{
		sendState: a2a.TaskStateWorking,
		getErr:    domain.NewError(domain.CodeEndpointUnavailable, "temporary", true),
	}
	svc := newTestService(t, func(e string) A2AClient { return ai }, nil)
	res, err := svc.Invoke(context.Background(), "agent-1", "hi", "", "")
	if err != nil {
		t.Fatal(err)
	}
	env, err := svc.ReadResource(context.Background(), res.TaskID)
	if err != nil {
		t.Fatalf("transient poll errors must not abort the hold: %v", err)
	}
	if env.State != a2a.TaskStateWorking {
		t.Fatalf("expected last known state, got %q", env.State)
	}
	if env.Error == nil || env.Error.Code != domain.CodeEndpointUnavailable {
		t.Fatalf("expected the last poll error on the snapshot, got %+v", env.Error)
	}
}

// TestReadResourceFailsFastOnNonRetryablePollError guards PRD §5.2: a
// non-retryable poll error (endpoint_gone) ends the hold immediately.
func TestReadResourceFailsFastOnNonRetryablePollError(t *testing.T) {
	ai := &flakyAI{
		sendState: a2a.TaskStateWorking,
		getErr:    domain.NewError(domain.CodeEndpointGone, "gone", false),
	}
	svc := newTestService(t, func(e string) A2AClient { return ai }, nil)
	res, err := svc.Invoke(context.Background(), "agent-1", "hi", "", "")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = svc.ReadResource(context.Background(), res.TaskID)
	re, ok := err.(*domain.RegistryError)
	if !ok || re.Code != domain.CodeEndpointGone {
		t.Fatalf("expected endpoint_gone, got %v", err)
	}
	if time.Since(start) > 40*time.Millisecond {
		t.Fatal("non-retryable poll error must not wait for the deadline")
	}
}

// TestReadResourceUnknownState guards PRD §5.2: an unexpected A2A state is
// reported as internal_error instead of being passed through.
func TestReadResourceUnknownState(t *testing.T) {
	ai := &flakyAI{sendState: a2a.TaskStateWorking, getState: a2a.TaskState("TASK_STATE_BOGUS")}
	svc := newTestService(t, func(e string) A2AClient { return ai }, nil)
	res, err := svc.Invoke(context.Background(), "agent-1", "hi", "", "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.ReadResource(context.Background(), res.TaskID)
	re, ok := err.(*domain.RegistryError)
	if !ok || re.Code != domain.CodeInternalError || re.Retryable {
		t.Fatalf("expected non-retryable internal_error, got %v", err)
	}
}

// flakyAI returns a fixed state on create and a configurable result on poll.
type flakyAI struct {
	sendState a2a.TaskState
	getState  a2a.TaskState
	getErr    error
}

func (f *flakyAI) Endpoint() string { return "http://a" }
func (f *flakyAI) SendMessage(ctx context.Context, p string, push *a2a.PushConfig) (*a2aclient.CreateResult, error) {
	return &a2aclient.CreateResult{A2ATaskID: "u", State: f.sendState}, nil
}
func (f *flakyAI) GetTask(ctx context.Context, id a2a.TaskID) (*domain.Task, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	return &domain.Task{A2ATaskID: id, State: f.getState}, nil
}
func (f *flakyAI) SendInput(ctx context.Context, id a2a.TaskID, contextID, in string) (*domain.Task, error) {
	return &domain.Task{A2ATaskID: id}, nil
}
func (f *flakyAI) Cancel(ctx context.Context, id a2a.TaskID) (*domain.Task, error) {
	return &domain.Task{A2ATaskID: id, State: a2a.TaskStateCanceled}, nil
}
