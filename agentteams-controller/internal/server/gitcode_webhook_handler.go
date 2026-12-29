package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/casstore"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gitcodewebhook"
)

const (
	gitCodeWebhookPrefix        = "/api/v1/gitcode/webhook"
	gitCodeEventsPrefix         = "/api/v1/gitcode/events/"
	maxGitCodeWebhookBodyBytes  = 1 << 20
	defaultGitCodeBackoffMillis = 300
)

// newGitCodeWebhookHandler wires the GitCode webhook inbox. The delivery
// endpoint is authenticated by HMAC over the raw body (the provider cannot
// present a controller token); event read and replay endpoints require a
// controller-authenticated caller. Configuration failure fails closed (503).
func newGitCodeWebhookHandler(deps ServerDeps, auditClient *audit.Client) http.Handler {
	storage, ok := deps.OSS.(casstore.Storage)
	if !ok {
		return gitCodeWebhookUnavailableHandler()
	}
	secret := strings.TrimSpace(os.Getenv("AGENTTEAMS_GITCODE_WEBHOOK_SECRET"))
	if secret == "" {
		return gitCodeWebhookUnavailableHandler()
	}
	opts := gitcodewebhook.Options{
		Storage: storage,
		Prefix:  "control/gitcode-events",
		Secret:  secret,
		Audit:   auditClient,
	}
	if n := gitCodeWebhookEnvInt("AGENTTEAMS_GITCODE_WEBHOOK_MAX_ATTEMPTS", 3); n > 0 {
		opts.MaxAttempts = n
	}
	if ms := gitCodeWebhookEnvInt("AGENTTEAMS_GITCODE_WEBHOOK_BACKOFF_MS", defaultGitCodeBackoffMillis); ms > 0 {
		opts.BackoffBase = time.Duration(ms) * time.Millisecond
	}
	if callbackURL := strings.TrimSpace(os.Getenv("AGENTTEAMS_GITCODE_WEBHOOK_CALLBACK_URL")); callbackURL != "" {
		opts.Dispatcher = &gitcodewebhook.HTTPDispatcher{
			URL:    callbackURL,
			Secret: []byte(strings.TrimSpace(os.Getenv("AGENTTEAMS_GITCODE_WEBHOOK_CALLBACK_SECRET"))),
		}
	}
	svc, err := gitcodewebhook.New(opts)
	if err != nil {
		return gitCodeWebhookUnavailableHandler()
	}
	return newGitCodeWebhookHandlerWithService(svc)
}

func gitCodeWebhookEnvInt(name string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

func gitCodeWebhookUnavailableHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeGitCodeWebhookJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "gitcode webhook is not configured"})
	})
}

type gitCodeWebhookHandler struct {
	svc *gitcodewebhook.Service
}

func newGitCodeWebhookHandlerWithService(svc *gitcodewebhook.Service) http.Handler {
	return &gitCodeWebhookHandler{svc: svc}
}

func (h *gitCodeWebhookHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case r.Method == http.MethodPost && path == gitCodeWebhookPrefix:
		h.handleDelivery(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(path, gitCodeEventsPrefix):
		h.handleGet(w, r)
	case r.Method == http.MethodPost && strings.HasPrefix(path, gitCodeEventsPrefix) && strings.HasSuffix(path, "/replay"):
		h.handleReplay(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (h *gitCodeWebhookHandler) handleDelivery(w http.ResponseWriter, r *http.Request) {
	if h.svc == nil {
		writeGitCodeWebhookJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "gitcode webhook is not configured"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxGitCodeWebhookBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeGitCodeWebhookJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "payload too large"})
			return
		}
		writeGitCodeWebhookJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid payload"})
		return
	}
	result, err := h.svc.Ingest(r.Context(), r.Header, body)
	if err != nil {
		switch {
		case errors.Is(err, gitcodewebhook.ErrInvalidSignature):
			writeGitCodeWebhookJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid signature"})
		case errors.Is(err, gitcodewebhook.ErrInvalidEvent):
			writeGitCodeWebhookJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid event"})
		default:
			writeGitCodeWebhookJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "webhook processing unavailable"})
		}
		return
	}
	status := http.StatusAccepted
	if result.Duplicate {
		status = http.StatusOK
	}
	writeGitCodeWebhookJSON(w, status, map[string]any{
		"event":     result.Event,
		"duplicate": result.Duplicate,
		"status":    result.Status,
	})
}

func (h *gitCodeWebhookHandler) handleGet(w http.ResponseWriter, r *http.Request) {
	caller := auth.CallerFromContext(r.Context())
	if caller == nil {
		writeGitCodeWebhookJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required"})
		return
	}
	if !gitCodeEventReadAllowed(caller) {
		writeGitCodeWebhookJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden"})
		return
	}
	id := strings.TrimPrefix(r.URL.Path, gitCodeEventsPrefix)
	if id == "" || strings.Contains(id, "/") {
		writeGitCodeWebhookJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid event id"})
		return
	}
	ev, err := h.svc.Get(r.Context(), id)
	if err != nil {
		writeGitCodeWebhookError(w, err)
		return
	}
	writeGitCodeWebhookJSON(w, http.StatusOK, map[string]any{"event": ev})
}

func (h *gitCodeWebhookHandler) handleReplay(w http.ResponseWriter, r *http.Request) {
	caller := auth.CallerFromContext(r.Context())
	if caller == nil {
		writeGitCodeWebhookJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required"})
		return
	}
	if !gitCodeEventReplayAllowed(caller) {
		writeGitCodeWebhookJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden"})
		return
	}
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, gitCodeEventsPrefix), "/replay")
	if id == "" || strings.Contains(id, "/") {
		writeGitCodeWebhookJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid event id"})
		return
	}
	actor := caller.MatrixUserID
	if strings.TrimSpace(actor) == "" {
		actor = caller.Username
	}
	ev, err := h.svc.Replay(r.Context(), id, actor)
	if err != nil {
		writeGitCodeWebhookError(w, err)
		return
	}
	writeGitCodeWebhookJSON(w, http.StatusOK, map[string]any{"event": ev, "status": ev.Status})
}

func writeGitCodeWebhookError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, gitcodewebhook.ErrNotFound):
		writeGitCodeWebhookJSON(w, http.StatusNotFound, map[string]any{"error": "event not found"})
	case errors.Is(err, gitcodewebhook.ErrNotDeadLettered):
		writeGitCodeWebhookJSON(w, http.StatusConflict, map[string]any{"error": "event is not dead-lettered"})
	default:
		writeGitCodeWebhookJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "webhook storage unavailable"})
	}
}

func gitCodeEventReadAllowed(caller *auth.CallerIdentity) bool {
	if caller == nil {
		return false
	}
	switch caller.Role {
	case auth.RoleAdmin, auth.RoleManager, auth.RoleHuman:
		return true
	}
	return false
}

func gitCodeEventReplayAllowed(caller *auth.CallerIdentity) bool {
	if caller == nil {
		return false
	}
	switch caller.Role {
	case auth.RoleAdmin, auth.RoleManager:
		return true
	case auth.RoleHuman:
		return caller.HumanPermissionLevel == 1 || caller.HumanPermissionLevel == 2
	}
	return false
}

func writeGitCodeWebhookJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
