package controller

import (
	"context"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/knowledge"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type fakeKnowledgeProvisioner struct {
	last    knowledge.EnsureAgentRequest
	replies []*knowledge.EnsureAgentResponse
	revoked []string
}

func (f *fakeKnowledgeProvisioner) EnsureTeam(context.Context, string) (*knowledge.EnsureTeamResponse, error) {
	return &knowledge.EnsureTeamResponse{}, nil
}

func (f *fakeKnowledgeProvisioner) EnsureAgent(_ context.Context, req knowledge.EnsureAgentRequest) (*knowledge.EnsureAgentResponse, error) {
	f.last = req
	if len(f.replies) == 0 {
		return nil, context.Canceled
	}
	reply := *f.replies[0]
	if len(f.replies) > 1 {
		f.replies = f.replies[1:]
	}
	return &reply, nil
}

func (f *fakeKnowledgeProvisioner) RevokeAgent(_ context.Context, team, worker, endpointID string) error {
	f.revoked = append(f.revoked, team+"/"+worker+"/"+endpointID)
	return nil
}

func newKnowledgeTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("add v1beta1 scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	return scheme
}

func TestReconcileWorkerKnowledgeStoresTokenOnce(t *testing.T) {
	scheme := newKnowledgeTestScheme(t)
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "alpha-dev",
			Namespace: "default",
			UID:       types.UID("worker-uid"),
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(worker).Build()
	prov := &fakeKnowledgeProvisioner{replies: []*knowledge.EnsureAgentResponse{{
		TenantID:          42,
		TenantName:        "agentteams-alpha",
		KnowledgeBaseID:   "kb-1",
		KnowledgeBaseName: "alpha-knowledge",
		EndpointID:        "ep-1",
		EndpointName:      "agentteams-alpha-dev",
		MCPURL:            "http://weknora/mcp/ep-1",
		Token:             "tok-secret",
	}}}
	ctx := context.Background()

	server, err := reconcileWorkerKnowledge(ctx, c, prov, worker, "alpha")
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if server == nil || server.Name != knowledge.MCPServerName || server.Headers["Authorization"] != "Bearer tok-secret" {
		t.Fatalf("server = %+v", server)
	}
	if !prov.last.RotateToken || prov.last.EndpointID != "" {
		t.Fatalf("first request = %+v, want a token rotation without an endpoint id", prov.last)
	}
	if worker.Status.Knowledge == nil || !worker.Status.Knowledge.Ready || worker.Status.Knowledge.SecretName != "knowledge-alpha-dev" {
		t.Fatalf("status = %+v", worker.Status.Knowledge)
	}
	var secret corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "knowledge-alpha-dev"}, &secret); err != nil {
		t.Fatalf("get secret: %v", err)
	}
	if got := string(secret.Data[knowledgeSecretToken]); got != "tok-secret" {
		t.Fatalf("stored token = %q", got)
	}
	if !metav1.IsControlledBy(&secret, worker) {
		t.Fatal("secret is not owned by the worker")
	}

	// A steady-state reconcile reuses the stored token and does not rotate.
	prov.replies = []*knowledge.EnsureAgentResponse{{
		TenantID:        42,
		KnowledgeBaseID: "kb-1",
		EndpointID:      "ep-1",
		MCPURL:          "http://weknora/mcp/ep-1",
	}}
	server, err = reconcileWorkerKnowledge(ctx, c, prov, worker, "alpha")
	if err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if prov.last.RotateToken || prov.last.EndpointID != "ep-1" {
		t.Fatalf("second request = %+v, want the stored endpoint without rotation", prov.last)
	}
	if server == nil || server.Headers["Authorization"] != "Bearer tok-secret" {
		t.Fatalf("server after steady state = %+v", server)
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "knowledge-alpha-dev"}, &secret); err != nil {
		t.Fatalf("get secret after steady state: %v", err)
	}
	if got := string(secret.Data[knowledgeSecretToken]); got != "tok-secret" {
		t.Fatalf("token changed during steady state: %q", got)
	}
}

func TestReconcileWorkerKnowledgeRevokesOldTeam(t *testing.T) {
	scheme := newKnowledgeTestScheme(t)
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "alpha-dev", Namespace: "default", UID: "worker-uid"},
		Status: v1beta1.WorkerStatus{Knowledge: &v1beta1.KnowledgeStatus{
			Team: "old", EndpointID: "ep-old", SecretName: "knowledge-alpha-dev", Ready: true,
		}},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "knowledge-alpha-dev"},
		Data: map[string][]byte{
			knowledgeSecretToken:      []byte("old-token"),
			knowledgeSecretEndpointID: []byte("ep-old"),
			knowledgeSecretTeam:       []byte("old"),
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(worker, secret).Build()
	prov := &fakeKnowledgeProvisioner{replies: []*knowledge.EnsureAgentResponse{{
		TenantID: 43, KnowledgeBaseID: "kb-2", EndpointID: "ep-new", MCPURL: "http://weknora/mcp/ep-new", Token: "new-token",
	}}}
	server, err := reconcileWorkerKnowledge(context.Background(), c, prov, worker, "new")
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(prov.revoked) != 1 || prov.revoked[0] != "old/alpha-dev/ep-old" {
		t.Fatalf("revoked = %v, want old endpoint", prov.revoked)
	}
	if server == nil || server.Headers["Authorization"] != "Bearer new-token" {
		t.Fatalf("server = %+v, want new token", server)
	}
	if worker.Status.Knowledge == nil || worker.Status.Knowledge.Team != "new" || worker.Status.Knowledge.EndpointID != "ep-new" {
		t.Fatalf("status = %+v", worker.Status.Knowledge)
	}
}

func TestWithKnowledgeMCPServerReplacesAndCopies(t *testing.T) {
	original := v1beta1.WorkerSpec{McpServers: []v1beta1.MCPServer{{Name: "ops", URL: "http://ops"}}}
	server := &v1beta1.MCPServer{Name: knowledge.MCPServerName, URL: "http://weknora", Headers: map[string]string{"Authorization": "Bearer x"}}
	got := withKnowledgeMCPServer(original, server)
	if len(got.McpServers) != 2 || got.McpServers[1].Name != knowledge.MCPServerName {
		t.Fatalf("servers = %+v", got.McpServers)
	}
	if len(original.McpServers) != 1 {
		t.Fatal("original spec was mutated")
	}
	replaced := withKnowledgeMCPServer(got, &v1beta1.MCPServer{Name: knowledge.MCPServerName, URL: "http://new"})
	if len(replaced.McpServers) != 2 || replaced.McpServers[1].URL != "http://new" {
		t.Fatalf("replaced = %+v", replaced.McpServers)
	}
}

func TestKnowledgeSecretNameIsDNSLabel(t *testing.T) {
	for _, name := range []string{"a", "short-name", strings.Repeat("x", 63), strings.Repeat("y", 80)} {
		got := knowledgeSecretName(name)
		if len(got) > 63 || strings.HasPrefix(got, "-") || strings.HasSuffix(got, "-") {
			t.Errorf("knowledgeSecretName(%q) = %q (len %d) is not a DNS label", name, got, len(got))
		}
	}
}

func TestKnowledgeMCPServerForWorkerRequiresReadyStatus(t *testing.T) {
	scheme := newKnowledgeTestScheme(t)
	worker := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "alpha", Namespace: "default"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(worker).Build()
	got, err := knowledgeMCPServerForWorker(context.Background(), c, worker)
	if err != nil || got != nil {
		t.Fatalf("without status: server=%+v err=%v", got, err)
	}
	worker.Status.Knowledge = &v1beta1.KnowledgeStatus{Ready: true, SecretName: "knowledge-alpha", MCPURL: "http://weknora/mcp/ep"}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "knowledge-alpha"},
		Data:       map[string][]byte{knowledgeSecretToken: []byte("tok")},
	}
	c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(worker, secret).Build()
	got, err = knowledgeMCPServerForWorker(context.Background(), c, worker)
	if err != nil {
		t.Fatalf("with status: %v", err)
	}
	if got == nil || got.Headers["Authorization"] != "Bearer tok" {
		t.Fatalf("server = %+v", got)
	}
}
