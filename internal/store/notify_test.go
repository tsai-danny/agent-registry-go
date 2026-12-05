package store

import (
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/tsai-danny/agent-registry-go/internal/domain"
)

func TestNotifyWakesWaiter(t *testing.T) {
	st := New(fixedFetcher(nil, nil), StoreConfig{CardCacheTTL: time.Minute, StaleFailThreshold: 3})
	st.CreateTask(&domain.Task{ID: "t", State: a2a.TaskStateWorking})

	ch := st.RegisterWaiter("t")
	st.Notify("t")
	select {
	case <-ch:
		// woken
	case <-time.After(time.Second):
		t.Fatal("Notify did not wake the waiter")
	}
}

func TestNotifyWithoutWaiterIsNoop(t *testing.T) {
	st := New(fixedFetcher(nil, nil), StoreConfig{CardCacheTTL: time.Minute, StaleFailThreshold: 3})
	st.CreateTask(&domain.Task{ID: "t"})
	st.Notify("t") // must not panic
}

func TestClearWaiter(t *testing.T) {
	st := New(fixedFetcher(nil, nil), StoreConfig{CardCacheTTL: time.Minute, StaleFailThreshold: 3})
	st.CreateTask(&domain.Task{ID: "t"})
	_ = st.RegisterWaiter("t")
	st.ClearWaiter("t")
	if ch := st.WaitChannel("t"); ch != nil {
		t.Fatal("waiter should be cleared")
	}
}
