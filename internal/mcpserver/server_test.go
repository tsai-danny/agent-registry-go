package mcpserver

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	a2aclient "github.com/tsai-danny/agent-registry-go/internal/a2a"
	"github.com/tsai-danny/agent-registry-go/internal/config"
	"github.com/tsai-danny/agent-registry-go/internal/domain"
	"github.com/tsai-danny/agent-registry-go/internal/service"
	"github.com/tsai-danny/agent-registry-go/internal/store"
	decider "github.com/tsai-danny/agent-registry-go/internal/sysone"
)

type stubDecider struct{ ranked []decider.Candidate }

func (s *stubDecider) Decide(ctx context.Context, p string, o []decider.Option) ([]decider.Candidate, error) {
	return s.ranked, nil
}

type stubAI struct {
	sendResult *a2aclient.CreateResult
	getState   a2a.TaskState
}

func (s *stubAI) Endpoint() string { return "http://a" }
func (s *stubAI) SendMessage(ctx context.Context, p string, push *a2a.PushConfig) (*a2aclient.CreateResult, error) {
	return s.sendResult, nil
}
func (s *stubAI) GetTask(ctx context.Context, id a2a.TaskID) (*domain.Task, error) {
	return &domain.Task{A2ATaskID: id, State: s.getState}, nil
}
func (s *stubAI) SendInput(ctx context.Context, id a2a.TaskID, contextID, in string) (*domain.Task, error) {
	return &domain.Task{A2ATaskID: id, State: a2a.TaskStateWorking}, nil
}
func (s *stubAI) Cancel(ctx context.Context, id a2a.TaskID) (*domain.Task, error) {
	return &domain.Task{A2ATaskID: id, State: a2a.TaskStateCanceled}, nil
}

func newTestServer(t *testing.T, ai service.A2AFactory, ranked []decider.Candidate) *Server {
	t.Helper()
	st := store.New(func(ctx context.Context, e string) (*a2a.AgentCard, error) {
		return &a2a.AgentCard{Name: "c", Description: "does things"}, nil
	}, store.StoreConfig{CardCacheTTL: time.Hour, StaleFailThreshold: 3})
	if _, err := st.Register(context.Background(), "agent-1", []string{"http://a"}); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{CardCacheTTL: time.Hour, SearchTopK: 3, MaxBlockTime: 40 * time.Millisecond, StaleFailThreshold: 3}
	svc := service.NewWithA2A(st, cfg, &stubDecider{ranked: ranked}, ai)
	return New(svc)
}

// connect wires an in-memory client to the server.
func connect(t *testing.T, s *Server) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	t1, t2 := mcp.NewInMemoryTransports()
	if _, err := s.MCPServer().Connect(ctx, t1, nil); err != nil {
		t.Fatal(err)
	}
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := c.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func TestSearchTool(t *testing.T) {
	s := newTestServer(t, func(e string) service.A2AClient { return &stubAI{} },
		[]decider.Candidate{{AgentID: "agent-1"}})
	cs := connect(t, s)
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "search_agents",
		Arguments: map[string]any{"prompt": "do something"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("unexpected tool error: %+v", res.Content)
	}
}

func TestInvokeAndReadResource(t *testing.T) {
	ai := &stubAI{
		sendResult: &a2aclient.CreateResult{A2ATaskID: "u", State: a2a.TaskStateCompleted},
		getState:   a2a.TaskStateCompleted,
	}
	s := newTestServer(t, func(e string) service.A2AClient { return ai }, nil)
	cs := connect(t, s)
	ctx := context.Background()

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "invoke_agent",
		Arguments: map[string]any{"agent_id": "agent-1", "prompt": "hi"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("invoke failed: %+v", res.Content)
	}
	out := decodeInvoke(t, res)
	if out.TaskID == "" {
		t.Fatal("no task id")
	}

	rr, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "agent://" + out.TaskID})
	if err != nil {
		t.Fatal(err)
	}
	if len(rr.Contents) != 1 {
		t.Fatalf("contents: %d", len(rr.Contents))
	}
	var env domain.Envelope
	if err := json.Unmarshal([]byte(rr.Contents[0].Text), &env); err != nil {
		t.Fatal(err)
	}
	if env.State != a2a.TaskStateCompleted {
		t.Fatalf("state: %s", env.State)
	}
}

func TestCancelTool(t *testing.T) {
	ai := &stubAI{
		sendResult: &a2aclient.CreateResult{A2ATaskID: "u", State: a2a.TaskStateWorking},
		getState:   a2a.TaskStateWorking,
	}
	s := newTestServer(t, func(e string) service.A2AClient { return ai }, nil)
	cs := connect(t, s)
	ctx := context.Background()
	res, _ := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "invoke_agent",
		Arguments: map[string]any{"agent_id": "agent-1", "prompt": "hi"},
	})
	out := decodeInvoke(t, res)

	cres, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "cancel_task",
		Arguments: map[string]any{"task_id": out.TaskID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if cres.IsError {
		t.Fatalf("cancel failed: %+v", cres.Content)
	}
}

// decodeInvoke re-marshals structured content (a map) into invokeOutput.
func decodeInvoke(t *testing.T, res *mcp.CallToolResult) invokeOutput {
	t.Helper()
	b, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured: %v", err)
	}
	var out invokeOutput
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal invoke output: %v", err)
	}
	return out
}
