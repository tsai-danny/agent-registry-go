package sysone

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tsai-danny/agent-registry-go/internal/domain"
)

func newTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, "", "", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestDecideRanksByProbability(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model":"m",
			"answers":{"agent":{"type":"choice","choice":"b",
				"probabilities":{"a":0.2,"b":0.7,"c":0.1},"confidence":0.5}},
			"usage":{"input_tokens":1,"output_tokens":0}
		}`))
	})
	ranked, err := c.Decide(context.Background(), "do x", []Option{
		{Key: "a", Description: "A"},
		{Key: "b", Description: "B"},
		{Key: "c", Description: "C"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ranked) != 3 || ranked[0].AgentID != "b" || ranked[1].AgentID != "a" || ranked[2].AgentID != "c" {
		t.Fatalf("bad ranking: %+v", ranked)
	}
	// The probability is carried for the registry-side threshold (PRD §4.1).
	if ranked[0].Score != 0.7 || ranked[1].Score != 0.2 {
		t.Fatalf("expected scores to be carried, got %+v", ranked)
	}
}

func TestDecide503Retryable(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"code":503,"message":"loading","type":"server_error"}}`))
	})
	_, err := c.Decide(context.Background(), "x", []Option{{Key: "a"}})
	re, ok := err.(*domain.RegistryError)
	if !ok || re.Code != domain.CodeDecisionUnavailable || !re.Retryable {
		t.Fatalf("expected retryable decision_unavailable: %v", err)
	}
}

func TestDecide400NotRetryable(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":400,"message":"bad","type":"invalid_request_error"}}`))
	})
	_, err := c.Decide(context.Background(), "x", []Option{{Key: "a"}})
	re, ok := err.(*domain.RegistryError)
	if !ok || re.Code != domain.CodeDecisionUnavailable || re.Retryable {
		t.Fatalf("expected non-retryable decision_unavailable: %v", err)
	}
}

func TestDecideNoOptions(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {})
	_, err := c.Decide(context.Background(), "x", nil)
	re, ok := err.(*domain.RegistryError)
	if !ok || re.Code != domain.CodeNoGoodMatch {
		t.Fatalf("expected no_good_match: %v", err)
	}
}
