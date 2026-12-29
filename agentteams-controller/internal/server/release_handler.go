package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/casstore"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/releases"
)

const (
	releaseRequestBodyLimit = 1 << 20 // 1 MiB
	releaseNoteBodyLimit    = 64 << 10
)

type releaseHandler struct {
	service *releases.Service
	mux     *http.ServeMux
}

// newReleaseHandler builds the release ledger and approval-gate HTTP surface.
// Durable conditional storage and the callback secret are required; without
// them the surface answers 503 instead of silently degrading.
func newReleaseHandler(deps ServerDeps, auditClient *audit.Client) http.Handler {
	storage, ok := deps.OSS.(casstore.Storage)
	secret := strings.TrimSpace(os.Getenv("AGENTTEAMS_RELEASE_CALLBACK_SECRET"))
	if !ok || deps.OSS == nil || secret == "" {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httputil.WriteError(w, http.StatusServiceUnavailable, "release orchestration requires conditional object storage and AGENTTEAMS_RELEASE_CALLBACK_SECRET")
		})
	}
	opts := releases.Options{
		Storage:        storage,
		CallbackSecret: secret,
		CallbackURL:    strings.TrimSpace(os.Getenv("AGENTTEAMS_RELEASE_CALLBACK_URL")),
		Recorder:       releaseAuditRecorder{client: auditClient},
	}
	if triggerURL := strings.TrimSpace(os.Getenv("AGENTTEAMS_JENKINS_TRIGGER_URL")); triggerURL != "" {
		job := strings.TrimSpace(os.Getenv("AGENTTEAMS_JENKINS_JOB"))
		if job == "" {
			job = "at-squad-release"
		}
		opts.Builder = &releases.JenkinsClient{
			BaseURL:      triggerURL,
			Job:          job,
			User:         strings.TrimSpace(os.Getenv("AGENTTEAMS_JENKINS_USER")),
			APIToken:     strings.TrimSpace(os.Getenv("AGENTTEAMS_JENKINS_API_TOKEN")),
			TriggerToken: strings.TrimSpace(os.Getenv("AGENTTEAMS_JENKINS_TRIGGER_TOKEN")),
		}
	}
	if deployURL := strings.TrimSpace(os.Getenv("AGENTTEAMS_RELEASE_PROD_DEPLOY_URL")); deployURL != "" {
		opts.Deployer = &releases.HTTPHook{
			URL:    deployURL,
			Secret: strings.TrimSpace(os.Getenv("AGENTTEAMS_RELEASE_PROD_DEPLOY_SECRET")),
			Action: "prod deploy",
		}
	}
	if rollbackURL := strings.TrimSpace(os.Getenv("AGENTTEAMS_RELEASE_ROLLBACK_URL")); rollbackURL != "" {
		opts.Rollbacker = &releases.HTTPHook{
			URL:    rollbackURL,
			Secret: strings.TrimSpace(os.Getenv("AGENTTEAMS_RELEASE_ROLLBACK_SECRET")),
			Action: "rollback",
		}
	}
	if roomID := strings.TrimSpace(os.Getenv("AGENTTEAMS_RELEASE_APPROVAL_ROOM_ID")); roomID != "" && deps.MatrixClient != nil {
		opts.Notifier = releaseApprovalNotifier{deps: deps, roomID: roomID}
	}
	service, err := releases.New(opts)
	if err != nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httputil.WriteError(w, http.StatusServiceUnavailable, "release orchestration is unavailable")
		})
	}
	return newReleaseHandlerFromService(service)
}

func newReleaseHandlerFromService(service *releases.Service) http.Handler {
	h := &releaseHandler{service: service, mux: http.NewServeMux()}
	h.mux.HandleFunc("POST /api/v1/releases/trigger", h.trigger)
	h.mux.HandleFunc("POST /api/v1/releases/callback", h.callback)
	h.mux.HandleFunc("GET /api/v1/releases/{id}", h.get)
	h.mux.HandleFunc("POST /api/v1/releases/{id}/approve", h.approve)
	h.mux.HandleFunc("POST /api/v1/releases/{id}/reject", h.reject)
	h.mux.HandleFunc("POST /api/v1/releases/{id}/rollback", h.rollback)
	return h
}

func (h *releaseHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

type releaseAuditRecorder struct {
	client *audit.Client
}

func (r releaseAuditRecorder) Record(ctx context.Context, ev audit.Event) {
	if r.client != nil {
		r.client.Record(ctx, ev)
	}
}

type releaseApprovalNotifier struct {
	deps   ServerDeps
	roomID string
}

func (n releaseApprovalNotifier) ApprovalRequested(ctx context.Context, rel releases.Release) {
	if n.deps.MatrixClient == nil {
		return
	}
	body := fmt.Sprintf(
		"[Release approval required] app=%s version=%s env=%s image=%s digest=%s release_id=%s. Approve: POST /api/v1/releases/%s/approve (manager/admin or human level>=3). Reject: POST /api/v1/releases/%s/reject.",
		rel.App, rel.Version, rel.Env, rel.Image, rel.Digest, rel.ReleaseID, rel.ReleaseID, rel.ReleaseID,
	)
	_ = n.deps.MatrixClient.SendMessageAsAdmin(ctx, n.roomID, body)
}

func (h *releaseHandler) caller(w http.ResponseWriter, r *http.Request) (*auth.CallerIdentity, bool) {
	caller := auth.CallerFromContext(r.Context())
	if caller == nil {
		httputil.WriteError(w, http.StatusUnauthorized, "authentication required")
		return nil, false
	}
	return caller, true
}

func releaseActor(caller *auth.CallerIdentity) releases.Actor {
	who := caller.Username
	if caller.MatrixUserID != "" {
		who = caller.MatrixUserID
	}
	return releases.Actor{Who: who, Role: caller.Role, HumanLevel: caller.HumanPermissionLevel}
}

// releaseReadAllowed: administrators, managers and humans may read releases;
// workers and team leaders may not.
func releaseReadAllowed(caller *auth.CallerIdentity) bool {
	switch caller.Role {
	case auth.RoleAdmin, auth.RoleManager, auth.RoleHuman:
		return true
	}
	return false
}

func (h *releaseHandler) trigger(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.caller(w, r)
	if !ok {
		return
	}
	actor := releaseActor(caller)
	if !actor.CanTrigger() {
		httputil.WriteError(w, http.StatusForbidden, "only administrators or managers may trigger releases")
		return
	}
	var req releases.TriggerRequest
	if err := decodeReleaseBody(r, releaseRequestBodyLimit, &req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	rel, duplicate, err := h.service.Trigger(r.Context(), req, actor)
	if err != nil {
		writeReleaseError(w, err)
		return
	}
	status := http.StatusAccepted
	if duplicate {
		status = http.StatusOK
	}
	httputil.WriteJSON(w, status, map[string]any{"release": rel, "duplicate": duplicate})
}

func (h *releaseHandler) callback(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, releaseRequestBodyLimit+1))
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "release callback body could not be read")
		return
	}
	if len(body) > releaseRequestBodyLimit {
		httputil.WriteError(w, http.StatusRequestEntityTooLarge, "release callback body too large")
		return
	}
	rel, err := h.service.Callback(r.Context(), r.Header, body)
	if err != nil {
		writeReleaseError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"release": rel})
}

func (h *releaseHandler) get(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.caller(w, r)
	if !ok {
		return
	}
	if !releaseReadAllowed(caller) {
		httputil.WriteError(w, http.StatusForbidden, "release records are readable by administrators, managers and humans")
		return
	}
	rel, err := h.service.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeReleaseError(w, err)
		return
	}
	resp := map[string]any{"release": rel}
	if rel.Status == releases.StatusAwaitingApproval {
		resp["approval"] = releases.ApprovalPayload(rel)
	}
	httputil.WriteJSON(w, http.StatusOK, resp)
}

func (h *releaseHandler) approve(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.caller(w, r)
	if !ok {
		return
	}
	var body struct {
		Note string `json:"note"`
	}
	if err := decodeReleaseBodyOptional(r, releaseNoteBodyLimit, &body); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	rel, err := h.service.Approve(r.Context(), r.PathValue("id"), releaseActor(caller), body.Note)
	if err != nil {
		writeReleaseError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"release": rel})
}

func (h *releaseHandler) reject(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.caller(w, r)
	if !ok {
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if err := decodeReleaseBodyOptional(r, releaseNoteBodyLimit, &body); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	rel, err := h.service.Reject(r.Context(), r.PathValue("id"), releaseActor(caller), body.Reason)
	if err != nil {
		writeReleaseError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"release": rel})
}

func (h *releaseHandler) rollback(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.caller(w, r)
	if !ok {
		return
	}
	var body struct {
		TargetVersion string `json:"target_version"`
		Reason        string `json:"reason"`
	}
	if err := decodeReleaseBodyOptional(r, releaseNoteBodyLimit, &body); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	rel, err := h.service.Rollback(r.Context(), r.PathValue("id"), releaseActor(caller), body.TargetVersion, body.Reason)
	if err != nil {
		writeReleaseError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"release": rel})
}

func decodeReleaseBody(r *http.Request, limit int64, dst any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return errors.New("request body could not be read")
	}
	if int64(len(body)) > limit {
		return errors.New("request body too large")
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return errors.New("request body is required")
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return errors.New("invalid JSON body")
	}
	return nil
}

func decodeReleaseBodyOptional(r *http.Request, limit int64, dst any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return errors.New("request body could not be read")
	}
	if int64(len(body)) > limit {
		return errors.New("request body too large")
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return errors.New("invalid JSON body")
	}
	return nil
}

func releaseHTTPStatus(err error) int {
	switch {
	case errors.Is(err, releases.ErrInvalidInput):
		return http.StatusBadRequest
	case errors.Is(err, releases.ErrInvalidSignature):
		return http.StatusUnauthorized
	case errors.Is(err, releases.ErrForbidden):
		return http.StatusForbidden
	case errors.Is(err, releases.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, releases.ErrConflict), errors.Is(err, releases.ErrInvalidState):
		return http.StatusConflict
	case errors.Is(err, releases.ErrNotConfigured):
		return http.StatusServiceUnavailable
	default:
		return http.StatusBadGateway
	}
}

func writeReleaseError(w http.ResponseWriter, err error) {
	status := releaseHTTPStatus(err)
	message := err.Error()
	if status == http.StatusBadGateway {
		message = "release action failed"
	}
	httputil.WriteError(w, status, message)
}
