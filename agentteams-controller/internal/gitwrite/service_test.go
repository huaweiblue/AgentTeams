package gitwrite

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/casstore"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

type fakeExecutor struct {
	calls int
	out   json.RawMessage
	err   error
}

func (f *fakeExecutor) Execute(context.Context, *Request) (json.RawMessage, error) {
	f.calls++
	return f.out, f.err
}

type recordingRecorder struct {
	events []audit.Event
}

func (r *recordingRecorder) Record(_ context.Context, ev audit.Event) {
	r.events = append(r.events, ev)
}

type testClock struct{ now time.Time }

func (c *testClock) Now() time.Time { return c.now }

func newTestService(t *testing.T, executor Executor, recorder Recorder, clock *testClock) *Service {
	t.Helper()
	if clock == nil {
		clock = &testClock{now: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)}
	}
	return New(Options{
		Store:    casstore.New(ossfake.NewMemory(), "git-write"),
		Policy:   Policy{AllowedRepos: []string{"huaweiblue/AgentTeams"}, HeadPrefix: "at-squad/"},
		Executor: executor,
		Recorder: recorder,
		Now:      clock.Now,
	})
}

func createInput(tool Tool, arguments string) CreateInput {
	return CreateInput{
		TaskID:        "exec-64422ff453f7ed87e4b02774bc8fefb4",
		Worker:        "at-squad-developer",
		Team:          "at-squad",
		Repo:          "huaweiblue/AgentTeams",
		Base:          "main",
		Head:          "at-squad/20261229-1600-feat-git-write-broker",
		Tool:          tool,
		Arguments:     json.RawMessage(arguments),
		Requester:     "at-squad-developer",
		RequesterRole: "worker",
	}
}

func TestCreateIsIdempotentAndValidatesPolicy(t *testing.T) {
	exec := &fakeExecutor{out: json.RawMessage(`{"number":1}`)}
	svc := newTestService(t, exec, &recordingRecorder{}, nil)
	ctx := context.Background()

	first, created, err := svc.Create(ctx, createInput(ToolCreatePullRequest, `{"title":"feat: x","body":"b"}`))
	if err != nil || !created || first.ID == "" {
		t.Fatalf("create: created=%v err=%v", created, err)
	}
	second, created, err := svc.Create(ctx, createInput(ToolCreatePullRequest, `{"title":"feat: x","body":"b"}`))
	if err != nil || created || second.ID != first.ID {
		t.Fatalf("idempotent create: created=%v id=%s want=%s err=%v", created, second.ID, first.ID, err)
	}
	req, err := svc.Get(ctx, first.ID)
	if err != nil || req.Status != StatusPending || req.Revision != 1 {
		t.Fatalf("get: %+v err=%v", req, err)
	}

	cases := []struct {
		name string
		in   CreateInput
		want error
	}{
		{"repo not allowed", func() CreateInput { in := createInput(ToolCreateBranch, `{}`); in.Repo = "other/repo"; return in }(), ErrRepoNotAllowed},
		{"head not prefixed", func() CreateInput { in := createInput(ToolCreateBranch, `{}`); in.Head = "feature/x"; return in }(), ErrInvalid},
		{"head equals base", func() CreateInput {
			in := createInput(ToolCreateBranch, `{}`)
			in.Head = "at-squad/x"
			in.Base = "at-squad/x"
			return in
		}(), ErrInvalid},
		{"secret in args", createInput(ToolCreateOrUpdateFile, `{"path":"a.txt","content":"x","message":"m","token":"leak"}`), ErrInvalid},
		{"unknown arg", createInput(ToolCreateBranch, `{"evil":true}`), ErrInvalid},
		{"missing task", func() CreateInput { in := createInput(ToolCreateBranch, `{}`); in.TaskID = ""; return in }(), ErrInvalid},
		{"bad repo format", func() CreateInput { in := createInput(ToolCreateBranch, `{}`); in.Repo = "no-slash"; return in }(), ErrInvalid},
	}
	for _, tc := range cases {
		if _, _, err := svc.Create(ctx, tc.in); !errors.Is(err, tc.want) {
			t.Errorf("%s: err=%v want %v", tc.name, err, tc.want)
		}
	}
}

func TestCreateForcesDraftPullRequests(t *testing.T) {
	svc := newTestService(t, &fakeExecutor{}, nil, nil)
	req, _, err := svc.Create(context.Background(), createInput(ToolCreatePullRequest, `{"title":"t","draft":false}`))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	var args map[string]any
	if err := json.Unmarshal(req.Arguments, &args); err != nil {
		t.Fatalf("arguments: %v", err)
	}
	if draft, _ := args["draft"].(bool); !draft {
		t.Fatalf("draft was not forced: %s", req.Arguments)
	}
}

func TestSelfApprovalBlockedAndApproveExecutesOnce(t *testing.T) {
	exec := &fakeExecutor{out: json.RawMessage(`{"number":42,"draft":true}`)}
	rec := &recordingRecorder{}
	svc := newTestService(t, exec, rec, nil)
	ctx := context.Background()
	req, _, err := svc.Create(ctx, createInput(ToolCreatePullRequest, `{"title":"t"}`))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	worker := Actor{Who: "at-squad-developer", Role: "worker", MatrixUserID: "@dev:team"}
	if _, err := svc.Decide(ctx, req.ID, true, worker, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("worker approve: err=%v want ErrForbidden", err)
	}
	leader := Actor{Who: "at-squad-leader", Role: "team-leader"}
	if _, err := svc.Decide(ctx, req.ID, true, leader, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("leader approve: err=%v want ErrForbidden", err)
	}
	selfHuman := Actor{Who: "at-squad-developer", Role: "human", HumanLevel: 2, MatrixUserID: "at-squad-developer"}
	if _, err := svc.Decide(ctx, req.ID, true, selfHuman, ""); !errors.Is(err, ErrSelfApproval) {
		t.Fatalf("self approval: err=%v want ErrSelfApproval", err)
	}
	before := exec.calls
	human := Actor{Who: "alice", Role: "human", HumanLevel: 2, MatrixUserID: "@alice:team"}
	approved, err := svc.Decide(ctx, req.ID, true, human, "ok")
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if approved.Status != StatusExecuted || approved.Attempts != 1 || exec.calls != before+1 {
		t.Fatalf("approved=%+v calls=%d", approved, exec.calls)
	}
	if string(approved.Result) != `{"number":42,"draft":true}` {
		t.Fatalf("result=%s", approved.Result)
	}
	again, err := svc.Execute(ctx, req.ID, human)
	if err != nil || again.Status != StatusExecuted || exec.calls != before+1 {
		t.Fatalf("idempotent execute: %+v calls=%d err=%v", again, exec.calls, err)
	}
	if _, err := svc.Decide(ctx, req.ID, true, human, ""); !errors.Is(err, ErrState) {
		t.Fatalf("second decide: err=%v want ErrState", err)
	}
	if len(rec.events) == 0 {
		t.Fatalf("expected audit events")
	}
}

func TestRejectedAndUnapprovedRequestsNeverExecute(t *testing.T) {
	exec := &fakeExecutor{out: json.RawMessage(`{"ok":true}`)}
	svc := newTestService(t, exec, nil, nil)
	ctx := context.Background()
	req, _, _ := svc.Create(ctx, createInput(ToolCreateBranch, `{}`))
	human := Actor{Who: "alice", Role: "human", HumanLevel: 1, MatrixUserID: "@alice:team"}
	if _, err := svc.Execute(ctx, req.ID, human); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("execute unapproved: %v", err)
	}
	rejected, err := svc.Decide(ctx, req.ID, false, human, "no")
	if err != nil || rejected.Status != StatusRejected {
		t.Fatalf("reject: %+v err=%v", rejected, err)
	}
	if _, err := svc.Execute(ctx, req.ID, human); !errors.Is(err, ErrState) {
		t.Fatalf("execute rejected: %v", err)
	}
	if exec.calls != 0 {
		t.Fatalf("executor called %d times", exec.calls)
	}
}

func TestFailedExecutionIsRetriedUpToTheLimit(t *testing.T) {
	exec := &fakeExecutor{err: errors.New("GitCode API returned HTTP 502: bad gateway")}
	svc := newTestService(t, exec, nil, nil)
	ctx := context.Background()
	req, _, _ := svc.Create(ctx, createInput(ToolCreateBranch, `{}`))
	human := Actor{Who: "alice", Role: "human", HumanLevel: 1}
	failed, err := svc.Decide(ctx, req.ID, true, human, "")
	if err != nil || failed.Status != StatusFailed || failed.Attempts != 1 {
		t.Fatalf("first failure: %+v err=%v", failed, err)
	}
	if !strings.Contains(failed.Error, "HTTP 502") {
		t.Fatalf("error=%q", failed.Error)
	}
	second, err := svc.Execute(ctx, req.ID, human)
	if err != nil || second.Status != StatusFailed || second.Attempts != 2 {
		t.Fatalf("second failure: %+v err=%v", second, err)
	}
	exec.err = nil
	exec.out = json.RawMessage(`{"name":"at-squad/x"}`)
	done, err := svc.Execute(ctx, req.ID, human)
	if err != nil || done.Status != StatusExecuted || done.Attempts != 3 || done.Error != "" {
		t.Fatalf("successful retry: %+v err=%v", done, err)
	}
	if exec.calls != 3 {
		t.Fatalf("executor calls=%d want 3", exec.calls)
	}
}

func TestAttemptLimitIsEnforced(t *testing.T) {
	exec := &fakeExecutor{err: errors.New("down")}
	svc := newTestService(t, exec, nil, nil)
	svc.policy.MaxAttempts = 1
	ctx := context.Background()
	req, _, _ := svc.Create(ctx, createInput(ToolCreateBranch, `{}`))
	human := Actor{Who: "alice", Role: "human", HumanLevel: 1}
	if _, err := svc.Decide(ctx, req.ID, true, human, ""); err != nil {
		t.Fatalf("decide: %v", err)
	}
	if _, err := svc.Execute(ctx, req.ID, human); !errors.Is(err, ErrAttemptsExhausted) {
		t.Fatalf("execute after limit: err=%v", err)
	}
	if exec.calls != 1 {
		t.Fatalf("executor calls=%d", exec.calls)
	}
}

func TestExpiryBlocksApprovalAndExecution(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)}
	exec := &fakeExecutor{out: json.RawMessage(`{"ok":true}`)}
	svc := newTestService(t, exec, nil, clock)
	ctx := context.Background()
	req, _, _ := svc.Create(ctx, createInput(ToolCreateBranch, `{}`))
	clock.now = clock.now.Add(11 * time.Minute)
	human := Actor{Who: "alice", Role: "human", HumanLevel: 1}
	if _, err := svc.Decide(ctx, req.ID, true, human, ""); !errors.Is(err, ErrExpired) {
		t.Fatalf("approve expired: %v", err)
	}
	stored, err := svc.Get(ctx, req.ID)
	if err != nil || stored.Status != StatusExpired {
		t.Fatalf("status=%s err=%v", stored.Status, err)
	}
	req2, _, _ := svc.Create(ctx, createInput(ToolCreateBranch, `{"description":"fresh"}`))
	clock.now = clock.now.Add(11 * time.Minute)
	if _, err := svc.Execute(ctx, req2.ID, human); !errors.Is(err, ErrExpired) {
		t.Fatalf("execute pending expired: %v", err)
	}
	if exec.calls != 0 {
		t.Fatalf("executor must not run for expired requests, calls=%d", exec.calls)
	}
}

func TestStaleProcessingClaimIsTakeoverable(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)}
	exec := &fakeExecutor{out: json.RawMessage(`{"ok":true}`)}
	svc := newTestService(t, exec, nil, clock)
	ctx := context.Background()
	req, _, _ := svc.Create(ctx, createInput(ToolCreateBranch, `{}`))
	if _, err := svc.update(ctx, req.ID, func(cur *Request) error {
		cur.Status = StatusProcessing
		cur.Attempts = 1
		cur.UpdatedAt = nowString(clock.now.Add(-5 * time.Minute))
		return nil
	}); err != nil {
		t.Fatalf("seed processing: %v", err)
	}
	human := Actor{Who: "alice", Role: "human", HumanLevel: 1}
	done, err := svc.Execute(ctx, req.ID, human)
	if err != nil {
		t.Fatalf("takeover: %v", err)
	}
	if done.Status != StatusExecuted || done.Attempts != 2 || exec.calls != 1 {
		t.Fatalf("takeover result: %+v calls=%d", done, exec.calls)
	}
}

func TestCreateExecutorErrorsDoNotLeakSecrets(t *testing.T) {
	exec := &fakeExecutor{err: errors.New("upstream echoed bearer tok_live_secret in body")}
	svc := newTestService(t, exec, nil, nil)
	ctx := context.Background()
	req, _, _ := svc.Create(ctx, createInput(ToolCreateBranch, `{}`))
	human := Actor{Who: "alice", Role: "human", HumanLevel: 1}
	failed, err := svc.Decide(ctx, req.ID, true, human, "")
	if err != nil || failed.Status != StatusFailed {
		t.Fatalf("decide: %+v err=%v", failed, err)
	}
	if strings.Contains(failed.Error, "tok_live_secret") {
		t.Fatalf("executor error leaked a secret into the ledger: %q", failed.Error)
	}
	if len(failed.Error) > 1000 {
		t.Fatalf("executor error is not bounded: %d bytes", len(failed.Error))
	}
}
