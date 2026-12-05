// Package gc implements the background idle-timeout / max-lifetime collector
// (PRD §4.6). GC is resource reclamation, not an active cancel: normal
// termination is driven by the LLM calling cancel_task. GC'd tasks return
// task_not_found on later reads.
package gc

import (
	"context"
	"time"

	"github.com/tsai-danny/agent-registry-go/internal/domain"
	"github.com/tsai-danny/agent-registry-go/internal/store"
)

// Canceller best-effort cancels a task at its bound endpoint.
type Canceller func(ctx context.Context, t *domain.Task)

// Runner periodically sweeps the store for expired tasks.
type Runner struct {
	st       *store.Store
	cancel   Canceller
	maxLife  time.Duration
	idle     time.Duration
	interval time.Duration
}

// New builds a Runner. interval defaults to a minute if unset.
func New(st *store.Store, cancel Canceller, maxLife, idle, interval time.Duration) *Runner {
	if interval <= 0 {
		interval = time.Minute
	}
	return &Runner{st: st, cancel: cancel, maxLife: maxLife, idle: idle, interval: interval}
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

// sweep expires all tasks past their lifetime or idle threshold.
func (r *Runner) sweep(ctx context.Context) {
	now := time.Now()
	for _, t := range r.st.Tasks() {
		if t.Terminal() {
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
