package provisioner

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/knowledge"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/knowledge/weknora"
)

// Handler exposes the provisioner control plane. It is intentionally small:
// authentication, JSON decoding, method checks and response envelopes only.
type Handler struct {
	svc   *Service
	token string
}

func NewHandler(svc *Service, token string) *Handler {
	return &Handler{svc: svc, token: token}
}

func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", h.health)
	mux.HandleFunc("/v1/teams/ensure", h.requireAuth(h.ensureTeam))
	mux.HandleFunc("/v1/agents/ensure", h.requireAuth(h.ensureAgent))
	mux.HandleFunc("/v1/agents/revoke", h.requireAuth(h.revokeAgent))
	mux.HandleFunc("GET /v1/teams/{team}/knowledge-bases", h.requireAuth(h.listKnowledgeBases))
	mux.HandleFunc("POST /v1/teams/{team}/knowledge-bases", h.requireAuth(h.createKnowledgeBase))
	mux.HandleFunc("POST /v1/teams/{team}/knowledge-bases/{kb}/documents", h.requireAuth(h.uploadKnowledgeDocument))
	return mux
}

func (h *Handler) health(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"success": false, "error": "method not allowed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (h *Handler) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.token == "" {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"success": false, "error": "provisioner auth token is not configured"})
			return
		}
		got := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if subtle.ConstantTimeCompare([]byte(got), []byte(h.token)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"success": false, "error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func (h *Handler) ensureTeam(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"success": false, "error": "method not allowed"})
		return
	}
	var req knowledge.EnsureTeamRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
		return
	}
	resp, err := h.svc.EnsureTeam(r.Context(), req.Team)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": resp})
}

func (h *Handler) ensureAgent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"success": false, "error": "method not allowed"})
		return
	}
	var req knowledge.EnsureAgentRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
		return
	}
	resp, err := h.svc.EnsureAgent(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": resp})
}

func (h *Handler) revokeAgent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"success": false, "error": "method not allowed"})
		return
	}
	var req knowledge.RevokeAgentRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
		return
	}
	var revokeErr error
	if req.Writer {
		revokeErr = h.svc.RevokeAgentWriter(r.Context(), req.Team, req.Worker, req.EndpointID)
	} else {
		revokeErr = h.svc.RevokeAgent(r.Context(), req.Team, req.Worker, req.EndpointID)
	}
	if revokeErr != nil {
		writeError(w, revokeErr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (h *Handler) listKnowledgeBases(w http.ResponseWriter, r *http.Request) {
	team := r.PathValue("team")
	if strings.TrimSpace(team) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "team is required"})
		return
	}
	kbs, err := h.svc.ListKnowledgeBases(r.Context(), team)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": kbs})
}

func (h *Handler) createKnowledgeBase(w http.ResponseWriter, r *http.Request) {
	team := r.PathValue("team")
	var req knowledge.CreateKnowledgeBaseRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
		return
	}
	kb, err := h.svc.CreateKnowledgeBase(r.Context(), team, req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"success": true, "data": kb})
}

func (h *Handler) uploadKnowledgeDocument(w http.ResponseWriter, r *http.Request) {
	team := r.PathValue("team")
	kbID := r.PathValue("kb")
	if strings.TrimSpace(team) == "" || strings.TrimSpace(kbID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "team and knowledge base id are required"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, knowledge.MaxDocumentBytes+(4<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) || strings.Contains(strings.ToLower(err.Error()), "request body too large") {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"success": false, "error": "document is too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "invalid multipart upload: " + err.Error()})
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		if errors.Is(err, http.ErrMissingFile) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "file is required"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "read uploaded file: " + err.Error()})
		return
	}
	defer file.Close()
	if header.Size > knowledge.MaxDocumentBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"success": false, "error": "document is too large"})
		return
	}
	filename := strings.TrimSpace(r.FormValue("fileName"))
	if filename == "" {
		filename = header.Filename
	}
	resp, err := h.svc.UploadKnowledgeDocument(r.Context(), team, kbID, filename, file)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": resp})
}

func decodeJSON(r *http.Request, out any) error {
	if r.Body == nil {
		return errors.New("request body is required")
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("request body must contain a single JSON object")
	}
	return nil
}

func writeError(w http.ResponseWriter, err error) {
	var apiErr *weknora.APIError
	if errors.As(err, &apiErr) {
		writeJSON(w, http.StatusBadGateway, map[string]any{"success": false, "error": "upstream WeKnora request failed"})
		return
	}
	var validationErr *knowledge.ValidationError
	if errors.As(err, &validationErr) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": validationErr.Message})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": err.Error()})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
