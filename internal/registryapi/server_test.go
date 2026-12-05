package registryapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"

	"github.com/tsai-danny/agent-registry-go/internal/store"
)

func newTestAPI(t *testing.T) http.Handler {
	t.Helper()
	st := store.New(func(ctx context.Context, e string) (*a2a.AgentCard, error) {
		return &a2a.AgentCard{Name: "c"}, nil
	}, store.StoreConfig{CardCacheTTL: time.Hour, StaleFailThreshold: 3})
	return New(st).Handler()
}

func do(t *testing.T, h http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestRegisterAndGet(t *testing.T) {
	h := newTestAPI(t)
	rec := do(t, h, http.MethodPost, "/agents", map[string]any{
		"id": "agent-1", "endpoints": []string{"http://a"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", rec.Code, rec.Body)
	}
	rec = do(t, h, http.MethodGet, "/agents/agent-1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get: %d", rec.Code)
	}
}

func TestRegisterConflict(t *testing.T) {
	h := newTestAPI(t)
	do(t, h, http.MethodPost, "/agents", map[string]any{"id": "a", "endpoints": []string{"http://a"}})
	rec := do(t, h, http.MethodPost, "/agents", map[string]any{"id": "a", "endpoints": []string{"http://b"}})
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d", rec.Code)
	}
}

func TestRegisterInvalidID(t *testing.T) {
	h := newTestAPI(t)
	rec := do(t, h, http.MethodPost, "/agents", map[string]any{"id": "bad id", "endpoints": []string{"http://a"}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid id, got %d", rec.Code)
	}
}

func TestPushCallbackWakes(t *testing.T) {
	st := store.New(nil, store.StoreConfig{CardCacheTTL: time.Hour, StaleFailThreshold: 3})
	h := New(st)
	ch := st.RegisterWaiter("t1")
	req := httptest.NewRequest(http.MethodPost, "/push/t1", nil)
	req.Header.Set("A2A-Notification-Token", "t1")
	rec := httptest.NewRecorder()
	h.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("push: %d", rec.Code)
	}
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("push callback did not notify")
	}
}

func TestPushCallbackRejectsBadToken(t *testing.T) {
	st := store.New(nil, store.StoreConfig{CardCacheTTL: time.Hour, StaleFailThreshold: 3})
	h := New(st)
	req := httptest.NewRequest(http.MethodPost, "/push/t1", nil)
	req.Header.Set("A2A-Notification-Token", "wrong")
	rec := httptest.NewRecorder()
	h.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad token, got %d", rec.Code)
	}
}

func TestDeleteThenGet404(t *testing.T) {
	h := newTestAPI(t)
	do(t, h, http.MethodPost, "/agents", map[string]any{"id": "a", "endpoints": []string{"http://a"}})
	rec := do(t, h, http.MethodDelete, "/agents/a", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	rec = do(t, h, http.MethodGet, "/agents/a", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", rec.Code)
	}
}
