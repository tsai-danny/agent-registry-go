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
	if w := st.WaitChannel("t"); w != nil {
		t.Fatal("waiter should be removed after delete")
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
	_ = st.RegisterWaiter("t")
	st.ClearWaiter("t")
	if ch := st.WaitChannel("t"); ch != nil {
		t.Fatal("waiter should be cleared")
	}
}
