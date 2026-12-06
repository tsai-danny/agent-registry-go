// Package sysone wraps the local decision model client for search_agents.
//
// It builds a single choice question whose options are the candidate agent ids
// (description = card desc + skills) and maps the ranked probabilities to an
// ordered top-k candidate list. Confidence is never exposed (PRD §4.1).
package sysone

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/tsai-danny/sysone"

	"github.com/tsai-danny/agent-registry-go/internal/domain"
)

// Candidate is one ranked search result.
type Candidate struct {
	AgentID string
	// Score is the decision-model probability. It is used only for the
	// registry-side threshold (PRD §4.1) and is never exposed to callers.
	Score float64
	// CardAge is optional freshness hint; zero if unknown.
	CardAgeMS int64
}

// Option is one choice option offered to the decision model.
type Option struct {
	Key         string
	Description string
}

// Client decides which agent should handle a prompt.
type Client struct {
	cli *sysone.Client
}

// New wraps a sysone client. timeout is applied to the underlying HTTP client
// (PRD §12 sysone_timeout); a non-positive value keeps the sysone default.
func New(baseURL, apiKey, model string, timeout time.Duration) (*Client, error) {
	cfg := sysone.Config{
		BaseURL: baseURL,
		APIKey:  apiKey,
		Model:   model,
	}
	if timeout > 0 {
		cfg.HTTPClient = &http.Client{Timeout: timeout}
	}
	c, err := sysone.NewClient(cfg)
	if err != nil {
		return nil, err
	}
	return &Client{cli: c}, nil
}

// Decide asks the model to rank options for the prompt and returns the ordered
// candidate keys (best first). It never returns confidence. A decision backend
// failure maps to decision_unavailable with the correct retryable flag
// (PRD §4.2, §6.3).
func (c *Client) Decide(ctx context.Context, prompt string, opts []Option) ([]Candidate, error) {
	if len(opts) == 0 {
		return nil, domain.NewError(domain.CodeNoGoodMatch, "no candidate agents to choose from", true)
	}
	choice := sysone.ChoiceQ{
		ID:           "agent",
		Instructions: "Which agent should handle this?",
		Options:      make([]sysone.Option, len(opts)),
	}
	for i, o := range opts {
		choice.Options[i] = sysone.Option{Key: o.Key, Description: o.Description}
	}

	resp, err := c.cli.Decide().
		WithTextState(prompt).
		AddChoice(choice).
		Execute(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	ans := resp.Answer("agent")
	if ans == nil || len(ans.Probabilities) == 0 {
		return nil, domain.NewError(domain.CodeNoGoodMatch, "decision model returned no choice", true)
	}

	type kv struct {
		key string
		p   float64
	}
	ranked := make([]kv, 0, len(ans.Probabilities))
	for k, p := range ans.Probabilities {
		ranked = append(ranked, kv{k, p})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		return ranked[i].p > ranked[j].p
	})

	out := make([]Candidate, len(ranked))
	for i, r := range ranked {
		out[i] = Candidate{AgentID: r.key, Score: r.p}
	}
	return out, nil
}

// mapError converts sysone errors into the registry error contract.
func mapError(err error) error {
	var apiErr *sysone.APIError
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.IsLoading(): // 503
			return domain.NewError(domain.CodeDecisionUnavailable,
				"decision model is loading; retry shortly", true)
		case apiErr.IsContract(): // 400/501
			return domain.NewError(domain.CodeDecisionUnavailable,
				"decision model rejected the request: "+apiErr.Message, false)
		default:
			return domain.NewError(domain.CodeDecisionUnavailable,
				"decision model error: "+apiErr.Message, true)
		}
	}
	if errors.Is(err, sysone.ErrInvalidRequest) || errors.Is(err, sysone.ErrNoQuestions) {
		return domain.NewError(domain.CodeDecisionUnavailable,
			"invalid decision request: "+err.Error(), false)
	}
	// Transport/timeout/unknown: retryable.
	return domain.NewError(domain.CodeDecisionUnavailable,
		"decision model unavailable: "+err.Error(), true)
}
