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
