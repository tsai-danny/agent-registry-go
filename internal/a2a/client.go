// Package a2a wraps the A2A client for task orchestration.
//
// The registry forwards A2A state and errors verbatim (PRD §4.3, §6.1): it does
// not switch endpoints, retry, or synthesize choices on failure. Round-robin
// endpoint selection happens once, at task creation; the chosen endpoint is
// bound to the task for all later read/input/cancel calls (PRD §3.3).
package a2a

import (
	"context"
	"errors"
	"sync"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/google/uuid"

	"github.com/tsai-danny/agent-registry-go/internal/domain"
)

// Clients caches one a2aclient per endpoint so repeated read/poll calls reuse
// the connection instead of re-dialing (PRD §5.2).
type Clients struct {
	mu      sync.Mutex
	clients map[string]*a2aclient.Client
}

// NewClients creates an empty cache.
func NewClients() *Clients {
	return &Clients{clients: make(map[string]*a2aclient.Client)}
}

// Get returns a cached client for endpoint, dialing once if needed.
func (c *Clients) Get(ctx context.Context, endpoint string) (*a2aclient.Client, error) {
	c.mu.Lock()
	if cli, ok := c.clients[endpoint]; ok {
		c.mu.Unlock()
		return cli, nil
	}
	c.mu.Unlock()

	iface := a2a.NewAgentInterface(endpoint, a2a.TransportProtocolJSONRPC)
	cli, err := a2aclient.NewFromEndpoints(ctx, []*a2a.AgentInterface{iface})
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	if existing, ok := c.clients[endpoint]; ok {
		c.mu.Unlock()
		_ = cli.Destroy()
		return existing, nil
	}
	c.clients[endpoint] = cli
	c.mu.Unlock()
	return cli, nil
}

// Close destroys all cached clients.
func (c *Clients) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, cli := range c.clients {
		_ = cli.Destroy()
	}
	c.clients = make(map[string]*a2aclient.Client)
}

// Client talks to a single A2A endpoint.
type Client struct {
	endpoint string
	shared   *Clients
}

// New binds to an endpoint URL (JSON-RPC transport) with its own connection.
func New(endpoint string) *Client { return &Client{endpoint: endpoint} }

// NewShared binds to an endpoint using a shared client cache.
func NewShared(endpoint string, shared *Clients) *Client {
	return &Client{endpoint: endpoint, shared: shared}
}

// Endpoint returns the bound endpoint.
func (c *Client) Endpoint() string { return c.endpoint }

// dial returns a client for the endpoint and whether it is shared (callers must
// not Destroy a shared client).
func (c *Client) dial(ctx context.Context) (*a2aclient.Client, bool, error) {
	if c.shared != nil {
		cli, err := c.shared.Get(ctx, c.endpoint)
		return cli, true, err
	}
	iface := a2a.NewAgentInterface(c.endpoint, a2a.TransportProtocolJSONRPC)
	cli, err := a2aclient.NewFromEndpoints(ctx, []*a2a.AgentInterface{iface})
	if err != nil {
		return nil, false, err
	}
	return cli, false, nil
}

// CreateResult is the outcome of SendMessage.
type CreateResult struct {
	A2ATaskID a2a.TaskID
	ContextID string
	State     a2a.TaskState
	Artifacts []*a2a.Artifact
	Messages  []*a2a.Message
	// Message is true when the agent replied with a Message (not a Task).
	IsMessage bool
}

// SendMessage submits a prompt as a new task to the bound endpoint.
// Transport/connection failures map to endpoint_unavailable (retryable);
// A2A-level errors are forwarded as-is (PRD §4.3).
func (c *Client) SendMessage(ctx context.Context, prompt string, push *a2a.PushConfig) (*CreateResult, error) {
	cli, shared, err := c.dial(ctx)
	if err != nil {
		return nil, endpointErr(c.endpoint, err)
	}
	if !shared {
		defer cli.Destroy()
	}

	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(prompt))
	req := &a2a.SendMessageRequest{
		Message: msg,
		Config:  &a2a.SendMessageConfig{},
	}
	if push != nil {
		req.Config.PushConfig = push
	}

	res, err := cli.SendMessage(ctx, req)
	if err != nil {
		return nil, forwardErr(c.endpoint, err)
	}

	switch v := res.(type) {
	case *a2a.Task:
		return &CreateResult{
			A2ATaskID: v.ID,
			ContextID: v.ContextID,
			State:     v.Status.State,
			Artifacts: v.Artifacts,
			Messages:  v.History,
		}, nil
	case *a2a.Message:
		return &CreateResult{
			State:     a2a.TaskStateCompleted,
			Messages:  []*a2a.Message{v},
			IsMessage: true,
		}, nil
	default:
		return nil, domain.NewError(domain.CodeEndpointUnavailable,
			"agent returned an unexpected result type", true)
	}
}

// GetTask polls the task state (source of truth, PRD §5.2).
func (c *Client) GetTask(ctx context.Context, taskID a2a.TaskID) (*domain.Task, error) {
	cli, shared, err := c.dial(ctx)
	if err != nil {
		return nil, endpointErr(c.endpoint, err)
	}
	if !shared {
		defer cli.Destroy()
	}

	t, err := cli.GetTask(ctx, &a2a.GetTaskRequest{ID: taskID})
	if err != nil {
		return nil, forwardErr(c.endpoint, err)
	}
	return &domain.Task{
		A2ATaskID: t.ID,
		ContextID: t.ContextID,
		State:     t.Status.State,
		Artifacts: t.Artifacts,
		Messages:  t.History,
	}, nil
}

// SendInput forwards input for an input-required task to the bound endpoint.
func (c *Client) SendInput(ctx context.Context, taskID a2a.TaskID, contextID, input string) (*domain.Task, error) {
	cli, shared, err := c.dial(ctx)
	if err != nil {
		return nil, endpointErr(c.endpoint, err)
	}
	if !shared {
		defer cli.Destroy()
	}

	msg := a2a.NewMessageForTask(a2a.MessageRoleUser, taskInfo{taskID, contextID}, a2a.NewTextPart(input))
	res, err := cli.SendMessage(ctx, &a2a.SendMessageRequest{Message: msg})
	if err != nil {
		return nil, forwardErr(c.endpoint, err)
	}
	if t, ok := res.(*a2a.Task); ok {
		return &domain.Task{
			A2ATaskID: t.ID,
			ContextID: t.ContextID,
			State:     t.Status.State,
			Artifacts: t.Artifacts,
			Messages:  t.History,
		}, nil
	}
	return &domain.Task{State: a2a.TaskStateWorking}, nil
}

// Cancel cancels the task at the bound endpoint.
func (c *Client) Cancel(ctx context.Context, taskID a2a.TaskID) (*domain.Task, error) {
	cli, shared, err := c.dial(ctx)
	if err != nil {
		return nil, endpointErr(c.endpoint, err)
	}
	if !shared {
		defer cli.Destroy()
	}

	t, err := cli.CancelTask(ctx, &a2a.CancelTaskRequest{ID: taskID})
	if err != nil {
		return nil, forwardErr(c.endpoint, err)
	}
	return &domain.Task{
		A2ATaskID: t.ID,
		ContextID: t.ContextID,
		State:     t.Status.State,
		Artifacts: t.Artifacts,
		Messages:  t.History,
	}, nil
}

// taskInfo adapts a task/context id to a2a.TaskInfoProvider for NewMessageForTask.
type taskInfo struct {
	id        a2a.TaskID
	contextID string
}

func (t taskInfo) TaskInfo() a2a.TaskInfo {
	return a2a.TaskInfo{TaskID: t.id, ContextID: t.contextID}
}

// NewTaskID returns a non-enumerable registry task id (UUIDv7, PRD §7.2/§10).
func NewTaskID() string { return uuid.Must(uuid.NewV7()).String() }

// endpointErr maps a dial/connection failure to endpoint_unavailable.
func endpointErr(endpoint string, err error) error {
	return domain.NewError(domain.CodeEndpointUnavailable,
		"cannot connect to endpoint "+endpoint+": "+err.Error(), true)
}

// forwardErr forwards A2A/transport errors. The original A2A error is preserved
// verbatim in the envelope message (PRD §6.1); the registry only classifies the
// error code. A missing task maps to task_not_found; a not-cancelable terminal
// maps to already_terminal; others map to endpoint_unavailable (retryable).
func forwardErr(endpoint string, err error) error {
	switch {
	case errors.Is(err, a2a.ErrTaskNotFound):
		return domain.NewError(domain.CodeTaskNotFound, "task not found at endpoint: "+err.Error(), false)
	case errors.Is(err, a2a.ErrTaskNotCancelable):
		return domain.NewError(domain.CodeAlreadyTerminal, "task is already terminal: "+err.Error(), false)
	default:
		return domain.NewError(domain.CodeEndpointUnavailable,
			"endpoint "+endpoint+" error: "+err.Error(), true)
	}
}
