// Package registryapi implements the registration REST API (PRD §3.1):
// register, update, delete, and list agents. Errors use the uniform envelope.
package registryapi

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/tsai-danny/agent-registry-go/internal/domain"
	"github.com/tsai-danny/agent-registry-go/internal/store"
)

// Server is the registration HTTP handler.
type Server struct {
	st *store.Store
}

// New builds the registration server.
func New(st *store.Store) *Server { return &Server{st: st} }

// Handler returns the HTTP handler with routes mounted.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/agents", s.handleCollection)
	mux.HandleFunc("/agents/", s.handleItem)
	mux.HandleFunc("/push/", s.handlePush)
	return mux
}

// handlePush receives A2A push notifications (PRD §5.4). The A2A server POSTs
// the updated task/event here; the registry uses it only as a wake hint and
// re-polls tasks/get as the source of truth.
func (s *Server) handlePush(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, domain.NewError("method_not_allowed", "use POST", false))
		return
	}
	taskID := strings.TrimPrefix(r.URL.Path, "/push/")
	if taskID == "" {
		writeErr(w, http.StatusBadRequest, domain.NewError("bad_request", "missing task id", false))
		return
	}
	// Verify the push came from the A2A server: it must echo the per-task token
	// we set in PushConfig.Token (A2A-Notification-Token).
	if r.Header.Get("A2A-Notification-Token") != taskID {
		writeErr(w, http.StatusUnauthorized, domain.NewError("unauthorized", "invalid push token", false))
		return
	}
	// Drain the body (the event payload is not trusted; polling is source of
	// truth) and wake any hold waiting on this task.
	_ = r.Body.Close()
	s.st.Notify(taskID)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

type registerReq struct {
	ID        string   `json:"id"`
	Endpoints []string `json:"endpoints"`
}

type agentResp struct {
	ID              string   `json:"id"`
	Endpoints       []string `json:"endpoints"`
	LastRefreshedAt string   `json:"last_refreshed_at,omitempty"`
	Stale           bool     `json:"stale,omitempty"`
}

func (s *Server) handleCollection(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.list(w, r)
	case http.MethodPost:
		s.register(w, r)
	default:
		writeErr(w, http.StatusMethodNotAllowed, domain.NewError("method_not_allowed", "use GET or POST", false))
	}
}

func (s *Server) handleItem(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/agents/")
	if id == "" {
		writeErr(w, http.StatusBadRequest, domain.NewError("bad_request", "missing agent id", false))
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.get(w, id)
	case http.MethodPut, http.MethodPatch:
		s.update(w, r, id)
	case http.MethodDelete:
		s.delete(w, id)
	default:
		writeErr(w, http.StatusMethodNotAllowed, domain.NewError("method_not_allowed", "use GET/PUT/DELETE", false))
	}
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	var req registerReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, domain.NewError("bad_request", "invalid JSON body", false))
		return
	}
	a, err := s.st.Register(r.Context(), req.ID, req.Endpoints)
	if err != nil {
		writeDomainErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, toResp(a))
}

func (s *Server) get(w http.ResponseWriter, id string) {
	a, ok := s.st.Get(id)
	if !ok {
		writeErr(w, http.StatusNotFound, domain.NewError(domain.CodeTaskNotFound, "agent "+id+" not found", false))
		return
	}
	writeJSON(w, http.StatusOK, toResp(a))
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	agents := s.st.List()
	out := make([]agentResp, 0, len(agents))
	for _, a := range agents {
		out = append(out, toResp(a))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) update(w http.ResponseWriter, r *http.Request, id string) {
	var req registerReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, domain.NewError("bad_request", "invalid JSON body", false))
		return
	}
	a, err := s.st.Update(r.Context(), id, req.Endpoints)
	if err != nil {
		writeDomainErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toResp(a))
}

func (s *Server) delete(w http.ResponseWriter, id string) {
	if err := s.st.Delete(id); err != nil {
		writeDomainErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted", "id": id})
}

func toResp(a *domain.Agent) agentResp {
	r := agentResp{ID: a.ID, Endpoints: a.Endpoints, Stale: a.Stale}
	if !a.LastRefreshedAt.IsZero() {
		r.LastRefreshedAt = a.LastRefreshedAt.UTC().Format("2006-01-02T15:04:05Z07:00")
	}
	return r
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, e *domain.RegistryError) {
	writeJSON(w, status, e.Envelope())
}

// writeDomainErr maps a registry error code to an HTTP status.
func writeDomainErr(w http.ResponseWriter, err error) {
	re, ok := err.(*domain.RegistryError)
	if !ok {
		writeJSON(w, http.StatusInternalServerError,
			&domain.Envelope{Message: err.Error(), Error: &domain.ErrorInfo{Code: "internal_error", Message: err.Error(), Retryable: true}})
		return
	}
	status := http.StatusBadRequest
	switch re.Code {
	case domain.CodeTaskNotFound:
		status = http.StatusNotFound
	case domain.CodeAlreadyExists:
		status = http.StatusConflict
	case domain.CodeEndpointUnavailable, domain.CodeDecisionUnavailable:
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, re.Envelope())
}
