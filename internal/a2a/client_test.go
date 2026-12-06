package a2a

import (
	"errors"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/tsai-danny/agent-registry-go/internal/domain"
)

func code(err error) string {
	re, ok := err.(*domain.RegistryError)
	if !ok {
		return ""
	}
	return re.Code
}

func TestEndpointErr(t *testing.T) {
	err := endpointErr("http://x", errors.New("dial fail"))
	if code(err) != domain.CodeEndpointUnavailable {
		t.Fatalf("expected endpoint_unavailable, got %v", err)
	}
	re := err.(*domain.RegistryError)
	if !re.Retryable {
		t.Fatal("endpoint_unavailable should be retryable")
	}
}

func TestForwardErrTaskNotFound(t *testing.T) {
	err := forwardErr("http://x", a2a.ErrTaskNotFound)
	if code(err) != domain.CodeTaskNotFound {
		t.Fatalf("expected task_not_found, got %v", err)
	}
}

func TestForwardErrNotCancelable(t *testing.T) {
	err := forwardErr("http://x", a2a.ErrTaskNotCancelable)
	if code(err) != domain.CodeAlreadyTerminal {
		t.Fatalf("expected already_terminal, got %v", err)
	}
}

func TestForwardErrGenericPreservesMessage(t *testing.T) {
	orig := errors.New("boom")
	err := forwardErr("http://x", orig)
	if code(err) != domain.CodeEndpointUnavailable {
		t.Fatalf("expected endpoint_unavailable, got %v", err)
	}
	if !contains(err.Error(), "boom") {
		t.Fatalf("expected original error text preserved, got %q", err.Error())
	}
}

// TestForwardErrA2AErrorIsNotRetryable guards PRD §4.3: an A2A-level error must
// not be collapsed into a retryable endpoint_unavailable.
func TestForwardErrA2AErrorIsNotRetryable(t *testing.T) {
	for _, sentinel := range []error{
		a2a.ErrUnauthenticated,
		a2a.ErrUnauthorized,
		a2a.ErrUnsupportedOperation,
		a2a.ErrVersionNotSupported,
		a2a.ErrPushNotificationNotSupported,
		a2a.ErrInvalidAgentResponse,
		a2a.ErrServerError,
	} {
		err := forwardErr("http://x", sentinel)
		re, ok := err.(*domain.RegistryError)
		if !ok || re.Code != domain.CodeAgentError || re.Retryable {
			t.Fatalf("%v: expected non-retryable agent_error, got %v", sentinel, err)
		}
		if !contains(re.Message, a2a.ErrorReason(sentinel)) {
			t.Fatalf("%v: expected the A2A reason in the message, got %q", sentinel, re.Message)
		}
	}
}

func TestNewTaskIDNonEmpty(t *testing.T) {
	if NewTaskID() == "" || NewTaskID() == NewTaskID() {
		t.Fatal("task id must be non-empty and unique")
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
