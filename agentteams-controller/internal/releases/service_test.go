package releases

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

const testSecret = "release-callback-secret"

type fakeBuilder struct {
	mu    sync.Mutex
	calls []BuildParams
	err   error
}

func (f *fakeBuilder) Trigger(_ context.Context, p BuildParams) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, p)
	if f.err != nil {
		return "", f.err
	}
	return "queue/item/7", nil
}

func (f *fakeBuilder) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type fakeDeployer struct {
	mu    sync.Mutex
	calls []DeployPayload
	err   error
}

func (f *fakeDeployer) Deploy(_ context.Context, p DeployPayload) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, p)
	return f.err
}

func (f *fakeDeployer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type fakeRollbacker struct {
	mu    sync.Mutex
	calls []RollbackPayload
	err   error
}

func (f *fakeRollbacker) Rollback(_ context.Context, p RollbackPayload) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, p)
	return f.err
}

type fakeNotifier struct {
	mu    sync.Mutex
	count int
	last  Release
}

func (f *fakeNotifier) ApprovalRequested(_ context.Context, rel Release) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count++
	f.last = rel
}

type fakeRecorder struct {
	mu     sync.Mutex
	events []audit.Event
}

func (f *fakeRecorder) Record(_ context.Context, ev audit.Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, ev)
}

func (f *fakeRecorder) actions() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.events))
	for _, ev := range f.events {
		out = append(out, ev.Action)
	}
	return out
}

func (f *fakeRecorder) countAction(action string) int {
	n := 0
	for _, a := range f.actions() {
		if a == action {
			n++
		}
	}
	return n
}

type testRig struct {
	svc      *Service
	builder  *fakeBuilder
	deployer *fakeDeployer
	rollback *fakeRollbacker
	notifier *fakeNotifier
	recorder *fakeRecorder
}

func newTestRig(t *testing.T, mutate func(*Options)) *testRig {
	t.Helper()
	rig := &testRig{
		builder:  &fakeBuilder{},
		deployer: &fakeDeployer{},
		rollback: &fakeRollbacker{},
		notifier: &fakeNotifier{},
		recorder: &fakeRecorder{},
	}
	base := time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC)
	var tick time.Duration
	opts := Options{
		Storage:        ossfake.NewMemory(),
		CallbackSecret: testSecret,
		CallbackURL:    "https://controller.example/api/v1/releases/callback",
		Builder:        rig.builder,
		Deployer:       rig.deployer,
		Rollbacker:     rig.rollback,
		Notifier:       rig.notifier,
		Recorder:       rig.recorder,
		Now: func() time.Time {
			tick += time.Second
			return base.Add(tick)
		},
	}
	if mutate != nil {
		mutate(&opts)
	}
	svc, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rig.svc = svc
	return rig
}

var (
	adminActor = Actor{Who: "admin", Role: "admin"}
	humanL3    = Actor{Who: "@alice:test", Role: "human", HumanLevel: 3}
	humanL2    = Actor{Who: "@bob:test", Role: "human", HumanLevel: 2}
	worker     = Actor{Who: "at-dev", Role: "worker"}
)

func stagingRequest(version string) TriggerRequest {
	return TriggerRequest{
		App:       "agentteams-controller",
		Repo:      "https://gitcode.com/huaweiblue/AgentTeams",
		Ref:       "main",
		SHA:       "abcdef123456",
		Tag:       "v" + version,
		Version:   version,
		Env:       "staging",
		RequestID: "req-" + version,
	}
}

func prodRequest(version string) TriggerRequest {
	req := stagingRequest(version)
	req.Env = "prod"
	return req
}

func callbackBody(t *testing.T, releaseID, status, image, digest, logs, message string) []byte {
	t.Helper()
	body, err := json.Marshal(CallbackRequest{
		ReleaseID: releaseID,
		Status:    status,
		Image:     image,
		Digest:    digest,
		LogsURL:   logs,
		Message:   message,
	})
	if err != nil {
		t.Fatalf("marshal callback: %v", err)
	}
	return body
}

func signedHeaders(body []byte) http.Header {
	h := http.Header{}
	h.Set("X-AgentTeams-Signature", SignPayload(testSecret, body))
	return h
}

func TestTriggerStagingIsIdempotentAndCallbackStages(t *testing.T) {
	ctx := context.Background()
	rig := newTestRig(t, nil)

	rel, dup, err := rig.svc.Trigger(ctx, stagingRequest("v1.2.3"), adminActor)
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if dup {
		t.Fatal("first trigger reported duplicate")
	}
	if rel.Status != StatusTriggered || rel.JenkinsJob != "queue/item/7" {
		t.Fatalf("unexpected release: %+v", rel)
	}
	if rig.builder.count() != 1 {
		t.Fatalf("builder calls = %d, want 1", rig.builder.count())
	}
	if rig.builder.calls[0].ImageTag != "v1.2.3" || rig.builder.calls[0].CallbackURL == "" {
		t.Fatalf("unexpected build params: %+v", rig.builder.calls[0])
	}
	if rig.recorder.countAction("release.triggered") != 1 {
		t.Fatalf("audit actions = %v", rig.recorder.actions())
	}

	again, dup, err := rig.svc.Trigger(ctx, stagingRequest("v1.2.3"), adminActor)
	if err != nil {
		t.Fatalf("duplicate Trigger: %v", err)
	}
	if !dup || again.ReleaseID != rel.ReleaseID {
		t.Fatalf("duplicate = %v id=%q want id=%q", dup, again.ReleaseID, rel.ReleaseID)
	}
	if rig.builder.count() != 1 {
		t.Fatalf("duplicate trigger started another build: %d", rig.builder.count())
	}

	changed := stagingRequest("v1.2.3")
	changed.Version = "v9.9.9"
	if _, _, err := rig.svc.Trigger(ctx, changed, adminActor); !errors.Is(err, ErrConflict) {
		t.Fatalf("wrong-version replay err = %v, want ErrConflict", err)
	}

	body := callbackBody(t, rel.ReleaseID, "succeeded", "harbor2.huawei.blue/aidd/components/agentteams-controller:v1.2.3", "sha256:abc", "https://ci.example/job/1", "")
	staged, err := rig.svc.Callback(ctx, signedHeaders(body), body)
	if err != nil {
		t.Fatalf("Callback: %v", err)
	}
	if staged.Status != StatusStaged || staged.StagedAt == nil || staged.Digest != "sha256:abc" {
		t.Fatalf("unexpected staged release: %+v", staged)
	}
	if rig.notifier.count != 0 {
		t.Fatalf("staging release notified approval gate")
	}
	if rig.deployer.count() != 0 {
		t.Fatalf("staging release deployed production")
	}

	// Duplicate callback is a no-op.
	dupStaged, err := rig.svc.Callback(ctx, signedHeaders(body), body)
	if err != nil {
		t.Fatalf("duplicate Callback: %v", err)
	}
	if dupStaged.Status != StatusStaged || rig.recorder.countAction("release.staged") != 1 {
		t.Fatalf("duplicate callback changed state: %+v actions=%v", dupStaged, rig.recorder.actions())
	}
}

func TestCallbackRejectsBadSignatureUnknownReleaseAndFailure(t *testing.T) {
	ctx := context.Background()
	rig := newTestRig(t, nil)

	rel, _, err := rig.svc.Trigger(ctx, stagingRequest("v1.0.0"), adminActor)
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	body := callbackBody(t, rel.ReleaseID, "succeeded", "img", "sha256:1", "", "")
	bad := http.Header{}
	bad.Set("X-AgentTeams-Signature", "sha256=deadbeef")
	if _, err := rig.svc.Callback(ctx, bad, body); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("bad signature err = %v, want ErrInvalidSignature", err)
	}
	unknown := callbackBody(t, "rel-does-not-exist", "succeeded", "img", "sha256:1", "", "")
	if _, err := rig.svc.Callback(ctx, signedHeaders(unknown), unknown); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown release err = %v, want ErrNotFound", err)
	}
	failedBody := callbackBody(t, rel.ReleaseID, "failed", "", "", "", "token=abc123 build broke")
	failed, err := rig.svc.Callback(ctx, signedHeaders(failedBody), failedBody)
	if err != nil {
		t.Fatalf("failure Callback: %v", err)
	}
	if failed.Status != StatusFailed {
		t.Fatalf("status = %q, want failed", failed.Status)
	}
	if strings.Contains(failed.Error, "abc123") || !strings.Contains(failed.Error, "[redacted]") {
		t.Fatalf("error was not redacted: %q", failed.Error)
	}
	if rig.recorder.countAction("release.failed") != 1 {
		t.Fatalf("audit actions = %v", rig.recorder.actions())
	}
}

func TestProductionReleaseRequiresHumanApprovalAndDeploysAfterApproval(t *testing.T) {
	ctx := context.Background()
	rig := newTestRig(t, nil)

	rel, _, err := rig.svc.Trigger(ctx, prodRequest("v2.0.0"), adminActor)
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	body := callbackBody(t, rel.ReleaseID, "succeeded", "harbor2.test/app:v2.0.0", "sha256:prod1", "https://ci.example/job/2", "")
	awaiting, err := rig.svc.Callback(ctx, signedHeaders(body), body)
	if err != nil {
		t.Fatalf("Callback: %v", err)
	}
	if awaiting.Status != StatusAwaitingApproval {
		t.Fatalf("status = %q, want awaiting_approval", awaiting.Status)
	}
	if rig.deployer.count() != 0 {
		t.Fatalf("production deployed before approval")
	}
	if rig.notifier.count != 1 || rig.notifier.last.ReleaseID != rel.ReleaseID {
		t.Fatalf("approval notifier count=%d", rig.notifier.count)
	}
	payload := ApprovalPayload(awaiting)
	if payload["kind"] != "release_approval" || payload["reply_format"] != "com.agentteams.answer" {
		t.Fatalf("unexpected approval payload: %+v", payload)
	}
	params, _ := payload["parameters"].(map[string]any)
	if params["digest"] != "sha256:prod1" {
		t.Fatalf("approval parameters = %+v", params)
	}

	// Worker, L2 human, and the requester cannot approve.
	for name, actor := range map[string]Actor{"worker": worker, "human-l2": humanL2, "requester": adminActor} {
		if _, err := rig.svc.Approve(ctx, rel.ReleaseID, actor, ""); !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s approve err = %v, want ErrForbidden", name, err)
		}
	}
	if rig.deployer.count() != 0 {
		t.Fatalf("forbidden approval deployed production")
	}

	deployed, err := rig.svc.Approve(ctx, rel.ReleaseID, humanL3, "ship it")
	if err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if deployed.Status != StatusDeployed || deployed.ApprovedBy != humanL3.Who || deployed.DeployedAt == nil {
		t.Fatalf("unexpected deployed release: %+v", deployed)
	}
	if rig.deployer.count() != 1 {
		t.Fatalf("deploy calls = %d, want 1", rig.deployer.count())
	}
	dep := rig.deployer.calls[0]
	if dep.Digest != "sha256:prod1" || dep.ApprovedBy != humanL3.Who || dep.Image != "harbor2.test/app:v2.0.0" {
		t.Fatalf("unexpected deploy payload: %+v", dep)
	}
	if _, err := rig.svc.Approve(ctx, rel.ReleaseID, humanL3, ""); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("second approve err = %v, want ErrInvalidState", err)
	}
	if rig.deployer.count() != 1 {
		t.Fatalf("second approve redeployed")
	}
	for _, action := range []string{"release.triggered", "release.awaiting_approval", "release.approved", "release.prod_deploying", "release.deployed"} {
		if rig.recorder.countAction(action) != 1 {
			t.Fatalf("audit %s count = %d actions=%v", action, rig.recorder.countAction(action), rig.recorder.actions())
		}
	}
}

func TestRejectAndRollback(t *testing.T) {
	ctx := context.Background()
	rig := newTestRig(t, nil)

	rel, _, err := rig.svc.Trigger(ctx, prodRequest("v3.0.0"), adminActor)
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	body := callbackBody(t, rel.ReleaseID, "succeeded", "harbor2.test/app:v3.0.0", "sha256:prod3", "", "")
	if _, err := rig.svc.Callback(ctx, signedHeaders(body), body); err != nil {
		t.Fatalf("Callback: %v", err)
	}
	// Rollback before approval is not allowed.
	if _, err := rig.svc.Rollback(ctx, rel.ReleaseID, humanL3, "v2.0.0", "nope"); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("early rollback err = %v, want ErrInvalidState", err)
	}
	rejected, err := rig.svc.Reject(ctx, rel.ReleaseID, humanL3, "not this time")
	if err != nil {
		t.Fatalf("Reject: %v", err)
	}
	if rejected.Status != StatusRejected || rejected.RejectedBy != humanL3.Who {
		t.Fatalf("unexpected rejected release: %+v", rejected)
	}
	if _, err := rig.svc.Approve(ctx, rel.ReleaseID, humanL3, ""); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("approve rejected release err = %v, want ErrInvalidState", err)
	}
	if rig.deployer.count() != 0 {
		t.Fatalf("rejected release deployed")
	}

	// Deploy a second production release, then roll it back.
	rel2, _, err := rig.svc.Trigger(ctx, prodRequest("v3.1.0"), adminActor)
	if err != nil {
		t.Fatalf("Trigger rel2: %v", err)
	}
	body2 := callbackBody(t, rel2.ReleaseID, "succeeded", "harbor2.test/app:v3.1.0", "sha256:prod31", "", "")
	if _, err := rig.svc.Callback(ctx, signedHeaders(body2), body2); err != nil {
		t.Fatalf("Callback rel2: %v", err)
	}
	if _, err := rig.svc.Approve(ctx, rel2.ReleaseID, humanL3, ""); err != nil {
		t.Fatalf("Approve rel2: %v", err)
	}
	rolled, err := rig.svc.Rollback(ctx, rel2.ReleaseID, humanL3, "v3.0.0", "regression")
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if rolled.Status != StatusRolledBack || rolled.RollbackTo != "v3.0.0" || rolled.RolledBackBy != humanL3.Who {
		t.Fatalf("unexpected rolled back release: %+v", rolled)
	}
	if len(rig.rollback.calls) != 1 || rig.rollback.calls[0].TargetVersion != "v3.0.0" {
		t.Fatalf("rollback payloads = %+v", rig.rollback.calls)
	}
	if rig.recorder.countAction("release.rolled_back") != 1 {
		t.Fatalf("audit actions = %v", rig.recorder.actions())
	}
	// Workers and L2 humans cannot roll back.
	if _, err := rig.svc.Rollback(ctx, rel2.ReleaseID, worker, "v3.0.0", ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("worker rollback err = %v, want ErrForbidden", err)
	}
	if _, err := rig.svc.Rollback(ctx, rel2.ReleaseID, humanL2, "v3.0.0", ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("L2 rollback err = %v, want ErrForbidden", err)
	}
}

func TestTriggerValidationForbiddenAndBuildFailure(t *testing.T) {
	ctx := context.Background()
	rig := newTestRig(t, nil)

	for name, mutate := range map[string]func(*TriggerRequest){
		"bad-env":       func(r *TriggerRequest) { r.Env = "dev" },
		"bad-app":       func(r *TriggerRequest) { r.App = "../evil" },
		"bad-version":   func(r *TriggerRequest) { r.Version = "v 1" },
		"bad-ref":       func(r *TriggerRequest) { r.Ref = "main;rm -rf" },
		"missing-repo":  func(r *TriggerRequest) { r.Repo = "" },
		"bad-requestid": func(r *TriggerRequest) { r.RequestID = "req/1" },
	} {
		req := stagingRequest("v4.0.0")
		mutate(&req)
		if _, _, err := rig.svc.Trigger(ctx, req, adminActor); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("%s err = %v, want ErrInvalidInput", name, err)
		}
	}
	if _, _, err := rig.svc.Trigger(ctx, stagingRequest("v4.0.0"), worker); !errors.Is(err, ErrForbidden) {
		t.Fatalf("worker trigger err = %v, want ErrForbidden", err)
	}

	// A failed Jenkins trigger leaves a failed record and returns the error.
	rig.builder.err = errors.New("jenkins down: token=topsecret")
	failed, dup, err := rig.svc.Trigger(ctx, stagingRequest("v4.1.0"), adminActor)
	if err == nil || dup {
		t.Fatalf("expected build error, got err=%v dup=%v", err, dup)
	}
	if failed.Status != StatusFailed || !strings.Contains(failed.Error, "[redacted]") || strings.Contains(failed.Error, "topsecret") {
		t.Fatalf("unexpected failed release: %+v", failed)
	}
	if rig.recorder.countAction("release.failed") != 1 {
		t.Fatalf("audit actions = %v", rig.recorder.actions())
	}
	got, err := rig.svc.Get(ctx, failed.ReleaseID)
	if err != nil || got.Status != StatusFailed {
		t.Fatalf("Get failed release: %+v err=%v", got, err)
	}
}

func TestTriggerWithoutBuilderIsNotConfigured(t *testing.T) {
	ctx := context.Background()
	rig := newTestRig(t, func(o *Options) { o.Builder = nil })
	if _, _, err := rig.svc.Trigger(ctx, stagingRequest("v5.0.0"), adminActor); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("err = %v, want ErrNotConfigured", err)
	}
}

func TestRollbackWithoutRollbackerIsNotConfigured(t *testing.T) {
	ctx := context.Background()
	rig := newTestRig(t, func(o *Options) { o.Rollbacker = nil })
	rel, _, err := rig.svc.Trigger(ctx, prodRequest("v5.1.0"), adminActor)
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	body := callbackBody(t, rel.ReleaseID, "succeeded", "img", "sha256:5", "", "")
	if _, err := rig.svc.Callback(ctx, signedHeaders(body), body); err != nil {
		t.Fatalf("Callback: %v", err)
	}
	if _, err := rig.svc.Approve(ctx, rel.ReleaseID, humanL3, ""); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if _, err := rig.svc.Rollback(ctx, rel.ReleaseID, humanL3, "v5.0.0", ""); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("err = %v, want ErrNotConfigured", err)
	}
}

func TestConcurrentApprovalDeploysOnce(t *testing.T) {
	ctx := context.Background()
	rig := newTestRig(t, nil)
	rel, _, err := rig.svc.Trigger(ctx, prodRequest("v6.0.0"), adminActor)
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	body := callbackBody(t, rel.ReleaseID, "succeeded", "img", "sha256:6", "", "")
	if _, err := rig.svc.Callback(ctx, signedHeaders(body), body); err != nil {
		t.Fatalf("Callback: %v", err)
	}
	approvers := []Actor{
		{Who: "@alice:test", Role: "human", HumanLevel: 3},
		{Who: "@carol:test", Role: "human", HumanLevel: 3},
	}
	errs := make([]error, len(approvers))
	var wg sync.WaitGroup
	for i, actor := range approvers {
		wg.Add(1)
		go func(i int, actor Actor) {
			defer wg.Done()
			_, errs[i] = rig.svc.Approve(ctx, rel.ReleaseID, actor, "")
		}(i, actor)
	}
	wg.Wait()
	succeeded := 0
	for _, err := range errs {
		if err == nil {
			succeeded++
		} else if !errors.Is(err, ErrInvalidState) {
			t.Fatalf("unexpected concurrent approve error: %v", err)
		}
	}
	if succeeded != 1 || rig.deployer.count() != 1 {
		t.Fatalf("concurrent approvals: succeeded=%d deploy=%d", succeeded, rig.deployer.count())
	}
}

func TestVerifySignatureHeaders(t *testing.T) {
	body := []byte(`{"release_id":"rel-1"}`)
	sig := SignPayload(testSecret, body)
	for name, header := range map[string]http.Header{
		"agentteams": {"X-Agentteams-Signature": {sig}},
		"github":     {"X-Hub-Signature-256": {sig}},
		"bare-hex":   {"X-AgentTeams-Signature": {strings.TrimPrefix(sig, "sha256=")}},
	} {
		if !VerifySignature(testSecret, header, body) {
			t.Fatalf("%s: expected valid signature", name)
		}
	}
	if VerifySignature(testSecret, http.Header{"X-AgentTeams-Signature": {sig}}, []byte(`{"release_id":"rel-2"}`)) {
		t.Fatal("signature accepted for different body")
	}
	if VerifySignature("", http.Header{"X-AgentTeams-Signature": {sig}}, body) {
		t.Fatal("empty secret accepted")
	}
	if !errors.Is(ErrConflict, ErrConflict) || oss.ErrPreconditionFailed == nil {
		t.Fatal("sanity import usage")
	}
}
