package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/knowledge"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// knowledgeTeam returns the Team path name after checking that the Team
// exists and is inside the caller's scope. The provisioner would otherwise
// create a WeKnora tenant for any name a caller supplied.
func (h *ResourceHandler) knowledgeTeam(w http.ResponseWriter, r *http.Request) (string, bool) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "team name is required")
		return "", false
	}
	var team v1beta1.Team
	if err := h.client.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &team); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, "team not found")
			return "", false
		}
		writeK8sError(w, "get team for knowledge base", err)
		return "", false
	}
	if caller := authpkg.CallerFromContext(r.Context()); caller != nil &&
		(caller.Role == authpkg.RoleTeamLeader || caller.Role == authpkg.RoleHuman) &&
		!caller.TeamMatches(name) {
		httputil.WriteError(w, http.StatusNotFound, "team not found")
		return "", false
	}
	return name, true
}

func writeKnowledgeServiceError(w http.ResponseWriter, err error) {
	var httpErr *knowledge.HTTPError
	if errors.As(err, &httpErr) {
		status := httpErr.StatusCode
		if status < 400 || status >= 500 {
			status = http.StatusBadGateway
		}
		var payload struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal([]byte(httpErr.Body), &payload)
		message := strings.TrimSpace(payload.Error)
		if message == "" {
			message = "knowledge service request failed"
		}
		httputil.WriteError(w, status, message)
		return
	}
	httputil.WriteError(w, http.StatusBadGateway, "knowledge service unavailable")
}

// ListTeamKnowledgeBases returns every WeKnora knowledge base in the team's
// tenant. The automatically provisioned team KB is marked isTeamKnowledgeBase.
func (h *ResourceHandler) ListTeamKnowledgeBases(w http.ResponseWriter, r *http.Request) {
	name, ok := h.knowledgeTeam(w, r)
	if !ok {
		return
	}
	if h.knowledgeBases == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "knowledge base service is not configured")
		return
	}
	kbs, err := h.knowledgeBases.ListKnowledgeBases(r.Context(), name)
	if err != nil {
		writeKnowledgeServiceError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, TeamKnowledgeBasesResponse{KnowledgeBases: kbs, Total: len(kbs)})
}

// CreateTeamKnowledgeBase creates an additional, opt-in knowledge base in the
// team's tenant. Attaching it to an Agent is a separate Worker spec update.
func (h *ResourceHandler) CreateTeamKnowledgeBase(w http.ResponseWriter, r *http.Request) {
	name, ok := h.knowledgeTeam(w, r)
	if !ok {
		return
	}
	if h.knowledgeBases == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "knowledge base service is not configured")
		return
	}
	var req CreateTeamKnowledgeBaseRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	kb, err := h.knowledgeBases.CreateKnowledgeBase(r.Context(), name, knowledge.CreateKnowledgeBaseRequest{
		Name:        req.Name,
		Description: req.Description,
	})
	if err != nil {
		writeKnowledgeServiceError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusCreated, kb)
}

// UploadTeamKnowledgeDocument uploads one document into a knowledge base that
// belongs to the team's tenant. The knowledge base must already be attached to
// an Agent (or be the team KB) for Agents to read the document.
func (h *ResourceHandler) UploadTeamKnowledgeDocument(w http.ResponseWriter, r *http.Request) {
	name, ok := h.knowledgeTeam(w, r)
	if !ok {
		return
	}
	if h.knowledgeBases == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "knowledge base service is not configured")
		return
	}
	kbID := r.PathValue("kb")
	if strings.TrimSpace(kbID) == "" {
		httputil.WriteError(w, http.StatusBadRequest, "knowledge base id is required")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, knowledge.MaxDocumentBytes+(4<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) || strings.Contains(strings.ToLower(err.Error()), "request body too large") {
			httputil.WriteError(w, http.StatusRequestEntityTooLarge, "document is too large")
			return
		}
		httputil.WriteError(w, http.StatusBadRequest, "invalid multipart upload: "+err.Error())
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		if errors.Is(err, http.ErrMissingFile) {
			httputil.WriteError(w, http.StatusBadRequest, "file is required")
			return
		}
		httputil.WriteError(w, http.StatusBadRequest, "read uploaded file: "+err.Error())
		return
	}
	defer file.Close()
	if header.Size > knowledge.MaxDocumentBytes {
		httputil.WriteError(w, http.StatusRequestEntityTooLarge, "document is too large")
		return
	}
	filename := strings.TrimSpace(r.FormValue("fileName"))
	if filename == "" {
		filename = header.Filename
	}
	resp, err := h.knowledgeBases.UploadKnowledgeDocument(r.Context(), name, kbID, filename, file)
	if err != nil {
		writeKnowledgeServiceError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, resp)
}
