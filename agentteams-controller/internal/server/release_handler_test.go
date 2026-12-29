package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/releases"
)

type releaseFakeBuilder struct {
	calls int
}

func (f *releaseFakeBuilder) Trigger(_ context.Context, p releases.BuildParams) (string, error) {
	f.calls++
	return "queue/item/1", nil
}

type releaseFakeDeployer struct {
	payloads []releases.DeployPayload
}

func (f *releaseFakeDeployer) Deploy(_ context.Context, p releases.DeployPayload) error {
	f.payloads = append(f.payloads, p)
	return nil
}

type releaseFakeRollbacker struct {
	payloads []releases.RollbackPayload
}

func (f *releaseFakeRollbacker) Rollback(_ context.Context, p releases.RollbackPayload) error {
	f.payloads = append(f.payloads, p)
	return nil
}

const releaseTestSecret = "handler-secret"

func newReleaseTestHandler(t *testing.T) (http.Handler, *releaseFakeBuilder, *releaseFakeDeployer, *releaseFakeRollbacker) {
	t.Helper()
	builder := &releaseFakeBuilder{}
	deployer := &releaseFakeDeployer{}
	rollbacker := &releaseFakeRollbacker{}
	svc, err := releases.New(releases.Options{
		Storage:        ossfake.NewMemory(),
		Prefix:         "releases",
		CallbackSecret: releaseTestSecret,
		CallbackURL:    "https://controller.test/api/v1/releases/callback",
		Builder:        builder,
		Deployer:       deployer,
		Rollbacker:     rollbacker,
		Now:            func() time.Time { return time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("releases.New: %v", err)
	}
	return newReleaseHandlerFromService(svc), builder, deployer, rollbacker
}

func doReleaseRequest(t *testing.T, handler http.Handler, method, path string, caller *auth.CallerIdentity, body []byte, headers http.Header) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if headers != nil {
		for k, v := range headers {
			req.Header[http.CanonicalHeaderKey(k)] = v
		}
	}
	if caller != nil {
		req = withCaller(req, caller)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func releaseJSON(t *testing.T, payload any) []byte {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return body
}

func releaseDecode(t *testing.T, rec *httptest.ResponseRecorder, out any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
		t.Fatalf("decode %s: %v", rec.Body.String(), err)
	}
}

var (
	releaseAdmin  = &auth.CallerIdentity{Role: auth.RoleAdmin, Username: "admin", MatrixUserID: "@admin:test"}
	releaseHuman3 = &auth.CallerIdentity{Role: auth.RoleHuman, Username: "alice", MatrixUserID: "@alice:test", HumanPermissionLevel: 3}
	releaseHuman2 = &auth.CallerIdentity{Role: auth.RoleHuman, Username: "bob", MatrixUserID: "@bob:test", HumanPermissionLevel: 2}
	releaseWorker = &auth.CallerIdentity{Role: auth.RoleWorker, Username: "at-dev", WorkerName: "at-dev", MatrixUserID: "@at-dev:test", Team: "at-dev"}
)

func TestReleaseHandlerNotConfigured(t *testing.T) {
	t.Setenv("AGENTTEAMS_RELEASE_CALLBACK_SECRET", "")
	h := newReleaseHandler(ServerDeps{}, nil)
	rec := doReleaseRequest(t, h, http.MethodPost, "/api/v1/releases/trigger", releaseAdmin, []byte(`{}`), nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
}

func TestReleaseHandlerTriggerCallbackApproveRollback(t *testing.T) {
	handler, builder, deployer, rollbacker := newReleaseTestHandler(t)

	trigger := func(req releases.TriggerRequest, caller *auth.CallerIdentity) *httptest.ResponseRecorder {
		return doReleaseRequest(t, handler, http.MethodPost, "/api/v1/releases/trigger", caller, releaseJSON(t, req), http.Header{"Content-Type": {"application/json"}})
	}

	// Worker cannot trigger.
	rec := trigger(releases.TriggerRequest{App: "agentteams", Repo: "https://gitcode.com/a/b", Ref: "main", Version: "v1.0.0", Env: "staging", RequestID: "req-worker"}, releaseWorker)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("worker trigger status = %d, want 403", rec.Code)
	}

	staging := releases.TriggerRequest{App: "agentteams", Repo: "https://gitcode.com/a/b", Ref: "main", SHA: "abc123", Version: "v1.0.0", Env: "staging", RequestID: "req-s1"}
	rec = trigger(staging, releaseAdmin)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("trigger status = %d, want 202: %s", rec.Code, rec.Body.String())
	}
	var triggered struct {
		Release   releases.Release `json:"release"`
		Duplicate bool             `json:"duplicate"`
	}
	releaseDecode(t, rec, &triggered)
	if triggered.Release.ReleaseID == "" || triggered.Duplicate {
		t.Fatalf("unexpected trigger response: %+v", triggered)
	}
	if builder.calls != 1 {
		t.Fatalf("builder calls = %d", builder.calls)
	}
	// Duplicate returns 200 with duplicate=true.
	rec = trigger(staging, releaseAdmin)
	if rec.Code != http.StatusOK {
		t.Fatalf("duplicate trigger status = %d, want 200", rec.Code)
	}
	releaseDecode(t, rec, &triggered)
	if !triggered.Duplicate || builder.calls != 1 {
		t.Fatalf("duplicate not detected: %+v calls=%d", triggered, builder.calls)
	}

	// Callback without signature is rejected.
	callbackBody := releaseJSON(t, releases.CallbackRequest{ReleaseID: triggered.Release.ReleaseID, Status: "succeeded", Image: "harbor.test/app:v1.0.0", Digest: "sha256:1"})
	rec = doReleaseRequest(t, handler, http.MethodPost, "/api/v1/releases/callback", nil, callbackBody, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned callback status = %d, want 401", rec.Code)
	}
	// Signed callback stages the release.
	sig := releases.SignPayload(releaseTestSecret, callbackBody)
	rec = doReleaseRequest(t, handler, http.MethodPost, "/api/v1/releases/callback", nil, callbackBody, http.Header{"X-AgentTeams-Signature": {sig}})
	if rec.Code != http.StatusOK {
		t.Fatalf("callback status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Release releases.Release `json:"release"`
	}
	releaseDecode(t, rec, &got)
	if got.Release.Status != releases.StatusStaged {
		t.Fatalf("staging release status = %q, want staged", got.Release.Status)
	}

	// Worker and L2 human cannot read releases.
	if rec = doReleaseRequest(t, handler, http.MethodGet, "/api/v1/releases/"+triggered.Release.ReleaseID, releaseWorker, nil, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("worker read status = %d, want 403", rec.Code)
	}
	if rec = doReleaseRequest(t, handler, http.MethodGet, "/api/v1/releases/"+triggered.Release.ReleaseID, nil, nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous read status = %d, want 401", rec.Code)
	}
	if rec = doReleaseRequest(t, handler, http.MethodGet, "/api/v1/releases/"+triggered.Release.ReleaseID, releaseHuman2, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("human read status = %d, want 200", rec.Code)
	}

	// Production: trigger, callback → awaiting approval, then approve.
	prod := releases.TriggerRequest{App: "agentteams", Repo: "https://gitcode.com/a/b", Ref: "main", SHA: "def456", Version: "v1.1.0", Env: "prod", RequestID: "req-p1"}
	rec = trigger(prod, releaseAdmin)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("prod trigger status = %d, want 202", rec.Code)
	}
	releaseDecode(t, rec, &got)
	prodID := got.Release.ReleaseID
	prodBody := releaseJSON(t, releases.CallbackRequest{ReleaseID: prodID, Status: "succeeded", Image: "harbor.test/app:v1.1.0", Digest: "sha256:2"})
	rec = doReleaseRequest(t, handler, http.MethodPost, "/api/v1/releases/callback", nil, prodBody, http.Header{"X-AgentTeams-Signature": {releases.SignPayload(releaseTestSecret, prodBody)}})
	if rec.Code != http.StatusOK {
		t.Fatalf("prod callback status = %d, want 200", rec.Code)
	}
	releaseDecode(t, rec, &got)
	if got.Release.Status != releases.StatusAwaitingApproval {
		t.Fatalf("prod status = %q, want awaiting_approval", got.Release.Status)
	}
	if len(deployer.payloads) != 0 {
		t.Fatal("production deployed before approval")
	}
	// GET returns the approval payload for the gate.
	rec = doReleaseRequest(t, handler, http.MethodGet, "/api/v1/releases/"+prodID, releaseHuman3, nil, nil)
	var withApproval struct {
		Release  releases.Release `json:"release"`
		Approval map[string]any   `json:"approval"`
	}
	releaseDecode(t, rec, &withApproval)
	if withApproval.Approval["kind"] != "release_approval" || withApproval.Approval["reply_format"] != "com.agentteams.answer" {
		t.Fatalf("approval payload = %+v", withApproval.Approval)
	}

	approve := func(caller *auth.CallerIdentity) *httptest.ResponseRecorder {
		return doReleaseRequest(t, handler, http.MethodPost, "/api/v1/releases/"+prodID+"/approve", caller, []byte(`{"note":"ok"}`), http.Header{"Content-Type": {"application/json"}})
	}
	if rec = approve(releaseWorker); rec.Code != http.StatusForbidden {
		t.Fatalf("worker approve status = %d, want 403", rec.Code)
	}
	if rec = approve(releaseHuman2); rec.Code != http.StatusForbidden {
		t.Fatalf("L2 approve status = %d, want 403", rec.Code)
	}
	if rec = approve(releaseHuman3); rec.Code != http.StatusOK {
		t.Fatalf("L3 approve status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	releaseDecode(t, rec, &got)
	if got.Release.Status != releases.StatusDeployed || len(deployer.payloads) != 1 {
		t.Fatalf("approve result status=%q deploy=%d", got.Release.Status, len(deployer.payloads))
	}
	if deployer.payloads[0].ApprovedBy != "@alice:test" {
		t.Fatalf("deploy approver = %q", deployer.payloads[0].ApprovedBy)
	}

	// Rollback: worker forbidden, L3 allowed.
	rollback := func(caller *auth.CallerIdentity) *httptest.ResponseRecorder {
		return doReleaseRequest(t, handler, http.MethodPost, "/api/v1/releases/"+prodID+"/rollback", caller, []byte(`{"target_version":"v1.0.0","reason":"regression"}`), http.Header{"Content-Type": {"application/json"}})
	}
	if rec = rollback(releaseWorker); rec.Code != http.StatusForbidden {
		t.Fatalf("worker rollback status = %d, want 403", rec.Code)
	}
	if rec = rollback(releaseHuman3); rec.Code != http.StatusOK {
		t.Fatalf("rollback status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	releaseDecode(t, rec, &got)
	if got.Release.Status != releases.StatusRolledBack || len(rollbacker.payloads) != 1 || rollbacker.payloads[0].TargetVersion != "v1.0.0" {
		t.Fatalf("rollback result = %+v payloads=%+v", got.Release, rollbacker.payloads)
	}

	// Reject a second production release as L2 is forbidden, L3 succeeds.
	prod2 := releases.TriggerRequest{App: "agentteams", Repo: "https://gitcode.com/a/b", Ref: "main", SHA: "def789", Version: "v1.2.0", Env: "prod", RequestID: "req-p2"}
	rec = trigger(prod2, releaseAdmin)
	releaseDecode(t, rec, &got)
	id2 := got.Release.ReleaseID
	body2 := releaseJSON(t, releases.CallbackRequest{ReleaseID: id2, Status: "succeeded", Image: "harbor.test/app:v1.2.0", Digest: "sha256:3"})
	rec = doReleaseRequest(t, handler, http.MethodPost, "/api/v1/releases/callback", nil, body2, http.Header{"X-AgentTeams-Signature": {releases.SignPayload(releaseTestSecret, body2)}})
	if rec.Code != http.StatusOK {
		t.Fatalf("prod2 callback status = %d", rec.Code)
	}
	if rec = doReleaseRequest(t, handler, http.MethodPost, "/api/v1/releases/"+id2+"/reject", releaseHuman2, []byte(`{"reason":"no"}`), nil); rec.Code != http.StatusForbidden {
		t.Fatalf("L2 reject status = %d, want 403", rec.Code)
	}
	if rec = doReleaseRequest(t, handler, http.MethodPost, "/api/v1/releases/"+id2+"/reject", releaseHuman3, []byte(`{"reason":"no"}`), nil); rec.Code != http.StatusOK {
		t.Fatalf("L3 reject status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	releaseDecode(t, rec, &got)
	if got.Release.Status != releases.StatusRejected {
		t.Fatalf("rejected status = %q", got.Release.Status)
	}

	// Malformed and missing payloads.
	if rec = trigger(releases.TriggerRequest{App: "../x"}, releaseAdmin); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid trigger status = %d, want 400", rec.Code)
	}
	if rec = doReleaseRequest(t, handler, http.MethodGet, "/api/v1/releases/does-not-exist", releaseAdmin, nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("missing release status = %d, want 404", rec.Code)
	}
	if rec = doReleaseRequest(t, handler, http.MethodPost, "/api/v1/releases/trigger", releaseAdmin, []byte(`{not-json`), nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed body status = %d, want 400", rec.Code)
	}
}
