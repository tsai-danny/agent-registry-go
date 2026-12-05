package service

import (
	"context"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"

	a2aclient "github.com/tsai-danny/agent-registry-go/internal/a2a"
	"github.com/tsai-danny/agent-registry-go/internal/domain"
)

func TestInputOnTerminalReturnsAlreadyTerminal(t *testing.T) {
	ai := &fakeAI{
		sendResult: &a2aclient.CreateResult{A2ATaskID: "u", State: a2a.TaskStateCompleted},
	}
	svc := newTestService(t, func(e string) A2AClient { return ai }, nil)
	res, err := svc.Invoke(context.Background(), "agent-1", "hi", "", "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.Input(context.Background(), res.TaskID, "x")
	re, ok := err.(*domain.RegistryError)
	if !ok || re.Code != domain.CodeAlreadyTerminal {
		t.Fatalf("expected already_terminal, got %v", err)
	}
}

func TestCancelForwardsEndpointError(t *testing.T) {
	ai := &fakeAI{
		sendResult: &a2aclient.CreateResult{A2ATaskID: "u", State: a2a.TaskStateWorking},
		cancelErr:  domain.NewError(domain.CodeEndpointUnavailable, "down", true),
	}
	svc := newTestService(t, func(e string) A2AClient { return ai }, nil)
	res, _ := svc.Invoke(context.Background(), "agent-1", "hi", "", "")
	_, err := svc.Cancel(context.Background(), res.TaskID)
	re, ok := err.(*domain.RegistryError)
	if !ok || re.Code != domain.CodeEndpointUnavailable {
		t.Fatalf("expected endpoint_unavailable, got %v", err)
	}
}
