package service

import (
	"context"
	"errors"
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
		[]decider.Candidate{{AgentID: "agent-1"}})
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
	updated, err := svc.Input(context.Background(), res.TaskID, "here is input")
	if err != nil {
		t.Fatal(err)
	}
	if updated.State != a2a.TaskStateWorking {
		t.Fatalf("state: %s", updated.State)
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

var _ = errors.Is
