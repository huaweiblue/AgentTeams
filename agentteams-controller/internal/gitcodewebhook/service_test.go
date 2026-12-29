package gitcodewebhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

const testSecret = "webhook-secret"

type fakeDispatcher struct {
	calls int
	err   error
	got   []Event
}

func (f *fakeDispatcher) Dispatch(_ context.Context, ev Event) error {
	f.calls++
	f.got = append(f.got, ev)
	return f.err
}

func fixedNow() time.Time { return time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC) }

func testService(t *testing.T, dispatcher Dispatcher) (*Service, *ossfake.Memory) {
	t.Helper()
	mem := ossfake.NewMemory()
	svc, err := New(Options{
		Storage:     mem,
		Secret:      testSecret,
		Now:         fixedNow,
		MaxAttempts: 2,
		Backoff:     func(int) time.Duration { return 0 },
		Sleep:       func(context.Context, time.Duration) error { return nil },
		Dispatcher:  dispatcher,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return svc, mem
}

func signedHeaders(event, delivery string, body []byte) map[string][]string {
	mac := hmac.New(sha256.New, []byte(testSecret))
	mac.Write(body)
	h := map[string][]string{
		"X-GitCode-Event":     {event},
		"X-GitCode-Delivery":  {delivery},
		"X-GitCode-Signature": {"sha256=" + hex.EncodeToString(mac.Sum(nil))},
	}
	return h
}

func pushBody(repo, ref, sha, timestamp string) []byte {
	return []byte(`{"ref":"` + ref + `","after":"` + sha + `","repository":{"full_name":"` + repo + `"},"head_commit":{"id":"` + sha + `","timestamp":"` + timestamp + `"}}`)
}

func TestIngestPushDispatchesCodeSyncAndDeduplicates(t *testing.T) {
	dispatcher := &fakeDispatcher{}
	svc, mem := testService(t, dispatcher)
	body := pushBody("huaweiblue/AgentTeams", "refs/heads/at-squad/feature", "abc123", "2026-12-29T10:00:00Z")
	headers := signedHeaders("push", "delivery-1", body)

	result, err := svc.Ingest(context.Background(), headers, body)
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if result.Duplicate || result.Event.Status != StatusProcessed {
		t.Fatalf("unexpected result: %+v", result)
	}
	if len(result.Event.Intents) != 1 || result.Event.Intents[0] != IntentCodeSync {
		t.Fatalf("intents = %v, want [code_sync]", result.Event.Intents)
	}
	if dispatcher.calls != 1 || dispatcher.got[0].Repo != "huaweiblue/AgentTeams" {
		t.Fatalf("dispatcher calls=%d got=%+v", dispatcher.calls, dispatcher.got)
	}

	again, err := svc.Ingest(context.Background(), headers, body)
	if err != nil {
		t.Fatalf("duplicate ingest: %v", err)
	}
	if !again.Duplicate || again.Status != StatusProcessed {
		t.Fatalf("duplicate result: %+v", again)
	}
	if dispatcher.calls != 1 {
		t.Fatalf("duplicate delivery dispatched again: calls=%d", dispatcher.calls)
	}
	stored, err := svc.Get(context.Background(), "delivery-1")
	if err != nil || stored.Status != StatusProcessed {
		t.Fatalf("stored event err=%v ev=%+v", err, stored)
	}
	if _, err := mem.GetObject(context.Background(), "control/gitcode-events/events/delivery-1.json"); err != nil {
		t.Fatalf("ledger object missing: %v", err)
	}
}

func TestInvalidSignatureAndEventRejected(t *testing.T) {
	svc, _ := testService(t, &fakeDispatcher{})
	body := pushBody("huaweiblue/AgentTeams", "refs/heads/at-squad/feature", "abc123", "2026-12-29T10:00:00Z")

	if _, err := svc.Ingest(context.Background(), map[string][]string{"X-GitCode-Event": {"push"}}, body); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("missing signature err = %v, want ErrInvalidSignature", err)
	}
	bad := signedHeaders("push", "d-bad", body)
	bad["X-GitCode-Signature"] = []string{"sha256=" + "deadbeef"}
	if _, err := svc.Ingest(context.Background(), bad, body); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("bad signature err = %v, want ErrInvalidSignature", err)
	}
	unknown := signedHeaders("deployment", "d-unknown", body)
	if _, err := svc.Ingest(context.Background(), unknown, body); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("unknown event err = %v, want ErrInvalidEvent", err)
	}
	invalidJSON := []byte("{not-json")
	if _, err := svc.Ingest(context.Background(), signedHeaders("push", "d-json", invalidJSON), invalidJSON); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("invalid json err = %v, want ErrInvalidEvent", err)
	}
	if VerifySignature(nil, signedHeaders("push", "x", body), body) {
		t.Fatal("empty secret must fail closed")
	}
	hub := http.Header{"X-Hub-Signature-256": []string{"sha256=" + signedHeaders("push", "x", body)["X-GitCode-Signature"][0][7:]},
		"X-GitCode-Event": {"push"}, "X-GitCode-Delivery": {"d-hub"}}
	if !VerifySignature([]byte(testSecret), hub, body) {
		t.Fatal("X-Hub-Signature-256 should verify")
	}
}

func TestOutOfOrderEventIsStale(t *testing.T) {
	dispatcher := &fakeDispatcher{}
	svc, _ := testService(t, dispatcher)
	ctx := context.Background()

	newerBody := pushBody("huaweiblue/AgentTeams", "refs/heads/at-squad/feature", "newer", "2026-12-29T10:00:00Z")
	if _, err := svc.Ingest(ctx, signedHeaders("push", "d-newer", newerBody), newerBody); err != nil {
		t.Fatalf("newer ingest: %v", err)
	}
	olderBody := pushBody("huaweiblue/AgentTeams", "refs/heads/at-squad/feature", "older", "2026-12-29T09:00:00Z")
	result, err := svc.Ingest(ctx, signedHeaders("push", "d-older", olderBody), olderBody)
	if err != nil {
		t.Fatalf("older ingest: %v", err)
	}
	if result.Event.Status != StatusStale || !result.Event.OutOfOrder {
		t.Fatalf("older result: %+v", result.Event)
	}
	betweenBody := pushBody("huaweiblue/AgentTeams", "refs/heads/at-squad/feature", "between", "2026-12-29T09:30:00Z")
	between, err := svc.Ingest(ctx, signedHeaders("push", "d-between", betweenBody), betweenBody)
	if err != nil {
		t.Fatalf("between ingest: %v", err)
	}
	if between.Event.Status != StatusStale {
		t.Fatalf("between result: %+v", between.Event)
	}
	if dispatcher.calls != 1 {
		t.Fatalf("stale events dispatched: calls=%d", dispatcher.calls)
	}

	// A different ref has its own ordering state.
	otherRef := pushBody("huaweiblue/AgentTeams", "refs/heads/at-squad/other", "other", "2026-12-29T08:00:00Z")
	other, err := svc.Ingest(ctx, signedHeaders("push", "d-other", otherRef), otherRef)
	if err != nil {
		t.Fatalf("other ref ingest: %v", err)
	}
	if other.Event.Status != StatusProcessed {
		t.Fatalf("other ref result: %+v", other.Event)
	}
	if dispatcher.calls != 2 {
		t.Fatalf("calls=%d, want 2", dispatcher.calls)
	}
}

func TestDispatchFailureDeadLettersAndReplayRecovers(t *testing.T) {
	dispatcher := &fakeDispatcher{err: errors.New("downstream exploded with Bearer super-secret-token and token=abc123")}
	svc, mem := testService(t, dispatcher)
	ctx := context.Background()
	body := pushBody("huaweiblue/AgentTeams", "refs/heads/at-squad/feature", "abc123", "2026-12-29T10:00:00Z")

	result, err := svc.Ingest(ctx, signedHeaders("push", "d-fail", body), body)
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if result.Event.Status != StatusDeadLettered || result.Event.Attempts != 2 {
		t.Fatalf("dead letter result: %+v", result.Event)
	}
	if result.Event.DeadLetterKey == "" {
		t.Fatal("dead letter key missing")
	}
	if _, err := mem.GetObject(ctx, "control/gitcode-events/"+result.Event.DeadLetterKey); err != nil {
		t.Fatalf("dead letter object missing: %v", err)
	}
	if dispatcher.calls != 2 {
		t.Fatalf("calls=%d, want 2 bounded attempts", dispatcher.calls)
	}
	if got := result.Event.Error; got == "" || containsAny(got, "super-secret-token", "abc123") {
		t.Fatalf("stored error not redacted: %q", got)
	}

	// Non-dead-lettered replay is rejected.
	dispatcher.err = nil
	processedBody := pushBody("huaweiblue/AgentTeams", "refs/heads/at-squad/feature", "ok", "2026-12-29T11:00:00Z")
	if _, err := svc.Ingest(ctx, signedHeaders("push", "d-ok", processedBody), processedBody); err != nil {
		t.Fatalf("processed ingest: %v", err)
	}
	if _, err := svc.Replay(ctx, "d-ok", "@admin:matrix"); !errors.Is(err, ErrNotDeadLettered) {
		t.Fatalf("replay processed err = %v, want ErrNotDeadLettered", err)
	}

	replayed, err := svc.Replay(ctx, "d-fail", "@admin:matrix")
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if replayed.Status != StatusProcessed || replayed.ReplayedBy != "@admin:matrix" {
		t.Fatalf("replayed: %+v", replayed)
	}
	if replayed.Attempts != 1 || replayed.Error != "" || replayed.DeadLetterKey != "" {
		t.Fatalf("replay did not reset attempt state: %+v", replayed)
	}
	if dispatcher.calls != 4 { // 2 failed + 1 processed + 1 replay
		t.Fatalf("calls=%d, want 4", dispatcher.calls)
	}
}

func containsAny(s string, needles ...string) bool {
	for _, n := range needles {
		if n != "" && contains(s, n) {
			return true
		}
	}
	return false
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestIntentsForEventTypes(t *testing.T) {
	cases := []struct {
		name    string
		event   string
		action  string
		payload map[string]any
		want    []string
	}{
		{"push", "push", "", map[string]any{}, []string{IntentCodeSync}},
		{"pr opened", "pull_request", "opened", map[string]any{}, []string{IntentPendingReminder}},
		{"pr merged", "pull_request", "closed", map[string]any{"pull_request": map[string]any{"merged": true}}, []string{IntentCodeSync}},
		{"pr merged action", "merge_request", "merged", map[string]any{}, []string{IntentCodeSync}},
		{"pr synchronized", "pull_request", "synchronize", map[string]any{}, []string{IntentCodeSync}},
		{"issue opened", "issue", "opened", map[string]any{}, []string{IntentPendingReminder}},
		{"issue closed", "issue", "closed", map[string]any{}, nil},
		{"release", "release", "published", map[string]any{}, []string{IntentRelease}},
		{"tag push", "tag_push", "", map[string]any{}, []string{IntentRelease}},
		{"comment", "issue_comment", "created", map[string]any{}, nil},
	}
	for _, tc := range cases {
		got := intentsFor(tc.event, tc.action, tc.payload)
		if len(got) != len(tc.want) {
			t.Errorf("%s: intents=%v want=%v", tc.name, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("%s: intents=%v want=%v", tc.name, got, tc.want)
			}
		}
	}
}

func TestNoIntentsMarksProcessedWithoutDispatch(t *testing.T) {
	dispatcher := &fakeDispatcher{}
	svc, _ := testService(t, dispatcher)
	body := []byte(`{"action":"created","issue":{"number":1},"repository":{"full_name":"huaweiblue/AgentTeams"}}`)
	result, err := svc.Ingest(context.Background(), signedHeaders("issue_comment", "d-comment", body), body)
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if result.Event.Status != StatusProcessed || dispatcher.calls != 0 {
		t.Fatalf("result=%+v calls=%d", result.Event, dispatcher.calls)
	}
}

func TestTimestampsFromPayloadVariants(t *testing.T) {
	body := []byte(`{"action":"opened","pull_request":{"number":7,"updated_at":"2026-12-29T09:30:00+08:00","head":{"ref":"at-squad/feature","sha":"prsha"}},"repository":{"full_name":"huaweiblue/AgentTeams"}}`)
	svc, _ := testService(t, &fakeDispatcher{})
	result, err := svc.Ingest(context.Background(), signedHeaders("pull_request", "d-pr", body), body)
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	want := time.Date(2026, 12, 29, 1, 30, 0, 0, time.UTC)
	if !result.Event.Timestamp.Equal(want) {
		t.Fatalf("timestamp = %s, want %s", result.Event.Timestamp, want)
	}
	if result.Event.Ref != "at-squad/feature" || result.Event.Sha != "prsha" {
		t.Fatalf("ref=%q sha=%q", result.Event.Ref, result.Event.Sha)
	}
}
