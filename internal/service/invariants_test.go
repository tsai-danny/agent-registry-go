package service

import (
	"context"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"

	a2aclient "github.com/tsai-danny/agent-registry-go/internal/a2a"
	"github.com/tsai-danny/agent-registry-go/internal/domain"
)

// Invariant: a task whose agent was deleted (tombstoned) must surface
// task_not_found, never endpoint_gone (PRD §3.3, §6.3). endpoint_gone is
// reserved for "agent active, bound endpoint removed from its list".
func TestDeletedAgentTaskIsTaskNotFound(t *testing.T) {
	ai := &fakeAI{sendResult: &a2aclient.CreateResult{A2ATaskID: "up-1", State: a2a.TaskStateWorking}}
	svc := newTestService(t, func(e string) A2AClient { ai.endpoint = e; return ai }, nil)

	res, err := svc.Invoke(context.Background(), "agent-1", "p", "", "")
	if err != nil {
		t.Fatal(err)
	}
	// Delete the agent (tombstone) while the task is in flight.
	svc.st.Delete("agent-1")

	for name, call := range map[string]func() error{
		"read":   func() error { _, err := svc.ReadResource(context.Background(), res.TaskID); return err },
		"input":  func() error { _, err := svc.Input(context.Background(), res.TaskID, "x"); return err },
		"cancel": func() error { _, err := svc.Cancel(context.Background(), res.TaskID); return err },
	} {
		err := call()
		re, ok := err.(*domain.RegistryError)
		if !ok {
			t.Fatalf("%s: expected RegistryError, got %v", name, err)
		}
		if re.Code != domain.CodeTaskNotFound {
			t.Fatalf("%s: expected %s, got %s (%s)", name, domain.CodeTaskNotFound, re.Code, re.Message)
		}
	}
}

// Invariant: removing the bound endpoint (agent still active) surfaces
// endpoint_gone, not task_not_found.
func TestRemovedEndpointIsEndpointGone(t *testing.T) {
	ai := &fakeAI{sendResult: &a2aclient.CreateResult{A2ATaskID: "up-1", State: a2a.TaskStateWorking}}
	svc := newTestService(t, func(e string) A2AClient { ai.endpoint = e; return ai }, nil)

	res, err := svc.Invoke(context.Background(), "agent-1", "p", "", "")
	if err != nil {
		t.Fatal(err)
	}
	// Update the agent with a different endpoint list (agent stays active).
	if _, err := svc.st.Update(context.Background(), "agent-1", []string{"http://other"}); err != nil {
		t.Fatal(err)
	}

	_, err = svc.Cancel(context.Background(), res.TaskID)
	re, ok := err.(*domain.RegistryError)
	if !ok {
		t.Fatalf("expected RegistryError, got %v", err)
	}
	if re.Code != domain.CodeEndpointGone {
		t.Fatalf("expected %s, got %s", domain.CodeEndpointGone, re.Code)
	}
}

// Invariant: a message-only agent reply creates no task record and no
// resource URI (no zombie task).
func TestInvokeMessageOnlyCreatesNoTask(t *testing.T) {
	ai := &fakeAI{sendResult: &a2aclient.CreateResult{
		State:     a2a.TaskStateCompleted,
		Messages:  []*a2a.Message{{Role: a2a.MessageRoleAgent}},
		IsMessage: true,
	}}
	svc := newTestService(t, func(e string) A2AClient { ai.endpoint = e; return ai }, nil)

	res, err := svc.Invoke(context.Background(), "agent-1", "p", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsMessage || res.TaskID != "" || res.ResourceURI != "" {
		t.Fatalf("expected message-only result without task id, got %+v", res)
	}
	if len(svc.st.Tasks()) != 0 {
		t.Fatal("expected no task record for message-only reply")
	}
}

// Invariant: auth-required snapshots carry an error envelope (PRD §6.2).
func TestAuthRequiredEnvelopeMarksError(t *testing.T) {
	ai := &fakeAI{sendResult: &a2aclient.CreateResult{A2ATaskID: "up-1", State: a2a.TaskStateAuthRequired}}
	svc := newTestService(t, func(e string) A2AClient { ai.endpoint = e; return ai }, nil)

	res, err := svc.Invoke(context.Background(), "agent-1", "p", "", "")
	if err != nil {
		t.Fatal(err)
	}
	env, err := svc.ReadResource(context.Background(), res.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if env.Error == nil || env.Error.Code != "auth_required" {
		t.Fatalf("expected auth_required error in envelope, got %+v", env.Error)
	}
}
