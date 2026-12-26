package provisioner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/knowledge"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/knowledge/weknora"
)

type fakeWeKnora struct {
	t *testing.T

	mu        sync.Mutex
	tenants   map[int64]string
	nextTen   int64
	models    map[int64][]weknora.Model
	kbs       map[int64][]weknora.KnowledgeBase
	settings  map[int64]weknora.DefaultSettings
	endpoints map[int64][]weknora.MCPEndpoint
	nextEnd   int

	modelCreates   int
	kbCreates      int
	settingsPuts   int
	endpointCreate int
	server         *httptest.Server
}

func newFakeWeKnora(t *testing.T) *fakeWeKnora {
	t.Helper()
	f := &fakeWeKnora{
		t:         t,
		tenants:   map[int64]string{},
		models:    map[int64][]weknora.Model{},
		kbs:       map[int64][]weknora.KnowledgeBase{},
		settings:  map[int64]weknora.DefaultSettings{},
		endpoints: map[int64][]weknora.MCPEndpoint{},
		nextTen:   42,
		nextEnd:   0,
	}
	srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	t.Cleanup(srv.Close)
	f.server = srv
	return f
}

// server is set after construction so handlers can use it.
func (f *fakeWeKnora) client() *weknora.Client {
	return weknora.NewClient(f.server.URL, "test-key")
}

func (f *fakeWeKnora) writeData(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data})
}

func (f *fakeWeKnora) tenantID(r *http.Request) int64 {
	raw := r.Header.Get("X-Tenant-ID")
	if raw == "" {
		return 0
	}
	var id int64
	for _, ch := range raw {
		if ch < '0' || ch > '9' {
			return 0
		}
		id = id*10 + int64(ch-'0')
	}
	return id
}

func (f *fakeWeKnora) serveHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("X-API-Key") != "test-key" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	tenantID := f.tenantID(r)
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/tenants/all":
		items := make([]weknora.Tenant, 0, len(f.tenants))
		for id, name := range f.tenants {
			items = append(items, weknora.Tenant{ID: id, Name: name})
		}
		f.writeData(w, map[string]any{"items": items})
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/tenants":
		var body struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.nextTen++
		f.tenants[f.nextTen] = body.Name
		f.writeData(w, weknora.Tenant{ID: f.nextTen, Name: body.Name})
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/models":
		f.writeData(w, f.models[tenantID])
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/models":
		var body weknora.CreateModelRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.modelCreates++
		m := weknora.Model{ID: "model-" + body.Type, Name: body.Name, Type: body.Type}
		f.models[tenantID] = append(f.models[tenantID], m)
		f.writeData(w, m)
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/knowledge-bases":
		f.writeData(w, f.kbs[tenantID])
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/knowledge-bases":
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.kbCreates++
		kb := weknora.KnowledgeBase{
			ID: "kb-" + body["name"], Name: body["name"],
			EmbeddingModelID: body["embedding_model_id"], SummaryModelID: body["summary_model_id"],
		}
		f.kbs[tenantID] = append(f.kbs[tenantID], kb)
		f.writeData(w, kb)
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/tenants/kv/default-settings":
		f.writeData(w, f.settings[tenantID])
	case r.Method == http.MethodPut && r.URL.Path == "/api/v1/tenants/kv/default-settings":
		var body weknora.DefaultSettings
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.settingsPuts++
		f.settings[tenantID] = body
		f.writeData(w, map[string]any{})
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/mcp-endpoints":
		out := f.endpoints[tenantID]
		for i := range out {
			out[i].Token = ""
		}
		f.writeData(w, out)
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/mcp-endpoints":
		var body weknora.MCPEndpointRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.endpointCreate++
		f.nextEnd++
		ep := weknora.MCPEndpoint{
			ID: "ep-" + string(rune('0'+f.nextEnd)), TenantID: tenantID, Name: body.Name,
			Description: body.Description, Enabled: body.Enabled, KnowledgeBaseIDs: body.KnowledgeBaseIDs,
			Tools: body.Tools, RateLimitPerMinute: body.RateLimitPerMinute, Path: "/mcp/ep-" + string(rune('0'+f.nextEnd)),
		}
		f.endpoints[tenantID] = append(f.endpoints[tenantID], ep)
		ep.Token = "tok-" + ep.ID
		f.writeData(w, ep)
	case strings.HasPrefix(r.URL.Path, "/api/v1/mcp-endpoints/"):
		rest := strings.TrimPrefix(r.URL.Path, "/api/v1/mcp-endpoints/")
		id := rest
		rotate := false
		if strings.HasSuffix(rest, "/rotate-token") {
			id = strings.TrimSuffix(rest, "/rotate-token")
			rotate = true
		}
		eps := f.endpoints[tenantID]
		for i := range eps {
			if eps[i].ID != id {
				continue
			}
			if rotate {
				f.writeData(w, map[string]string{"token": "rot-" + id})
				return
			}
			if r.Method == http.MethodPut {
				var body weknora.MCPEndpointRequest
				_ = json.NewDecoder(r.Body).Decode(&body)
				eps[i].Description = body.Description
				eps[i].Enabled = body.Enabled
				eps[i].KnowledgeBaseIDs = body.KnowledgeBaseIDs
				eps[i].Tools = body.Tools
				eps[i].RateLimitPerMinute = body.RateLimitPerMinute
				f.endpoints[tenantID] = eps
				f.writeData(w, eps[i])
				return
			}
			if r.Method == http.MethodDelete {
				eps = append(eps[:i], eps[i+1:]...)
				f.endpoints[tenantID] = eps
				f.writeData(w, map[string]any{})
				return
			}
		}
		http.Error(w, "not found", http.StatusNotFound)
	default:
		http.Error(w, "not found: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
	}
}

func testKnowledgeModelConfig() weknora.ModelConfig {
	return weknora.ModelConfig{
		BaseURL:   "http://model.example/v1",
		Embedding: weknora.ModelSpec{Name: "embed-model", Type: "Embedding", APIKey: "embed-key", Provider: "openai", InterfaceType: "openai", Dimension: 1024},
		Chat:      weknora.ModelSpec{Name: "chat-model", Type: "KnowledgeQA", APIKey: "chat-key", Provider: "openai", InterfaceType: "openai"},
		Rerank:    weknora.ModelSpec{Name: "rerank-model", Type: "Rerank", APIKey: "rerank-key", Provider: "jina", InterfaceType: "openai"},
	}
}

func TestEnsureAgentPreservesTenantChoicesAndValidatesExternalKBs(t *testing.T) {
	f := newFakeWeKnora(t)
	f.tenants[42] = "agentteams-alpha"
	f.models[42] = []weknora.Model{
		{ID: "embed-id", Name: "embed-model", Type: "Embedding"},
		{ID: "chat-id", Name: "chat-model", Type: "KnowledgeQA"},
		{ID: "rerank-id", Name: "rerank-model", Type: "Rerank"},
	}
	f.settings[42] = weknora.DefaultSettings{
		ChatModelID:      "human-chat",
		EmbeddingModelID: "human-embed",
		// Missing utility and rerank should be filled without discarding the
		// human's chat and embedding selections.
	}
	f.kbs[42] = []weknora.KnowledgeBase{
		{ID: "team-kb", Name: "agentteams-alpha-knowledge"},
		{ID: "external-kb", Name: "external"},
	}
	svc := NewService(Config{
		PublicBaseURL: "http://weknora.example",
		Models:        testKnowledgeModelConfig(),
	}, f.client(), nil)

	resp, err := svc.EnsureAgent(context.Background(), knowledge.EnsureAgentRequest{
		Team:             "alpha",
		Worker:           "alpha-dev",
		KnowledgeBaseIDs: []string{" external-kb ", "team-kb", "external-kb"},
	})
	if err != nil {
		t.Fatalf("EnsureAgent: %v", err)
	}
	if got, want := strings.Join(resp.KnowledgeBaseIDs, ","), "team-kb,external-kb"; got != want {
		t.Fatalf("knowledge bases = %q, want %q", got, want)
	}
	if resp.EndpointID != "ep-1" || resp.MCPURL != "http://weknora.example/mcp/ep-1" {
		t.Fatalf("endpoint = %+v", resp)
	}
	if resp.Token != "tok-ep-1" || !resp.TokenRotated || !resp.EndpointCreated {
		t.Fatalf("token/endpoint creation = %+v", resp)
	}
	if f.endpointCreate != 1 || f.modelCreates != 0 || f.kbCreates != 0 {
		t.Fatalf("creates: endpoint=%d model=%d kb=%d", f.endpointCreate, f.modelCreates, f.kbCreates)
	}
	gotSettings := f.settings[42]
	if gotSettings.ChatModelID != "human-chat" || gotSettings.EmbeddingModelID != "human-embed" {
		t.Fatalf("human defaults overwritten: %+v", gotSettings)
	}
	if gotSettings.UtilityModelID != "human-chat" || gotSettings.RerankModelID != "rerank-id" {
		t.Fatalf("missing defaults were not filled: %+v", gotSettings)
	}
	if len(f.endpoints[42]) != 1 {
		t.Fatalf("endpoints = %+v", f.endpoints[42])
	}
	ep := f.endpoints[42][0]
	if ep.Name != "agentteams-alpha-dev" || len(ep.Tools) != len(defaultMCPTools) || ep.RateLimitPerMinute != 60 {
		t.Fatalf("endpoint = %+v", ep)
	}
	if _, err := svc.EnsureAgent(context.Background(), knowledge.EnsureAgentRequest{
		Team: "alpha", Worker: "alpha-dev", KnowledgeBaseIDs: []string{"not-in-tenant"},
	}); err == nil || !strings.Contains(err.Error(), "not in team tenant") {
		t.Fatalf("unknown KB error = %v", err)
	}
}

func TestEnsureTeamCreatesTenantModelsAndDefaults(t *testing.T) {
	f := newFakeWeKnora(t)
	svc := NewService(Config{
		PublicBaseURL: "http://weknora.example",
		Models:        testKnowledgeModelConfig(),
	}, f.client(), nil)

	resp, err := svc.EnsureTeam(context.Background(), "beta")
	if err != nil {
		t.Fatalf("EnsureTeam: %v", err)
	}
	if !resp.CreatedTenant || !resp.CreatedKnowledgeBase || !resp.ModelsProvisioned || !resp.DefaultsUpdated {
		t.Fatalf("created flags = %+v", resp)
	}
	if resp.TenantID != 43 || resp.TenantName != "agentteams-beta" {
		t.Fatalf("tenant = %+v", resp)
	}
	if f.modelCreates != 3 || f.kbCreates != 1 || f.settingsPuts != 1 {
		t.Fatalf("creates: models=%d kbs=%d settingsPuts=%d", f.modelCreates, f.kbCreates, f.settingsPuts)
	}
	settings := f.settings[43]
	if settings.ChatModelID != "model-KnowledgeQA" || settings.UtilityModelID != "model-KnowledgeQA" ||
		settings.EmbeddingModelID != "model-Embedding" || settings.RerankModelID != "model-Rerank" {
		t.Fatalf("settings = %+v", settings)
	}
	if got := resp.KnowledgeBaseName; got != "agentteams-beta-knowledge" {
		t.Fatalf("KB name = %q", got)
	}

	// A second EnsureTeam must not create duplicates or rewrite defaults.
	resp, err = svc.EnsureTeam(context.Background(), "beta")
	if err != nil {
		t.Fatalf("second EnsureTeam: %v", err)
	}
	if resp.CreatedTenant || resp.CreatedKnowledgeBase || resp.ModelsProvisioned || resp.DefaultsUpdated {
		t.Fatalf("second EnsureTeam changed resources: %+v", resp)
	}
	if f.modelCreates != 3 || f.kbCreates != 1 || f.settingsPuts != 1 {
		t.Fatalf("after second call: models=%d kbs=%d settingsPuts=%d", f.modelCreates, f.kbCreates, f.settingsPuts)
	}
}
