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

// Handler returns the HTTP handler with the admin routes mounted. The push
// callback listener is deliberately separate (see PushHandler, PRD §5.4).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/agents", s.handleCollection)
	mux.HandleFunc("/agents/", s.handleItem)
	return mux
}

// PushServer receives A2A push notifications on its own listener, so the
// token-authenticated callback is not exposed on the unauthenticated admin API
// (PRD §5.4).
type PushServer struct {
	st *store.Store
}

// NewPush builds the push callback server.
func NewPush(st *store.Store) *PushServer { return &PushServer{st: st} }

// Handler returns the push callback handler.
func (p *PushServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/push/", p.handlePush)
	return mux
}

// handlePush receives A2A push notifications (PRD §5.4). The A2A server POSTs
// the updated task/event here; the registry uses it only as a wake hint and
// re-polls tasks/get as the source of truth.
//
// Authentication follows the A2A spec: the registry handed the agent a
// per-task bearer token via PushConfig.Auth, and the agent echoes it in the
// Authorization header. There is no spec-defined custom token header, so the
// registry does not invent one.
func (p *PushServer) handlePush(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, domain.NewError("method_not_allowed", "use POST", false))
		return
	}
	taskID := strings.TrimPrefix(r.URL.Path, "/push/")
	if taskID == "" {
		writeErr(w, http.StatusBadRequest, domain.NewError("bad_request", "missing task id", false))
		return
	}
	sub, ok := p.st.GetSubscription(taskID)
	if !ok || sub.PushToken == "" {
		// No subscription (or push was never requested): nothing to wake.
		writeErr(w, http.StatusNotFound, domain.NewError(domain.CodeTaskNotFound,
			"no push subscription for task "+taskID, false))
		return
	}
	if !domain.ConstantTimeEqual(sub.PushToken, bearerToken(r.Header.Get("Authorization"))) {
		writeErr(w, http.StatusUnauthorized, domain.NewError("unauthorized", "invalid push token", false))
		return
	}
	// Drain the body (the event payload is not trusted; polling is source of
	// truth) and wake any hold waiting on this task.
	_ = r.Body.Close()
	p.st.Notify(taskID)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// bearerToken extracts the credential from an "Authorization: Bearer x" header.
func bearerToken(header string) string {
	const prefix = "Bearer "
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(header[len(prefix):])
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
		writeErr(w, http.StatusNotFound, domain.NewError(domain.CodeAgentNotFound, "agent "+id+" not found", false))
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
	case domain.CodeTaskNotFound, domain.CodeAgentNotFound:
		status = http.StatusNotFound
	case domain.CodeAlreadyExists:
		status = http.StatusConflict
	case domain.CodeEndpointUnavailable, domain.CodeDecisionUnavailable:
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, re.Envelope())
}
