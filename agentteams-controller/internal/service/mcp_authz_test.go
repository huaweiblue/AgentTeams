package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakeclient "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// mcpAuthzTestNow is outside UTC so the tests also pin the UTC normalisation.
var mcpAuthzTestNow = time.Date(2026, 12, 26, 11, 0, 0, 0, time.FixedZone("CST", 8*60*60))

const (
	mcpAuthzOpsURL = "http://gw/mcp-servers/mcp-ops-ro/mcp"

	// mcpAuthzOpsPolicy is the aggregated policy of mcpAuthzTestWorkers and
	// mcpAuthzTestManagers for the mcp-ops-ro target.
	mcpAuthzOpsPolicy = `{"version":1,"service":"mcp-ops-ro","generatedAt":"2026-12-26T03:00:00Z","agents":` +
		`[{"name":"manager","kind":"Manager","consumer":"manager","allow":["k8s_*","wiki_*"]},` +
		`{"name":"beta","kind":"Worker","consumer":"worker-beta","allow":["*"]},` +
		`{"name":"gamma","kind":"Worker","consumer":"worker-gamma-x","allow":["*"],"deny":["merge_*"]},` +
		`{"name":"ops-lead","kind":"Worker","consumer":"worker-ops-lead","allow":["*"],"deny":["jenkins_*"]}]}`
)

func mcpAuthzTestWorkers() []v1beta1.Worker {
	return []v1beta1.Worker{
		{ObjectMeta: metav1.ObjectMeta{Name: "ops-lead", Namespace: "agentteams"}, Spec: v1beta1.WorkerSpec{McpServers: []v1beta1.MCPServer{
			{Name: "ops", URL: mcpAuthzOpsURL, Authz: &v1beta1.MCPAuthorization{Allow: []string{"*"}, Deny: []string{"jenkins_*"}}},
		}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "beta", Namespace: "agentteams"}, Spec: v1beta1.WorkerSpec{McpServers: []v1beta1.MCPServer{
			{Name: "ops", URL: mcpAuthzOpsURL},
		}}},
		// gamma overrides the consumer name its gateway requests carry.
		{ObjectMeta: metav1.ObjectMeta{Name: "gamma", Namespace: "agentteams"}, Spec: v1beta1.WorkerSpec{WorkerName: "gamma-x", McpServers: []v1beta1.MCPServer{
			{Name: "ops", URL: mcpAuthzOpsURL, Authz: &v1beta1.MCPAuthorization{Deny: []string{"merge_*"}}},
		}}},
		// delta binds the service without a URL and is skipped.
		{ObjectMeta: metav1.ObjectMeta{Name: "delta", Namespace: "agentteams"}, Spec: v1beta1.WorkerSpec{McpServers: []v1beta1.MCPServer{
			{Name: "ops", Authz: &v1beta1.MCPAuthorization{Deny: []string{"merge_*"}}},
		}}},
		// other uses a service that no target covers.
		{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "agentteams"}, Spec: v1beta1.WorkerSpec{McpServers: []v1beta1.MCPServer{
			{Name: "other", URL: "http://gw/mcp-servers/other/mcp"},
		}}},
	}
}

func mcpAuthzTestManagers() []v1beta1.Manager {
	return []v1beta1.Manager{
		{ObjectMeta: metav1.ObjectMeta{Name: "manager", Namespace: "agentteams"}, Spec: v1beta1.ManagerSpec{McpServers: []v1beta1.MCPServer{
			{Name: "ops", URL: mcpAuthzOpsURL, Authz: &v1beta1.MCPAuthorization{Allow: []string{"k8s_*", "wiki_*"}}},
		}}},
	}
}

func marshalMCPAuthzPolicy(t *testing.T, policy *MCPAuthzPolicy) string {
	t.Helper()
	data, err := json.Marshal(policy)
	if err != nil {
		t.Fatalf("marshal policy: %v", err)
	}
	return string(data)
}

func TestParseMCPAuthzTargets(t *testing.T) {
	if got, err := ParseMCPAuthzTargets("  \t\n "); err != nil || got != nil {
		t.Fatalf("blank input = %#v, %v; want nil, nil", got, err)
	}
	tests := []struct {
		name    string
		raw     string
		want    []MCPAuthzTarget
		wantErr string
	}{
		{
			name: "pairs with surrounding whitespace",
			raw:  " mcp-ops-ro = ops-mcp ,ssh-broker=ops\n",
			want: []MCPAuthzTarget{{Service: "mcp-ops-ro", Namespace: "ops-mcp"}, {Service: "ssh-broker", Namespace: "ops"}},
		},
		{
			name: "duplicate pairs collapse",
			raw:  "a=b,b=c,a=b",
			want: []MCPAuthzTarget{{Service: "a", Namespace: "b"}, {Service: "b", Namespace: "c"}},
		},
		{name: "missing namespace", raw: "a=b,ops", wantErr: `invalid MCP authz target "ops"`},
		{name: "missing service", raw: "=ops", wantErr: `invalid MCP authz target "=ops"`},
		{name: "extra field", raw: "a=b=c", wantErr: `invalid MCP authz target "a=b=c"`},
		{name: "uppercase service", raw: "MCP=ops", wantErr: `invalid MCP authz target "MCP=ops"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseMCPAuthzTargets(tt.raw)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("ParseMCPAuthzTargets(%q) error = %v, want it to contain %q", tt.raw, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseMCPAuthzTargets(%q): %v", tt.raw, err)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("ParseMCPAuthzTargets(%q) = %+v, want %+v", tt.raw, got, tt.want)
			}
		})
	}
}

func TestMCPAuthServiceFromURL(t *testing.T) {
	tests := map[string]string{
		"http://gw/mcp-servers/mcp-ops-ro/mcp":                "mcp-ops-ro",
		"https://apig.example.com/mcp-servers/github/mcp?v=1": "github",
		"http://gw/mcp-servers/mcp-ops-ro":                    "mcp-ops-ro",
		"http://gw/mcp-servers/":                              "gw",
		"http://gw/mcp-servers//mcp":                          "gw",
		"http://ssh-broker.ops.svc.cluster.local:8090/mcp":    "ssh-broker",
		"http://gw.example.com/mcp":                           "gw",
		"http://gw.example.com":                               "gw",
		"":                                                    "",
		"mcp":                                                 "",
		"http://[::1/mcp":                                     "",
	}
	for rawURL, want := range tests {
		if got := MCPAuthServiceFromURL(rawURL); got != want {
			t.Errorf("MCPAuthServiceFromURL(%q) = %q, want %q", rawURL, got, want)
		}
	}
}

func TestBuildMCPAuthzPolicies(t *testing.T) {
	targets := []MCPAuthzTarget{{Service: "mcp-ops-ro", Namespace: "ops-mcp"}, {Service: "unused", Namespace: "ops-mcp"}}
	opsTarget := targets[0]

	policies := BuildMCPAuthzPolicies(mcpAuthzTestWorkers(), mcpAuthzTestManagers(), targets, mcpAuthzTestNow)
	if len(policies) != 2 {
		t.Fatalf("got %d policies, want one per target", len(policies))
	}
	if got := marshalMCPAuthzPolicy(t, policies[opsTarget]); got != mcpAuthzOpsPolicy {
		t.Fatalf("mcp-ops-ro policy\n got: %s\nwant: %s", got, mcpAuthzOpsPolicy)
	}
	if got := marshalMCPAuthzPolicy(t, policies[targets[1]]); got != `{"version":1,"service":"unused","generatedAt":"2026-12-26T03:00:00Z","agents":[]}` {
		t.Fatalf("target without agents = %s", got)
	}

	// The input order must not change the output, and the same service in a
	// second namespace gets the same policy.
	reversedWorkers, reversedManagers := mcpAuthzTestWorkers(), mcpAuthzTestManagers()
	slices.Reverse(reversedWorkers)
	slices.Reverse(reversedManagers)
	again := BuildMCPAuthzPolicies(reversedWorkers, reversedManagers, targets, mcpAuthzTestNow)
	if got := marshalMCPAuthzPolicy(t, again[opsTarget]); got != mcpAuthzOpsPolicy {
		t.Fatalf("input order changed the policy: %s", got)
	}

	if policies := BuildMCPAuthzPolicies(mcpAuthzTestWorkers(), mcpAuthzTestManagers(), nil, mcpAuthzTestNow); len(policies) != 0 {
		t.Fatalf("got %d policies without targets", len(policies))
	}
}

func TestBuildMCPAuthzPoliciesMergesRepeatedBindings(t *testing.T) {
	// An agent that binds the same service twice keeps one entry with the
	// union of its patterns; an allow of "*" absorbs every other allow list.
	workers := []v1beta1.Worker{
		{ObjectMeta: metav1.ObjectMeta{Name: "twin", Namespace: "agentteams"}, Spec: v1beta1.WorkerSpec{McpServers: []v1beta1.MCPServer{
			{Name: "ops", URL: mcpAuthzOpsURL, Authz: &v1beta1.MCPAuthorization{Allow: []string{"a_*"}}},
			{Name: "ops-alias", URL: mcpAuthzOpsURL, Authz: &v1beta1.MCPAuthorization{Allow: []string{"b_*", "a_*"}, Deny: []string{"x"}}},
		}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "open", Namespace: "agentteams"}, Spec: v1beta1.WorkerSpec{McpServers: []v1beta1.MCPServer{
			{Name: "ops", URL: mcpAuthzOpsURL, Authz: &v1beta1.MCPAuthorization{Allow: []string{"a_*"}}},
			{Name: "ops-alias", URL: mcpAuthzOpsURL, Authz: &v1beta1.MCPAuthorization{Allow: []string{"*"}}},
		}}},
	}
	targets := []MCPAuthzTarget{{Service: "mcp-ops-ro", Namespace: "ops-mcp"}}
	policy := BuildMCPAuthzPolicies(workers, nil, targets, mcpAuthzTestNow)[targets[0]]
	want := `{"version":1,"service":"mcp-ops-ro","generatedAt":"2026-12-26T03:00:00Z","agents":` +
		`[{"name":"open","kind":"Worker","consumer":"worker-open","allow":["*"]},` +
		`{"name":"twin","kind":"Worker","consumer":"worker-twin","allow":["a_*","b_*"],"deny":["x"]}]}`
	if got := marshalMCPAuthzPolicy(t, policy); got != want {
		t.Fatalf("merged policy\n got: %s\nwant: %s", got, want)
	}
}

func newMCPAuthzTestSyncer(t *testing.T, targets []MCPAuthzTarget) (*MCPAuthzSyncer, *fakeclient.Clientset, crclient.Client, *[]string) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("add scheme: %v", err)
	}
	workers, managers := mcpAuthzTestWorkers(), mcpAuthzTestManagers()
	objects := make([]crclient.Object, 0, len(workers)+len(managers))
	for i := range workers {
		objects = append(objects, &workers[i])
	}
	for i := range managers {
		objects = append(objects, &managers[i])
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	secrets := fakeclient.NewSimpleClientset()
	logs := &[]string{}
	syncer := &MCPAuthzSyncer{
		Reader:    reader,
		Secrets:   secrets,
		Namespace: "agentteams",
		Targets:   targets,
		Now:       func() time.Time { return mcpAuthzTestNow },
		Log:       funcr.New(func(_, args string) { *logs = append(*logs, args) }, funcr.Options{}),
	}
	return syncer, secrets, reader, logs
}

func TestMCPAuthzSyncerSync(t *testing.T) {
	opsTarget := MCPAuthzTarget{Service: "mcp-ops-ro", Namespace: "ops-mcp"}
	syncer, secrets, reader, logs := newMCPAuthzTestSyncer(t, []MCPAuthzTarget{opsTarget, {Service: "unused", Namespace: "ops-mcp"}})
	ctx := context.Background()

	if err := syncer.Sync(ctx); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	created, err := secrets.CoreV1().Secrets("ops-mcp").Get(ctx, "mcp-authz-mcp-ops-ro", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get Secret: %v", err)
	}
	if got := string(created.Data[MCPAuthzPolicyKey]); got != mcpAuthzOpsPolicy {
		t.Fatalf("policy.json = %s, want %s", got, mcpAuthzOpsPolicy)
	}
	if created.Type != corev1.SecretTypeOpaque ||
		created.Labels["app.kubernetes.io/managed-by"] != "agentteams-controller" ||
		created.Labels["agentteams.io/mcp-authz-service"] != "mcp-ops-ro" {
		t.Fatalf("Secret type/labels = %s/%v", created.Type, created.Labels)
	}
	if _, err := secrets.CoreV1().Secrets("ops-mcp").Get(ctx, "mcp-authz-unused", metav1.GetOptions{}); err != nil {
		t.Fatalf("target without agents must still get its Secret: %v", err)
	}
	if len(*logs) != 1 || !strings.Contains((*logs)[0], "not synced") || !strings.Contains((*logs)[0], "other") {
		t.Fatalf("service without a target was not logged as skipped: %v", *logs)
	}

	// Unchanged agents are a no-op even though a later sync stamps a new
	// generatedAt: the next sync only reads.
	syncer.Now = func() time.Time { return mcpAuthzTestNow.Add(time.Minute) }
	secrets.ClearActions()
	if err := syncer.Sync(ctx); err != nil {
		t.Fatalf("second Sync: %v", err)
	}
	for _, action := range secrets.Actions() {
		if action.GetVerb() != "get" {
			t.Fatalf("unchanged content triggered %s %s", action.GetVerb(), action.GetResource().Resource)
		}
	}

	// Changed content updates the Secret in place and keeps unrelated data keys.
	created.Data["operator-note"] = []byte("keep")
	if _, err := secrets.CoreV1().Secrets("ops-mcp").Update(ctx, created, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("seed Secret: %v", err)
	}
	var worker v1beta1.Worker
	if err := reader.Get(ctx, crclient.ObjectKey{Name: "ops-lead", Namespace: "agentteams"}, &worker); err != nil {
		t.Fatalf("get Worker: %v", err)
	}
	worker.Spec.McpServers[0].Authz.Deny = []string{"jenkins_*", "merge_*"}
	if err := reader.Update(ctx, &worker); err != nil {
		t.Fatalf("update Worker: %v", err)
	}
	if err := syncer.Sync(ctx); err != nil {
		t.Fatalf("third Sync: %v", err)
	}
	updated, err := secrets.CoreV1().Secrets("ops-mcp").Get(ctx, "mcp-authz-mcp-ops-ro", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get updated Secret: %v", err)
	}
	// A changed policy is rewritten with the new generatedAt.
	want := strings.Replace(strings.Replace(mcpAuthzOpsPolicy, `"deny":["jenkins_*"]`, `"deny":["jenkins_*","merge_*"]`, 1), "T03:00:00Z", "T03:01:00Z", 1)
	if got := string(updated.Data[MCPAuthzPolicyKey]); got != want {
		t.Fatalf("policy.json after update = %s, want %s", got, want)
	}
	if string(updated.Data["operator-note"]) != "keep" {
		t.Fatal("update dropped unrelated Secret data")
	}

	// Dropping a target never deletes its Secret.
	syncer.Targets = []MCPAuthzTarget{opsTarget}
	if err := syncer.Sync(ctx); err != nil {
		t.Fatalf("fourth Sync: %v", err)
	}
	for _, action := range secrets.Actions() {
		if action.GetVerb() == "delete" {
			t.Fatal("sync deleted a Secret")
		}
	}
	if _, err := secrets.CoreV1().Secrets("ops-mcp").Get(ctx, "mcp-authz-unused", metav1.GetOptions{}); err != nil {
		t.Fatalf("Secret of a dropped target must stay: %v", err)
	}
}

func TestMCPAuthzSyncerSyncContinuesAfterFailedTarget(t *testing.T) {
	targets := []MCPAuthzTarget{{Service: "mcp-ops-ro", Namespace: "broken"}, {Service: "mcp-ops-ro", Namespace: "healthy"}}
	syncer, secrets, _, _ := newMCPAuthzTestSyncer(t, targets)
	secrets.PrependReactor("create", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() == "broken" {
			return true, nil, errors.New("boom")
		}
		return false, nil, nil
	})
	ctx := context.Background()
	err := syncer.Sync(ctx)
	if err == nil || !strings.Contains(err.Error(), "broken/mcp-ops-ro") || strings.Contains(err.Error(), "healthy") {
		t.Fatalf("Sync error = %v, want only the failed target", err)
	}
	if _, err := secrets.CoreV1().Secrets("healthy").Get(ctx, "mcp-authz-mcp-ops-ro", metav1.GetOptions{}); err != nil {
		t.Fatalf("healthy target was not synced: %v", err)
	}
}

func TestMCPAuthzSyncerRunStopsWhenContextIsDone(t *testing.T) {
	syncer := &MCPAuthzSyncer{
		Reader:    errorReader{},
		Secrets:   fakeclient.NewSimpleClientset(),
		Namespace: "agentteams",
		Interval:  time.Second, // below the minimum: only the context may end the loop
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() {
		syncer.Run(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after the context was cancelled")
	}
}

func TestMCPAuthzSyncerDefaults(t *testing.T) {
	syncer := &MCPAuthzSyncer{}
	if got := syncer.interval(); got != DefaultMCPAuthzInterval {
		t.Fatalf("interval() = %s, want %s", got, DefaultMCPAuthzInterval)
	}
	syncer.Interval = time.Second
	if got := syncer.interval(); got != MinMCPAuthzInterval {
		t.Fatalf("interval() = %s, want %s", got, MinMCPAuthzInterval)
	}
	if syncer.now().IsZero() {
		t.Fatal("now() must fall back to time.Now")
	}
}

// errorReader fails every read, as a cache that is not synced yet would.
type errorReader struct{}

func (errorReader) Get(context.Context, crclient.ObjectKey, crclient.Object, ...crclient.GetOption) error {
	return errors.New("reader unavailable")
}

func (errorReader) List(context.Context, crclient.ObjectList, ...crclient.ListOption) error {
	return errors.New("reader unavailable")
}
