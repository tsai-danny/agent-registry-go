// Package domain defines the core data model and error contract for the Agent
// Registry. Types mirror PRD §9; error codes mirror PRD §6.3.
package domain

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

// Agent is a registered A2A agent with its cached card and endpoint list.
type Agent struct {
	// ID is the manually assigned, case-sensitive agent id ([A-Za-z0-9._-]).
	ID string
	// Endpoints are homogeneous, interchangeable endpoints used for RR.
	Endpoints []string
	// Card is the cached A2A agent card.
	Card *a2a.AgentCard
	// LastRefreshedAt is the last successful card refresh time.
	LastRefreshedAt time.Time
	// Stale marks consecutive refresh failures.
	Stale bool
	// RefreshFailCount is the consecutive refresh failure counter.
	RefreshFailCount int
	// DeletedAt is the tombstone time; non-zero means deleted, refuse reuse.
	DeletedAt time.Time
}

// Active reports whether the agent is registered (not tombstoned).
func (a *Agent) Active() bool { return a.DeletedAt.IsZero() }

// Task is a single A2A task bound to one endpoint at creation time.
type Task struct {
	// ID is the non-enumerable capability token (UUIDv7/ULID).
	ID string
	// AgentID is the owning agent id.
	AgentID string
	// BoundEndpoint is the endpoint selected at creation; later calls route here.
	BoundEndpoint string
	// State is the last observed A2A state (forwarded as-is).
	State a2a.TaskState
	// Artifacts are the A2A artifacts.
	Artifacts []*a2a.Artifact
	// Messages are the most recent messages.
	Messages []*a2a.Message
	// LastActivityAt is updated on create/read/input/cancel for GC.
	LastActivityAt time.Time
	// StatusUpdatedAt is the A2A status timestamp (when the task state last
	// changed upstream); it backs the envelope's updated_at and the
	// spurious-wake comparison (PRD §5.2, §5.5). Zero if the server omits it.
	StatusUpdatedAt time.Time
	// CreatedAt is the creation time; max-lifetime start.
	CreatedAt time.Time
	// PushConfig is the optional push callback URL.
	PushConfig *a2a.PushConfig
	// CreatorHint is an unvalidated audit/quota hint.
	CreatorHint string
	// A2ATaskID is the upstream A2A task id (may differ from registry ID).
	A2ATaskID a2a.TaskID
	// ContextID is the upstream A2A context id.
	ContextID string
	// Expired marks a task GC'd by lifetime/idle expiry.
	Expired bool
}

// Terminal reports whether the state is terminal (immutable).
func (t *Task) Terminal() bool { return t.State.Terminal() }

// Subscription tracks the last seen state for spurious-wake protection.
type Subscription struct {
	TaskID      string
	CallbackURL string
	// PushToken is the per-task crypto-random bearer token handed to the A2A
	// server via PushConfig.Auth; the callback must echo it (PRD §5.4). Never
	// logged.
	PushToken string
	// LastSeenState and LastSeenUpdateAt are the spurious-wake guard: a hold
	// only returns when either changed (PRD §5.2).
	LastSeenState    a2a.TaskState
	LastSeenUpdateAt time.Time
}

// Error codes (PRD §6.3).
const (
	CodeEndpointUnavailable = "endpoint_unavailable"
	CodeEndpointGone        = "endpoint_gone"
	CodeAgentStale          = "agent_stale"
	CodeTaskNotFound        = "task_not_found"
	CodeAlreadyTerminal     = "already_terminal"
	CodeDecisionUnavailable = "decision_unavailable"
	CodeNoGoodMatch         = "no_good_match"
	CodeAlreadyExists       = "already_exists"
	// CodeInvalidAgentID is a registration validation failure (bad charset),
	// distinct from a conflict (PRD §3.2).
	CodeInvalidAgentID = "invalid_agent_id"
	// CodeAgentNotFound is returned when an agent id does not exist or was
	// tombstoned; distinct from CodeTaskNotFound (tasks) so REST/MCP callers
	// are not misled.
	CodeAgentNotFound = "agent_not_found"
	// CodeAuthRequired marks an auth-required task snapshot: the registry
	// cannot handle it and no tool can resolve it (PRD §6.2).
	CodeAuthRequired = "auth_required"
	// CodeRequestCanceled marks a client-disconnected hold (PRD §5.2).
	CodeRequestCanceled = "request_canceled"
	// CodeInternalError marks an unexpected registry-side failure (PRD §13.3).
	CodeInternalError = "internal_error"
	// CodeAgentError marks an A2A-layer error forwarded from the agent that is
	// neither task_not_found nor not-cancelable (PRD §4.3, §13.3).
	CodeAgentError = "agent_error"
)

// KnownCodes is the full set of error codes the registry may emit. It mirrors
// the PRD §6.3 table plus documented additions; codes_test.go enforces that
// every emitted code stays listed here (and in the PRD).
var KnownCodes = map[string]bool{
	CodeEndpointUnavailable: true,
	CodeEndpointGone:        true,
	CodeAgentStale:          true,
	CodeTaskNotFound:        true,
	CodeAlreadyTerminal:     true,
	CodeDecisionUnavailable: true,
	CodeNoGoodMatch:         true,
	CodeAlreadyExists:       true,
	CodeInvalidAgentID:      true,
	CodeAgentNotFound:       true,
	CodeAuthRequired:        true,
	CodeRequestCanceled:     true,
	CodeInternalError:       true,
	CodeAgentError:          true,
	// Transport-level codes used by the registration API and MCP layer.
	"method_not_allowed": true,
	"bad_request":        true,
	"unauthorized":       true,
}

// Envelope is the uniform error/response shell (PRD §6.1):
// {state, message, artifacts, messages, updated_at, error?}.
type Envelope struct {
	State     a2a.TaskState   `json:"state,omitempty"`
	Message   string          `json:"message"`
	Artifacts []*a2a.Artifact `json:"artifacts,omitempty"`
	Messages  []*a2a.Message  `json:"messages,omitempty"`
	UpdatedAt string          `json:"updated_at,omitempty"`
	Error     *ErrorInfo      `json:"error,omitempty"`
}

// ErrorInfo carries a machine-readable error code plus retry hint.
type ErrorInfo struct {
	Code      string `json:"error_code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

// RegistryError is an error that renders to an Envelope with a code + retryable.
type RegistryError struct {
	Code      string
	Message   string
	Retryable bool
	State     a2a.TaskState
}

func (e *RegistryError) Error() string { return e.Message }

// NewPushToken returns a crypto-random token used to authenticate an A2A push
// callback for one task (PRD §5.4). It is never logged.
func NewPushToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// ConstantTimeEqual compares a secret against an untrusted value without
// leaking length-dependent timing (beyond the length check).
func ConstantTimeEqual(secret, got string) bool {
	if secret == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(secret), []byte(got)) == 1
}

// NewError builds a RegistryError.
func NewError(code, msg string, retryable bool) *RegistryError {
	return &RegistryError{Code: code, Message: msg, Retryable: retryable}
}

// Envelope converts the error to the uniform shell.
func (e *RegistryError) Envelope() *Envelope {
	return &Envelope{
		State:   e.State,
		Message: e.Message,
		Error: &ErrorInfo{
			Code:      e.Code,
			Message:   e.Message,
			Retryable: e.Retryable,
		},
	}
}
