// Package gc implements the background idle-timeout / max-lifetime collector
// and the terminal-task reclamation sweep (PRD §4.6). GC is resource
// reclamation, not an active cancel: normal termination is driven by the LLM
// calling cancel_task. GC'd tasks return task_not_found on later reads.
package gc

import (
	"context"
	"time"

	"github.com/tsai-danny/agent-registry-go/internal/domain"
	"github.com/tsai-danny/agent-registry-go/internal/store"
)

// Canceller best-effort cancels a task at its bound endpoint.
type Canceller func(ctx context.Context, t *domain.Task)

// defaultTerminalRetention is the fallback grace period a terminal task stays
// readable, used only when the caller passes a non-positive value.
const defaultTerminalRetention = 10 * time.Minute

// Runner periodically sweeps the store for expired tasks.
type Runner struct {
	st                *store.Store
	cancel            Canceller
	maxLife           time.Duration
	idle              time.Duration
	terminalRetention time.Duration
	interval          time.Duration
}

// New builds a Runner. interval defaults to a minute if unset; a non-positive
// terminalRetention falls back to defaultTerminalRetention (PRD §4.6).
func New(st *store.Store, cancel Canceller, maxLife, idle, interval, terminalRetention time.Duration) *Runner {
	if interval <= 0 {
		interval = time.Minute
	}
	if terminalRetention <= 0 {
		terminalRetention = defaultTerminalRetention
	}
	return &Runner{
		st:                st,
		cancel:            cancel,
		maxLife:           maxLife,
		idle:              idle,
		terminalRetention: terminalRetention,
		interval:          interval,
	}
}

// Run loops until ctx is cancelled.
func (r *Runner) Run(ctx context.Context) {
	t := time.NewTicker(r.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.sweep(ctx)
		}
	}
}

// sweep expires all tasks past their lifetime or idle threshold, and reclaims
// terminal tasks past their retention window (PRD §4.6).
func (r *Runner) sweep(ctx context.Context) {
	now := time.Now()
	// Drop expired agent tombstones so deleted ids are not reserved forever
	// (PRD §3.3).
	r.st.ReapTombstones(now)
	for _, t := range r.st.Tasks() {
		if t.Terminal() {
			// Terminal tasks are never cancelled, but they must still be
			// reclaimed or task/subscription/waiter leak forever.
			if !t.LastActivityAt.IsZero() && now.Sub(t.LastActivityAt) > r.terminalRetention {
				r.st.DeleteTask(t.ID)
			}
			continue
		}
		if !store.Expired(t, now, r.maxLife, r.idle) {
			continue
		}
		if r.cancel != nil {
			cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			r.cancel(cctx, t)
			cancel()
		}
		r.st.MarkExpired(t.ID)
		r.st.DeleteTask(t.ID)
	}
}
