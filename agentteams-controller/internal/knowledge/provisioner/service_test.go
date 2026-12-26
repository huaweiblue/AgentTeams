package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/knowledge"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/knowledge/weknora"
)

func TestEnsureAgentCreatesEndpointWithTeamAndExternalKnowledgeBases(t *testing.T) {
	t.Helper()
	var created weknora.MCPEndpointRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/tenants/all":
			_, _ = io.WriteString(w, `{"success":true,"data":{"items":[{"id":7,"name":"agentteams-team-a"}]}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/models":
			_, _ = io.WriteString(w, `{"success":true,"data":[{"id":"m-emb","name":"embed-model","type":"Embedding"},{"id":"m-chat","name":"chat-model","type":"KnowledgeQA"},{"id":"m-rerank","name":"rerank-model","type":"Rerank"}]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/tenants/kv/default-settings":
			_, _ = io.WriteString(w, `{"success":true,"data":{"chat_model_id":"m-chat","utility_model_id":"m-chat","embedding_model_id":"m-emb","rerank_model_id":"m-rerank"}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/knowledge-bases":
			_, _ = io.WriteString(w, `{"success":true,"data":[{"id":"kb-team","name":"agentteams-team-a-knowledge"},{"id":"kb-ext","name":"External","description":"reports"}]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/mcp-endpoints":
			_, _ = io.WriteString(w, `{"success":true,"data":[]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/mcp-endpoints":
			if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
				t.Errorf("decode create request: %v", err)
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			_, _ = io.WriteString(w, `{"success":true,"data":{"id":"ep-1","name":"agentteams-worker-a","enabled":true,"knowledge_base_ids":["kb-team","kb-ext"],"tools":["search_knowledge"],"rate_limit_per_minute":60,"path":"/mcp/ep-1","token":"mcp_secret_token"}}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := Config{
		PublicBaseURL: "https://weknora.example",
		Models: weknora.ModelConfig{
			BaseURL:   "http://llm.example/v1",
			Embedding: weknora.ModelSpec{Name: "embed-model", Type: "Embedding", APIKey: "emb-key", Provider: "openai", InterfaceType: "openai"},
			Chat:      weknora.ModelSpec{Name: "chat-model", Type: "KnowledgeQA", APIKey: "chat-key", Provider: "openai", InterfaceType: "openai"},
			Rerank:    weknora.ModelSpec{Name: "rerank-model", Type: "Rerank", APIKey: "rerank-key", Provider: "jina", InterfaceType: "openai"},
		},
	}
	svc := NewService(cfg, weknora.NewClient(srv.URL, "weknora-key"), nil)
	resp, err := svc.EnsureAgent(context.Background(), knowledge.EnsureAgentRequest{
		Team:             "team-a",
		Worker:           "worker-a",
		KnowledgeBaseIDs: []string{"kb-ext", "kb-ext", "kb-team", ""},
	})
	if err != nil {
		t.Fatalf("EnsureAgent() error = %v", err)
	}
	if resp.EndpointID != "ep-1" || resp.EndpointName != "agentteams-worker-a" {
		t.Fatalf("endpoint = %+v", resp)
	}
	if resp.Token != "mcp_secret_token" || !resp.TokenRotated {
		t.Fatalf("token fields = %+v", resp)
	}
	if resp.MCPURL != "https://weknora.example/mcp/ep-1" {
		t.Fatalf("MCPURL = %q", resp.MCPURL)
	}
	wantKBs := []string{"kb-team", "kb-ext"}
	if !reflect.DeepEqual(resp.KnowledgeBaseIDs, wantKBs) {
		t.Fatalf("KnowledgeBaseIDs = %v, want %v", resp.KnowledgeBaseIDs, wantKBs)
	}
	if !reflect.DeepEqual(created.KnowledgeBaseIDs, wantKBs) {
		t.Fatalf("created endpoint KBs = %v, want %v", created.KnowledgeBaseIDs, wantKBs)
	}
	if created.Name != "agentteams-worker-a" || !created.Enabled || created.RateLimitPerMinute != 60 {
		t.Fatalf("created endpoint request = %+v", created)
	}
	if len(created.Tools) != len(defaultMCPTools) {
		t.Fatalf("tools = %v", created.Tools)
	}
	for _, tool := range created.Tools {
		if tool == "ask" {
			t.Fatalf("default MCP tools must not include ask: %v", created.Tools)
		}
	}

	// A writer endpoint is scoped to the team KB only and carries the write
	// tools. External KB IDs in the request must not widen it.
	writerResp, err := svc.EnsureAgent(context.Background(), knowledge.EnsureAgentRequest{
		Team:             "team-a",
		Worker:           "worker-a",
		Writer:           true,
		KnowledgeBaseIDs: []string{"kb-ext"},
	})
	if err != nil {
		t.Fatalf("EnsureAgent(writer) error = %v", err)
	}
	if writerResp.EndpointID != "ep-1" {
		t.Fatalf("writer endpoint = %+v", writerResp)
	}
	if created.Name != "agentteams-worker-a-writer" {
		t.Fatalf("writer endpoint name = %q", created.Name)
	}
	if !reflect.DeepEqual(created.KnowledgeBaseIDs, []string{"kb-team"}) {
		t.Fatalf("writer endpoint KBs = %v, want team KB only", created.KnowledgeBaseIDs)
	}
	for _, tool := range []string{"add_document", "update_document"} {
		if !containsString(created.Tools, tool) {
			t.Fatalf("writer tools %v missing %q", created.Tools, tool)
		}
	}
	if containsString(created.Tools, "delete_document") {
		t.Fatalf("writer tools %v must not include delete_document", created.Tools)
	}
	if containsString(created.Tools, "ask") {
		t.Fatalf("writer tools %v must not include ask", created.Tools)
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestCreateKnowledgeBaseValidation(t *testing.T) {
	svc := NewService(Config{}, nil, nil)
	cases := []struct {
		name string
		req  knowledge.CreateKnowledgeBaseRequest
		team string
	}{
		{name: "team required", team: " ", req: knowledge.CreateKnowledgeBaseRequest{Name: "ok"}},
		{name: "name required", team: "team-a", req: knowledge.CreateKnowledgeBaseRequest{Name: " "}},
		{name: "name too long", team: "team-a", req: knowledge.CreateKnowledgeBaseRequest{Name: strings.Repeat("a", 201)}},
		{name: "description too long", team: "team-a", req: knowledge.CreateKnowledgeBaseRequest{Name: "ok", Description: strings.Repeat("a", 2001)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.CreateKnowledgeBase(context.Background(), tc.team, tc.req)
			var validationErr *knowledge.ValidationError
			if !errors.As(err, &validationErr) {
				t.Fatalf("error = %v, want *ValidationError", err)
			}
		})
	}
}

func TestUploadKnowledgeDocumentValidation(t *testing.T) {
	svc := NewService(Config{}, nil, nil)
	cases := []struct {
		name     string
		team     string
		kbID     string
		filename string
		content  io.Reader
	}{
		{name: "team required", team: "", kbID: "kb", filename: "a.md", content: strings.NewReader("x")},
		{name: "kb required", team: "team-a", kbID: "", filename: "a.md", content: strings.NewReader("x")},
		{name: "filename required", team: "team-a", kbID: "kb", filename: "", content: strings.NewReader("x")},
		{name: "content required", team: "team-a", kbID: "kb", filename: "a.md", content: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.UploadKnowledgeDocument(context.Background(), tc.team, tc.kbID, tc.filename, tc.content)
			var validationErr *knowledge.ValidationError
			if !errors.As(err, &validationErr) {
				t.Fatalf("error = %v, want *ValidationError", err)
			}
		})
	}
}
