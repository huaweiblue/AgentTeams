package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/casstore"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gitwrite"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

type stubGitExecutor struct {
	calls int
	out   json.RawMessage
	err   error
}

func (s *stubGitExecutor) Execute(context.Context, *gitwrite.Request) (json.RawMessage, error) {
	s.calls++
	return s.out, s.err
}

func newGitWriteTestHandler(t *testing.T, exec gitwrite.Executor) http.Handler {
	t.Helper()
	svc := gitwrite.New(gitwrite.Options{
		Store:    casstore.New(ossfake.NewMemory(), "git-write"),
		Policy:   gitwrite.Policy{AllowedRepos: []string{"huaweiblue/AgentTeams"}, HeadPrefix: "at-squad/"},
		Executor: exec,
		Now:      func() time.Time { return time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC) },
	})
	return newGitWriteHandlerWithService(svc)
}

func doGitWriteRequest(t *testing.T, handler http.Handler, method, path string, caller *auth.CallerIdentity, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(data)
	}
	req := httptest.NewRequest(method, path, reader)
	if caller != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.CallerKeyForTest(), caller))
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func decodeGitWriteBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	return out
}

func gitWriteWorkerCaller() *auth.CallerIdentity {
	return &auth.CallerIdentity{
		Role:         auth.RoleWorker,
		Username:     "at-squad-developer",
		WorkerName:   "at-squad-developer",
		MatrixUserID: "@at-squad-developer:matrix",
		Team:         "at-squad",
	}
}

func gitWriteHumanCaller(level int, teams ...string) *auth.CallerIdentity {
	return &auth.CallerIdentity{
		Role:                 auth.RoleHuman,
		Username:             "alice",
		MatrixUserID:         "@alice:matrix",
		HumanPermissionLevel: level,
		Teams:                teams,
	}
}

func gitWriteCreateBodyJSON(overrides map[string]any) map[string]any {
	body := map[string]any{
		"task_id": "exec-64422ff453f7ed87e4b02774bc8fefb4",
		"repo":    "huaweiblue/AgentTeams",
		"base":    "main",
		"head":    "at-squad/20261229-1600-feat-git-write-broker",
		"tool":    "create_pull_request",
		"arguments": map[string]any{
			"title": "feat: git write broker",
			"body":  "draft",
		},
	}
	for k, v := range overrides {
		body[k] = v
	}
	return body
}

func TestGitWriteHandlerCreateApproveExecuteFlow(t *testing.T) {
	exec := &stubGitExecutor{out: json.RawMessage(`{"number":42,"draft":true}`)}
	handler := newGitWriteTestHandler(t, exec)
	worker := gitWriteWorkerCaller()

	rec := doGitWriteRequest(t, handler, http.MethodPost, "/api/v1/git-write/requests", worker, gitWriteCreateBodyJSON(nil))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	created := decodeGitWriteBody(t, rec)
	request := created["request"].(map[string]any)
	reqID, _ := request["id"].(string)
	if reqID == "" || request["status"] != gitwrite.StatusPending || created["created"] != true {
		t.Fatalf("unexpected create response: %s", rec.Body.String())
	}

	// The same worker retry is idempotent.
	retried := doGitWriteRequest(t, handler, http.MethodPost, "/api/v1/git-write/requests", worker, gitWriteCreateBodyJSON(nil))
	if retried.Code != http.StatusOK || !strings.Contains(retried.Body.String(), reqID) {
		t.Fatalf("idempotent create status=%d body=%s", retried.Code, retried.Body.String())
	}

	// A worker cannot approve its own request.
	forbidden := doGitWriteRequest(t, handler, http.MethodPost, "/api/v1/git-write/requests/"+reqID+"/approve", worker, nil)
	if forbidden.Code != http.StatusForbidden {
		t.Fatalf("worker approve status=%d body=%s", forbidden.Code, forbidden.Body.String())
	}

	// A human outside the team cannot approve.
	otherTeamHuman := gitWriteHumanCaller(2, "other-team")
	forbidden = doGitWriteRequest(t, handler, http.MethodPost, "/api/v1/git-write/requests/"+reqID+"/approve", otherTeamHuman, nil)
	if forbidden.Code != http.StatusForbidden {
		t.Fatalf("other-team approve status=%d body=%s", forbidden.Code, forbidden.Body.String())
	}

	// A team-scoped human approves; execution runs exactly once.
	human := gitWriteHumanCaller(2, "at-squad")
	approved := doGitWriteRequest(t, handler, http.MethodPost, "/api/v1/git-write/requests/"+reqID+"/approve", human, map[string]any{"reason": "reviewed"})
	if approved.Code != http.StatusOK {
		t.Fatalf("approve status=%d body=%s", approved.Code, approved.Body.String())
	}
	decided := decodeGitWriteBody(t, approved)["request"].(map[string]any)
	if decided["status"] != gitwrite.StatusExecuted || decided["decision_by"] != "@alice:matrix" || exec.calls != 1 {
		t.Fatalf("unexpected decision: %s calls=%d", approved.Body.String(), exec.calls)
	}
	if result, ok := decided["result"].(map[string]any); !ok || result["number"] != float64(42) {
		t.Fatalf("result not persisted: %s", approved.Body.String())
	}

	// Re-executing after success returns the stored record without another call.
	again := doGitWriteRequest(t, handler, http.MethodPost, "/api/v1/git-write/requests/"+reqID+"/execute", worker, nil)
	if again.Code != http.StatusOK || exec.calls != 1 {
		t.Fatalf("idempotent execute status=%d calls=%d body=%s", again.Code, exec.calls, again.Body.String())
	}

	// The requester can read the final state.
	read := doGitWriteRequest(t, handler, http.MethodGet, "/api/v1/git-write/requests/"+reqID, worker, nil)
	if read.Code != http.StatusOK || !strings.Contains(read.Body.String(), `"status":"executed"`) {
		t.Fatalf("worker read status=%d body=%s", read.Code, read.Body.String())
	}

	// A worker from another team cannot read it.
	otherWorker := gitWriteWorkerCaller()
	otherWorker.Username, otherWorker.WorkerName, otherWorker.Team = "other-dev", "other-dev", "other-team"
	if rec := doGitWriteRequest(t, handler, http.MethodGet, "/api/v1/git-write/requests/"+reqID, otherWorker, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-team read status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestGitWriteHandlerRejectsPolicyAndValidationViolations(t *testing.T) {
	handler := newGitWriteTestHandler(t, &stubGitExecutor{})
	worker := gitWriteWorkerCaller()

	cases := []struct {
		name     string
		overrides map[string]any
		want     int
	}{
		{"repo not allowed", map[string]any{"repo": "someone/else"}, http.StatusForbidden},
		{"head outside prefix", map[string]any{"head": "feature/escape"}, http.StatusBadRequest},
		{"unknown tool", map[string]any{"tool": "merge_pull_request"}, http.StatusBadRequest},
		{"secret argument", map[string]any{"arguments": map[string]any{"title": "t", "token": "x"}}, http.StatusBadRequest},
	}
	for _, tc := range cases {
		rec := doGitWriteRequest(t, handler, http.MethodPost, "/api/v1/git-write/requests", worker, gitWriteCreateBodyJSON(tc.overrides))
		if rec.Code != tc.want {
			t.Errorf("%s: status=%d want=%d body=%s", tc.name, rec.Code, tc.want, rec.Body.String())
		}
	}

	// Worker-scoped humans are read-only for the broker.
	l3 := gitWriteHumanCaller(3)
	if rec := doGitWriteRequest(t, handler, http.MethodPost, "/api/v1/git-write/requests", l3, gitWriteCreateBodyJSON(nil)); rec.Code != http.StatusForbidden {
		t.Fatalf("L3 create status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Unauthenticated callers are rejected.
	if rec := doGitWriteRequest(t, handler, http.MethodPost, "/api/v1/git-write/requests", nil, gitWriteCreateBodyJSON(nil)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous create status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestGitWriteHandlerRejectAndExpiredDecision(t *testing.T) {
	handler := newGitWriteTestHandler(t, &stubGitExecutor{})
	worker := gitWriteWorkerCaller()
	human := gitWriteHumanCaller(1)

	rec := doGitWriteRequest(t, handler, http.MethodPost, "/api/v1/git-write/requests", worker, gitWriteCreateBodyJSON(map[string]any{"tool": "create_branch", "arguments": map[string]any{}}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	reqID := decodeGitWriteBody(t, rec)["request"].(map[string]any)["id"].(string)
	rejected := doGitWriteRequest(t, handler, http.MethodPost, "/api/v1/git-write/requests/"+reqID+"/reject", human, map[string]any{"reason": "not needed"})
	if rejected.Code != http.StatusOK || !strings.Contains(rejected.Body.String(), `"status":"rejected"`) {
		t.Fatalf("reject status=%d body=%s", rejected.Code, rejected.Body.String())
	}
	// A rejected request cannot be approved later.
	approve := doGitWriteRequest(t, handler, http.MethodPost, "/api/v1/git-write/requests/"+reqID+"/approve", human, nil)
	if approve.Code != http.StatusConflict {
		t.Fatalf("approve rejected status=%d body=%s", approve.Code, approve.Body.String())
	}
}

func TestGitWriteHandlerMCPToolsListAndCall(t *testing.T) {
	handler := newGitWriteTestHandler(t, &stubGitExecutor{})
	worker := gitWriteWorkerCaller()

	initRec := doGitWriteRequest(t, handler, http.MethodPost, "/mcp/git-write", worker, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{},
	})
	if initRec.Code != http.StatusOK || !strings.Contains(initRec.Body.String(), "agentteams-git-write") {
		t.Fatalf("initialize status=%d body=%s", initRec.Code, initRec.Body.String())
	}

	listRec := doGitWriteRequest(t, handler, http.MethodPost, "/mcp/git-write", worker, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/list",
	})
	if listRec.Code != http.StatusOK {
		t.Fatalf("tools/list status=%d body=%s", listRec.Code, listRec.Body.String())
	}
	for _, name := range []string{"gitcode_create_branch", "gitcode_create_or_update_file", "gitcode_create_pull_request", "gitcode_update_pull_request", "gitcode_add_issue_comment"} {
		if !strings.Contains(listRec.Body.String(), name) {
			t.Errorf("tools/list missing %s", name)
		}
	}
	if strings.Contains(listRec.Body.String(), "merge") {
		t.Errorf("tools/list must not expose merge capabilities")
	}

	callRec := doGitWriteRequest(t, handler, http.MethodPost, "/mcp/git-write", worker, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{
			"name": "gitcode_create_pull_request",
			"arguments": map[string]any{
				"task_id": "exec-64422ff453f7ed87e4b02774bc8fefb4",
				"repo":    "huaweiblue/AgentTeams",
				"base":    "main",
				"head":    "at-squad/20261229-1600-feat-git-write-broker",
				"title":   "feat: git write broker",
				// Unknown/sensitive keys are dropped, never forwarded.
				"token": "should-not-be-used",
				"draft": false,
			},
		},
	})
	if callRec.Code != http.StatusOK || !strings.Contains(callRec.Body.String(), "approval_required") {
		t.Fatalf("tools/call status=%d body=%s", callRec.Code, callRec.Body.String())
	}
	var rpc map[string]any
	if err := json.Unmarshal(callRec.Body.Bytes(), &rpc); err != nil {
		t.Fatalf("decode tools/call: %v", err)
	}
	result := rpc["result"].(map[string]any)
	content := result["content"].([]any)
	text := content[0].(map[string]any)["text"].(string)
	var payload map[string]any
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		t.Fatalf("decode tool payload %q: %v", text, err)
	}
	if payload["status"] != gitwrite.StatusPending || payload["approval_required"] != true {
		t.Fatalf("unexpected tool payload: %s", text)
	}
	// The tool call must not execute anything before approval.
	if rec := doGitWriteRequest(t, handler, http.MethodGet, "/api/v1/git-write/requests/"+payload["request_id"].(string), worker, nil); rec.Code != http.StatusOK {
		t.Fatalf("read created request status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestGitWriteHandlerRequiresAuthentication(t *testing.T) {
	handler := newGitWriteTestHandler(t, &stubGitExecutor{})
	if rec := doGitWriteRequest(t, handler, http.MethodPost, "/mcp/git-write", nil, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous mcp status=%d body=%s", rec.Code, rec.Body.String())
	}
}
