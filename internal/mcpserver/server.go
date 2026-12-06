// Package mcpserver exposes the registry to LLM runtimes over MCP.
//
// Tools: search_agents, invoke_agent, input_prompt, cancel_task.
// Resource template: agent://{task_id} (application/json) with a bounded hold
// while the task is submitted/working (PRD §4, §5).
package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tsai-danny/agent-registry-go/internal/domain"
	"github.com/tsai-danny/agent-registry-go/internal/service"
)

// Server wraps an MCP server bound to the registry service.
type Server struct {
	mcp *mcp.Server
	svc *service.Service
}

// New builds the MCP server with all tools and the resource template.
func New(svc *service.Service) *Server {
	s := &Server{mcp: mcp.NewServer(&mcp.Implementation{
		Name:    "agent-registry",
		Version: "1.0.0",
	}, nil), svc: svc}
	s.registerTools()
	s.registerResource()
	return s
}

// MCPServer returns the underlying *mcp.Server for transport wiring.
func (s *Server) MCPServer() *mcp.Server { return s.mcp }

// --- tool input/output types ---

type searchInput struct {
	Prompt string `json:"prompt" jsonschema:"Natural-language description of the task to route to an agent."`
}

type searchOutput struct {
	Candidates  []service.Candidate `json:"candidates"`
	NoGoodMatch bool                `json:"no_good_match,omitempty"`
	// StaleAgents lists agents dropped from the pool because their card
	// refresh kept failing (PRD §3.4); they are reported, not silently lost.
	StaleAgents []string `json:"stale_agents,omitempty"`
	Note        string   `json:"note,omitempty"`
}

type invokeInput struct {
	AgentID     string `json:"agent_id" jsonschema:"The agent id chosen from search_agents."`
	Prompt      string `json:"prompt" jsonschema:"The task prompt to execute."`
	CreatorHint string `json:"creator_hint,omitempty" jsonschema:"Optional audit/quota hint; not validated."`
	PushURL     string `json:"push_url,omitempty" jsonschema:"Optional push notification callback URL (hint only)."`
}

type invokeOutput struct {
	TaskID      string `json:"task_id,omitempty"`
	ResourceURI string `json:"resource_uri,omitempty"`
	State       string `json:"state"`
	// Messages carries the agent's reply when it answered with a Message
	// instead of a Task (no task id is issued in that case).
	Messages  any    `json:"messages,omitempty"`
	IsMessage bool   `json:"is_message,omitempty"`
	Note      string `json:"note,omitempty"`
}

type inputInput struct {
	TaskID string `json:"task_id" jsonschema:"The task id (from invoke_agent)."`
	Input  string `json:"input" jsonschema:"The instruction/input to send for an input-required task."`
}

// inputOutput extends the uniform shell with is_message for the message-only
// reply case (PRD §4.4, §13.4).
type inputOutput struct {
	taskOutput
	IsMessage bool   `json:"is_message,omitempty"`
	Note      string `json:"note,omitempty"`
}

type cancelInput struct {
	TaskID string `json:"task_id" jsonschema:"The task id to cancel."`
}

// taskOutput is the uniform tool result shell (PRD §6.1):
// {task_id, state, message, artifacts, messages, updated_at, error?}.
type taskOutput struct {
	TaskID    string            `json:"task_id"`
	State     string            `json:"state"`
	Message   string            `json:"message,omitempty"`
	Artifacts any               `json:"artifacts,omitempty"`
	Messages  any               `json:"messages,omitempty"`
	UpdatedAt string            `json:"updated_at,omitempty"`
	Error     *domain.ErrorInfo `json:"error,omitempty"`
}

// taskOutputOf builds the uniform shell from a task observation.
func taskOutputOf(taskID string, t *domain.Task) taskOutput {
	out := taskOutput{
		TaskID:    taskID,
		State:     t.State.String(),
		Artifacts: t.Artifacts,
		Messages:  t.Messages,
	}
	if !t.StatusUpdatedAt.IsZero() {
		out.UpdatedAt = t.StatusUpdatedAt.UTC().Format(time.RFC3339)
	}
	return out
}

func (s *Server) registerTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: "search_agents",
		Description: "Find agents that can handle a task described in natural language. " +
			"Returns an ordered candidate list (index 0 is best). The caller LLM decides " +
			"whether a returned agent id/description is suitable. Returns no_good_match " +
			"when nothing fits; do not expect exactly k results.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in searchInput) (*mcp.CallToolResult, searchOutput, error) {
		res, err := s.svc.Search(ctx, in.Prompt)
		if err != nil {
			return toolErr(err), searchOutput{}, nil
		}
		out := searchOutput{Candidates: res.Candidates, NoGoodMatch: res.NoGoodMatch, StaleAgents: res.StaleAgents}
		if res.NoGoodMatch {
			out.Note = "no suitable agent found; try rephrasing the prompt"
		}
		if len(res.StaleAgents) > 0 {
			out.Note = "some agents were skipped because their card refresh kept failing (stale_agents)"
		}
		return nil, out, nil
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: "invoke_agent",
		Description: "Submit a task prompt to the chosen agent and create an A2A task. " +
			"Returns a task id and an MCP resource URI (agent://{task_id}) to poll for state. " +
			"If the agent answers directly with a message (is_message=true), no task is created " +
			"and the reply is returned inline. " +
			"Failures are returned verbatim (endpoint_unavailable etc.); the registry does not " +
			"switch endpoints or retry — decide whether to try another agent via search_agents.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in invokeInput) (*mcp.CallToolResult, invokeOutput, error) {
		res, err := s.svc.Invoke(ctx, in.AgentID, in.Prompt, in.CreatorHint, in.PushURL)
		if err != nil {
			return toolErr(err), invokeOutput{}, nil
		}
		out := invokeOutput{TaskID: res.TaskID, ResourceURI: res.ResourceURI, State: res.State.String()}
		if res.IsMessage {
			out.IsMessage = true
			out.Messages = res.Messages
			out.Note = "agent replied directly with a message; no task was created"
		}
		return nil, out, nil
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: "input_prompt",
		Description: "When a task is in the input-required state, provide the requested input/instruction. " +
			"Routes back to the task's bound endpoint. The task id is a capability token; any client " +
			"holding it may operate the task (no owner check).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in inputInput) (*mcp.CallToolResult, inputOutput, error) {
		res, err := s.svc.Input(ctx, in.TaskID, in.Input)
		if err != nil {
			return toolErr(err), inputOutput{}, nil
		}
		out := inputOutput{taskOutput: taskOutputOf(in.TaskID, res.Task)}
		if res.IsMessage {
			out.IsMessage = true
			out.Note = "agent replied directly with a message; the task keeps its last observed state"
		}
		return nil, out, nil
	})

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: "cancel_task",
		Description: "Cancel a task. You MUST call this proactively to terminate a task when: " +
			"it is no longer needed, the agent returned input-required but you decide to abandon it, " +
			"or the endpoint is unrecoverably failing. The registry never auto-terminates; timing is " +
			"your decision. Cancelling an already-terminal task is idempotent (already_terminal).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in cancelInput) (*mcp.CallToolResult, taskOutput, error) {
		t, err := s.svc.Cancel(ctx, in.TaskID)
		if err != nil {
			return toolErr(err), taskOutput{}, nil
		}
		return nil, taskOutputOf(in.TaskID, t), nil
	})
}

func (s *Server) registerResource() {
	s.mcp.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: "agent://{task_id}",
		Name:        "agent_task",
		Title:       "A2A Task State",
		MIMEType:    "application/json",
		Description: "Read an A2A task's state. While the task is submitted/working the read holds " +
			"(up to ~30s) until the state changes, then returns a snapshot; terminal states " +
			"(completed/failed/canceled/rejected) mean the task is finished. Schema: " +
			"{state, artifacts[], messages[], updated_at}.",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		taskID := taskIDFromURI(req.Params.URI)
		env, err := s.svc.ReadResource(ctx, taskID)
		if err != nil {
			// Surface registry errors as JSON content so the LLM can self-correct.
			if re, ok := err.(*domain.RegistryError); ok {
				return jsonResult(req.Params.URI, re.Envelope())
			}
			return nil, err
		}
		return jsonResult(req.Params.URI, env)
	})
}

// taskIDFromURI extracts the {task_id} segment from agent://{task_id}.
func taskIDFromURI(uri string) string {
	const prefix = "agent://"
	if len(uri) > len(prefix) && uri[:len(prefix)] == prefix {
		return uri[len(prefix):]
	}
	return strings.TrimPrefix(uri, prefix)
}

// jsonResult marshals v to a JSON text resource.
func jsonResult(uri string, v any) (*mcp.ReadResourceResult, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return &mcp.ReadResourceResult{
		Contents: []*mcp.ResourceContents{{
			URI:      uri,
			MIMEType: "application/json",
			Text:     string(b),
		}},
	}, nil
}

// toolErr converts a registry error into an MCP tool error result so the LLM
// sees the error envelope and can self-correct (PRD §6.1).
func toolErr(err error) *mcp.CallToolResult {
	var env *domain.Envelope
	if re, ok := err.(*domain.RegistryError); ok {
		env = re.Envelope()
	} else {
		env = &domain.Envelope{
			Message: err.Error(),
			Error:   &domain.ErrorInfo{Code: "internal_error", Message: err.Error(), Retryable: true},
		}
	}
	b, _ := json.Marshal(env)
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(b)}},
		IsError: true,
	}
}
