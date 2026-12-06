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

func TestDeleteTaskClosesWaiter(t *testing.T) {
	st := New(fixedFetcher(nil, nil), StoreConfig{CardCacheTTL: time.Minute, StaleFailThreshold: 3})
	st.CreateTask(&domain.Task{ID: "t"})
	ch := st.RegisterWaiter("t")
	st.DeleteTask("t")
	select {
	case <-ch:
		// closed on delete
	case <-time.After(time.Second):
		t.Fatal("DeleteTask did not close the waiter")
	}
}

func TestRegisterWaiterClosesOld(t *testing.T) {
	st := New(fixedFetcher(nil, nil), StoreConfig{CardCacheTTL: time.Minute, StaleFailThreshold: 3})
	st.CreateTask(&domain.Task{ID: "t"})
	old := st.RegisterWaiter("t")
	_ = st.RegisterWaiter("t")
	select {
	case <-old:
		// old closed when re-registered
	case <-time.After(time.Second):
		t.Fatal("RegisterWaiter did not close the previous waiter")
	}
}

func TestClearWaiter(t *testing.T) {
	st := New(fixedFetcher(nil, nil), StoreConfig{CardCacheTTL: time.Minute, StaleFailThreshold: 3})
	st.CreateTask(&domain.Task{ID: "t"})
	ch := st.RegisterWaiter("t")
	st.ClearWaiter("t", ch)
	st.Notify("t")
	select {
	case <-ch:
		t.Fatal("cleared waiter must not be woken")
	case <-time.After(50 * time.Millisecond):
	}
}

// TestClearWaiterDoesNotStealNewerSlot guards the identity check: a hold that
// lost its slot to a newer hold must not clear the newer one on exit.
func TestClearWaiterDoesNotStealNewerSlot(t *testing.T) {
	st := New(fixedFetcher(nil, nil), StoreConfig{CardCacheTTL: time.Minute, StaleFailThreshold: 3})
	st.CreateTask(&domain.Task{ID: "t"})
	old := st.RegisterWaiter("t")
	current := st.RegisterWaiter("t")
	st.ClearWaiter("t", old)
	st.Notify("t")
	select {
	case <-current:
		// the newer waiter still receives the notify
	case <-time.After(time.Second):
		t.Fatal("ClearWaiter with a stale channel removed the newer waiter")
	}
}
