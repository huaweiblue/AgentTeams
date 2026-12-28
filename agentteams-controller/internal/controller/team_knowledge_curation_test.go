package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type fakeCurationSender struct {
	calls []struct {
		roomID, token, body string
		mentions            []string
	}
	err error
}

func (f *fakeCurationSender) SendMessageWithMentions(_ context.Context, roomID, token, body string, mentionUserIDs []string) error {
	f.calls = append(f.calls, struct {
		roomID, token, body string
		mentions            []string
	}{roomID: roomID, token: token, body: body, mentions: mentionUserIDs})
	return f.err
}

func TestKnowledgeCurationDue(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name     string
		lastSent string
		interval time.Duration
		want     bool
	}{
		{name: "never sent", interval: 24 * time.Hour, want: true},
		{name: "empty interval disables", interval: 0, want: false},
		{name: "not due", lastSent: "2026-12-26T09:00:00Z", interval: 24 * time.Hour, want: false},
		{name: "exactly due", lastSent: "2026-12-25T10:00:00Z", interval: 24 * time.Hour, want: true},
		{name: "overdue", lastSent: "2026-12-24T10:00:00Z", interval: 24 * time.Hour, want: true},
		{name: "invalid timestamp retries", lastSent: "not-a-time", interval: 24 * time.Hour, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := knowledgeCurationDue(tc.lastSent, tc.interval, now); got != tc.want {
				t.Fatalf("knowledgeCurationDue(%q, %v, %v) = %v, want %v", tc.lastSent, tc.interval, now, got, tc.want)
			}
		})
	}
}

func TestMaybeSendKnowledgeCuration(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	leaderMXID := "@ops-lead:at.huawei.blue"
	sender := &fakeCurationSender{}
	r := &TeamReconciler{
		KnowledgeCurationSender:   sender,
		KnowledgeCurationInterval: 24 * time.Hour,
	}
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "aidd-ops", Namespace: "agentteams-system"},
		Spec: v1beta1.TeamSpec{
			KnowledgeCuration: &v1beta1.TeamKnowledgeCurationSpec{Enabled: true},
		},
		Status: v1beta1.TeamStatus{
			TeamRoomID:  "!team:at.huawei.blue",
			LeaderReady: true,
			Knowledge: &v1beta1.KnowledgeStatus{
				Ready:             true,
				KnowledgeBaseID:   "kb-aidd-ops",
				KnowledgeBaseName: "AgentTeams aidd-ops 知识库",
			},
		},
	}
	leader := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-lead"},
		Status: v1beta1.WorkerStatus{
			MatrixUserID: leaderMXID,
			Knowledge:    &v1beta1.KnowledgeStatus{WriterReady: true},
		},
	}

	r.maybeSendKnowledgeCuration(context.Background(), team, leader, team.Status.TeamRoomID, "team-admin-token", now)
	if len(sender.calls) != 1 {
		t.Fatalf("sends = %d, want 1", len(sender.calls))
	}
	call := sender.calls[0]
	if call.roomID != "!team:at.huawei.blue" || call.token != "team-admin-token" {
		t.Errorf("room/token = %q/%q", call.roomID, call.token)
	}
	if len(call.mentions) != 1 || call.mentions[0] != leaderMXID {
		t.Errorf("mentions = %#v, want [%s]", call.mentions, leaderMXID)
	}
	if !strings.Contains(call.body, leaderMXID) || !strings.Contains(call.body, "AgentTeams aidd-ops 知识库") {
		t.Errorf("body missing mention or KB name: %q", call.body)
	}
	for _, want := range []string{
		"knowledge_base_id=kb-aidd-ops",
		"weknora-write",
		"list_documents(knowledge_base_id=kb-aidd-ops)",
		"update_document(knowledge_id=",
		"add_document(knowledge_base_id=kb-aidd-ops",
		`title="aidd-ops 团队知识 Digest"`,
		"不要使用 ops-ro",
		"不要为此创建 Task",
	} {
		if !strings.Contains(call.body, want) {
			t.Errorf("body missing %q: %q", want, call.body)
		}
	}
	if got := team.Status.LastKnowledgeCurationAt; got != "2026-12-26T10:00:00Z" {
		t.Errorf("lastKnowledgeCurationAt = %q", got)
	}

	// Within the interval: no second send.
	r.maybeSendKnowledgeCuration(context.Background(), team, leader, team.Status.TeamRoomID, "team-admin-token", now.Add(time.Hour))
	if len(sender.calls) != 1 {
		t.Fatalf("sends within interval = %d, want 1", len(sender.calls))
	}

	// After the interval: a new curation turn is due.
	next := now.Add(24 * time.Hour)
	r.maybeSendKnowledgeCuration(context.Background(), team, leader, team.Status.TeamRoomID, "team-admin-token", next)
	if len(sender.calls) != 2 {
		t.Fatalf("sends after interval = %d, want 2", len(sender.calls))
	}
	if got := team.Status.LastKnowledgeCurationAt; got != "2026-12-27T10:00:00Z" {
		t.Errorf("lastKnowledgeCurationAt after second send = %q", got)
	}

	// A leader without the write endpoint must not be woken.
	noWriter := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-lead"},
		Status:     v1beta1.WorkerStatus{MatrixUserID: leaderMXID},
	}
	team.Status.LastKnowledgeCurationAt = ""
	r.maybeSendKnowledgeCuration(context.Background(), team, noWriter, team.Status.TeamRoomID, "team-admin-token", now)
	if len(sender.calls) != 2 {
		t.Fatalf("sends for leader without writer = %d, want 2", len(sender.calls))
	}

	// A team without a provisioned KB ID cannot be curated.
	team.Status.LastKnowledgeCurationAt = ""
	team.Status.Knowledge.KnowledgeBaseID = ""
	r.maybeSendKnowledgeCuration(context.Background(), team, leader, team.Status.TeamRoomID, "team-admin-token", now)
	if len(sender.calls) != 2 {
		t.Fatalf("sends for team without KB ID = %d, want 2", len(sender.calls))
	}
}

func TestMaybeSendKnowledgeCurationRequiresOptIn(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	leaderMXID := "@ops-lead:at.huawei.blue"
	leader := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-lead"},
		Status: v1beta1.WorkerStatus{
			MatrixUserID: leaderMXID,
			Knowledge:    &v1beta1.KnowledgeStatus{WriterReady: true},
		},
	}
	cases := []struct {
		name string
		spec v1beta1.TeamSpec
	}{
		{name: "unset", spec: v1beta1.TeamSpec{}},
		{name: "explicitly disabled", spec: v1beta1.TeamSpec{KnowledgeCuration: &v1beta1.TeamKnowledgeCurationSpec{Enabled: false}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sender := &fakeCurationSender{}
			r := &TeamReconciler{
				KnowledgeCurationSender:   sender,
				KnowledgeCurationInterval: 24 * time.Hour,
			}
			team := &v1beta1.Team{
				ObjectMeta: metav1.ObjectMeta{Name: "aidd-ops", Namespace: "agentteams-system"},
				Spec:       tc.spec,
				Status: v1beta1.TeamStatus{
					TeamRoomID:  "!team:at.huawei.blue",
					LeaderReady: true,
					Knowledge: &v1beta1.KnowledgeStatus{
						Ready:             true,
						KnowledgeBaseID:   "kb-aidd-ops",
						KnowledgeBaseName: "AgentTeams aidd-ops 知识库",
					},
				},
			}
			r.maybeSendKnowledgeCuration(context.Background(), team, leader, team.Status.TeamRoomID, "team-admin-token", now)
			if len(sender.calls) != 0 {
				t.Fatalf("sends = %d, want 0 when curation is not enabled", len(sender.calls))
			}
			if team.Status.LastKnowledgeCurationAt != "" {
				t.Fatalf("lastKnowledgeCurationAt = %q, want empty", team.Status.LastKnowledgeCurationAt)
			}
		})
	}
}
