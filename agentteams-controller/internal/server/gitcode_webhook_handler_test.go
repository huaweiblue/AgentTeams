package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gitcodewebhook"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

const webhookTestSecret = "gitcode-webhook-secret"

type stubWebhookDispatcher struct {
	calls int
	err   error
}

func (s *stubWebhookDispatcher) Dispatch(context.Context, gitcodewebhook.Event) error {
	s.calls++
	return s.err
}

func newWebhookTestHandler(t *testing.T, dispatcher gitcodewebhook.Dispatcher) (http.Handler, *ossfake.Memory) {
	t.Helper()
	mem := ossfake.NewMemory()
	svc, err := gitcodewebhook.New(gitcodewebhook.Options{
		Storage:     mem,
		Secret:      webhookTestSecret,
		MaxAttempts: 2,
		Backoff:     func(int) time.Duration { return 0 },
		Sleep:       func(context.Context, time.Duration) error { return nil },
		Dispatcher:  dispatcher,
	})
	if err != nil {
		t.Fatalf("new webhook service: %v", err)
	}
	return newGitCodeWebhookHandlerWithService(svc), mem
}

func webhookHeaders(event, delivery string, body []byte) http.Header {
	mac := hmac.New(sha256.New, []byte(webhookTestSecret))
	mac.Write(body)
	h := http.Header{}
	h.Set("X-GitCode-Event", event)
	h.Set("X-GitCode-Delivery", delivery)
	h.Set("X-GitCode-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	h.Set("Content-Type", "application/json")
	return h
}

func webhookPushBody() []byte {
	return []byte(`{"ref":"refs/heads/at-squad/feature","after":"abc123","repository":{"full_name":"huaweiblue/AgentTeams"},"head_commit":{"id":"abc123","timestamp":"2026-12-29T10:00:00Z"}}`)
}

func doWebhookRequest(t *testing.T, handler http.Handler, method, path string, body []byte, headers http.Header, caller *auth.CallerIdentity) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	for key, values := range headers {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	if caller != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.CallerKeyForTest(), caller))
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func decodeWebhookResponse(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	return out
}

func webhookAdminCaller() *auth.CallerIdentity {
	return &auth.CallerIdentity{Role: auth.RoleAdmin, Username: "admin", MatrixUserID: "@admin:matrix"}
}

func webhookHumanCaller(level int) *auth.CallerIdentity {
	return &auth.CallerIdentity{Role: auth.RoleHuman, Username: "alice", MatrixUserID: "@alice:matrix", HumanPermissionLevel: level}
}

func webhookWorkerCaller() *auth.CallerIdentity {
	return &auth.CallerIdentity{Role: auth.RoleWorker, Username: "at-squad-developer", WorkerName: "at-squad-developer", MatrixUserID: "@at-squad-developer:matrix", Team: "at-squad"}
}

func TestGitCodeWebhookDeliveryLookupAndAuth(t *testing.T) {
	dispatcher := &stubWebhookDispatcher{}
	handler, mem := newWebhookTestHandler(t, dispatcher)
	body := webhookPushBody()
	headers := webhookHeaders("push", "delivery-1", body)
	admin := webhookAdminCaller()

	rec := doWebhookRequest(t, handler, http.MethodPost, "/api/v1/gitcode/webhook", body, headers, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("delivery status=%d body=%s", rec.Code, rec.Body.String())
	}
	payload := decodeWebhookResponse(t, rec)
	if payload["duplicate"] != false || payload["status"] != gitcodewebhook.StatusProcessed {
		t.Fatalf("delivery payload: %s", rec.Body.String())
	}
	if dispatcher.calls != 1 {
		t.Fatalf("dispatcher calls=%d", dispatcher.calls)
	}
	if _, err := mem.GetObject(context.Background(), "control/gitcode-events/events/delivery-1.json"); err != nil {
		t.Fatalf("ledger object missing: %v", err)
	}

	// The same delivery is an idempotent 200 and does not dispatch again.
	retry := doWebhookRequest(t, handler, http.MethodPost, "/api/v1/gitcode/webhook", body, headers, nil)
	if retry.Code != http.StatusOK || decodeWebhookResponse(t, retry)["duplicate"] != true {
		t.Fatalf("duplicate status=%d body=%s", retry.Code, retry.Body.String())
	}
	if dispatcher.calls != 1 {
		t.Fatalf("duplicate dispatched again: %d", dispatcher.calls)
	}

	// Read endpoints require a controller caller and are read-only for humans.
	if rec := doWebhookRequest(t, handler, http.MethodGet, "/api/v1/gitcode/events/delivery-1", nil, nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous read status=%d", rec.Code)
	}
	if rec := doWebhookRequest(t, handler, http.MethodGet, "/api/v1/gitcode/events/delivery-1", nil, nil, webhookWorkerCaller()); rec.Code != http.StatusForbidden {
		t.Fatalf("worker read status=%d", rec.Code)
	}
	read := doWebhookRequest(t, handler, http.MethodGet, "/api/v1/gitcode/events/delivery-1", nil, nil, admin)
	if read.Code != http.StatusOK {
		t.Fatalf("admin read status=%d body=%s", read.Code, read.Body.String())
	}
	ev := decodeWebhookResponse(t, read)["event"].(map[string]any)
	if ev["status"] != gitcodewebhook.StatusProcessed || ev["repo"] != "huaweiblue/AgentTeams" {
		t.Fatalf("event body: %s", read.Body.String())
	}
	if rec := doWebhookRequest(t, handler, http.MethodGet, "/api/v1/gitcode/events/missing", nil, nil, webhookHumanCaller(2)); rec.Code != http.StatusNotFound {
		t.Fatalf("missing read status=%d", rec.Code)
	}
	// Replaying a processed event is a conflict.
	if rec := doWebhookRequest(t, handler, http.MethodPost, "/api/v1/gitcode/events/delivery-1/replay", nil, nil, admin); rec.Code != http.StatusConflict {
		t.Fatalf("replay processed status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestGitCodeWebhookRejectsBadSignature(t *testing.T) {
	dispatcher := &stubWebhookDispatcher{}
	handler, mem := newWebhookTestHandler(t, dispatcher)
	body := webhookPushBody()

	rec := doWebhookRequest(t, handler, http.MethodPost, "/api/v1/gitcode/webhook", body, http.Header{}, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing signature status=%d body=%s", rec.Code, rec.Body.String())
	}
	headers := webhookHeaders("push", "delivery-bad", body)
	headers.Set("X-GitCode-Signature", "sha256=0000")
	rec = doWebhookRequest(t, handler, http.MethodPost, "/api/v1/gitcode/webhook", body, headers, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad signature status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dispatcher.calls != 0 {
		t.Fatalf("dispatcher called for rejected deliveries: %d", dispatcher.calls)
	}
	if _, err := mem.GetObject(context.Background(), "control/gitcode-events/events/delivery-bad.json"); err == nil {
		t.Fatal("rejected delivery must not be recorded")
	}
	// Unknown event type with a valid signature is a 400.
	unknownHeaders := webhookHeaders("deployment", "delivery-unknown", body)
	if rec := doWebhookRequest(t, handler, http.MethodPost, "/api/v1/gitcode/webhook", body, unknownHeaders, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown event status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestGitCodeWebhookDeadLetterReplay(t *testing.T) {
	dispatcher := &stubWebhookDispatcher{err: &taggedError{"downstream unavailable"}}
	handler, _ := newWebhookTestHandler(t, dispatcher)
	body := webhookPushBody()
	headers := webhookHeaders("push", "delivery-fail", body)

	rec := doWebhookRequest(t, handler, http.MethodPost, "/api/v1/gitcode/webhook", body, headers, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("delivery status=%d body=%s", rec.Code, rec.Body.String())
	}
	payload := decodeWebhookResponse(t, rec)
	if payload["status"] != gitcodewebhook.StatusDeadLettered {
		t.Fatalf("expected deadlettered: %s", rec.Body.String())
	}
	ev := payload["event"].(map[string]any)
	if ev["attempts"] != float64(2) || ev["dead_letter_key"] == "" {
		t.Fatalf("dead letter fields: %s", rec.Body.String())
	}

	// Humans at level 3 and workers cannot replay.
	if rec := doWebhookRequest(t, handler, http.MethodPost, "/api/v1/gitcode/events/delivery-fail/replay", nil, nil, webhookHumanCaller(3)); rec.Code != http.StatusForbidden {
		t.Fatalf("L3 replay status=%d", rec.Code)
	}
	if rec := doWebhookRequest(t, handler, http.MethodPost, "/api/v1/gitcode/events/delivery-fail/replay", nil, nil, webhookWorkerCaller()); rec.Code != http.StatusForbidden {
		t.Fatalf("worker replay status=%d", rec.Code)
	}

	dispatcher.err = nil
	replay := doWebhookRequest(t, handler, http.MethodPost, "/api/v1/gitcode/events/delivery-fail/replay", nil, nil, webhookHumanCaller(1))
	if replay.Code != http.StatusOK {
		t.Fatalf("replay status=%d body=%s", replay.Code, replay.Body.String())
	}
	replayed := decodeWebhookResponse(t, replay)
	if replayed["status"] != gitcodewebhook.StatusProcessed {
		t.Fatalf("replay body: %s", replay.Body.String())
	}
	event := replayed["event"].(map[string]any)
	if event["replayed_by"] != "@alice:matrix" {
		t.Fatalf("replayed_by missing: %s", replay.Body.String())
	}
	// L2 humans may replay too (via POST replay), but cannot read? They can read.
	read := doWebhookRequest(t, handler, http.MethodGet, "/api/v1/gitcode/events/delivery-fail", nil, nil, webhookHumanCaller(2))
	if read.Code != http.StatusOK {
		t.Fatalf("L2 read status=%d", read.Code)
	}
}

type taggedError struct{ msg string }

func (e *taggedError) Error() string { return e.msg }

func TestGitCodeWebhookUnavailableWithoutConfig(t *testing.T) {
	t.Setenv("AGENTTEAMS_GITCODE_WEBHOOK_SECRET", "")
	deps := ServerDeps{OSS: ossfake.NewMemory()}
	handler := newGitCodeWebhookHandler(deps, audit.NewClient(nil))
	body := webhookPushBody()
	rec := doWebhookRequest(t, handler, http.MethodPost, "/api/v1/gitcode/webhook", body, webhookHeaders("push", "d", body), nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured status=%d body=%s", rec.Code, rec.Body.String())
	}

	t.Setenv("AGENTTEAMS_GITCODE_WEBHOOK_SECRET", "configured")
	handler = newGitCodeWebhookHandler(ServerDeps{}, audit.NewClient(nil))
	rec = doWebhookRequest(t, handler, http.MethodPost, "/api/v1/gitcode/webhook", body, webhookHeaders("push", "d", body), nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("no storage status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestGitCodeWebhookRejectsOversizedBody(t *testing.T) {
	handler, _ := newWebhookTestHandler(t, &stubWebhookDispatcher{})
	body := bytes.Repeat([]byte("a"), maxGitCodeWebhookBodyBytes+1)
	rec := doWebhookRequest(t, handler, http.MethodPost, "/api/v1/gitcode/webhook", body, webhookHeaders("push", "big", body), nil)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status=%d", rec.Code)
	}
}
