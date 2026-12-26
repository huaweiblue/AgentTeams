package provisioner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/knowledge"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/knowledge/weknora"
)

const defaultMCPRateLimit = 60

var defaultMCPTools = []string{
	"list_knowledge_bases",
	"search_knowledge",
	"grep_chunks",
	"list_documents",
	"read_document",
	"wiki_search",
	"wiki_read_page",
	"wiki_index",
}

// defaultWriteTools are added to the team leader's separate curation endpoint.
// delete_document is deliberately excluded: knowledge accumulated by a team
// should not be destroyed by a periodic curation run.
var defaultWriteTools = []string{"add_document", "update_document"}

// Config controls the WeKnora resource naming and the model template used
// when a team tenant is first initialized.
type Config struct {
	TenantPrefix      string
	KnowledgeBaseName string
	EndpointPrefix    string
	PublicBaseURL     string
	RateLimitPerMin   int
	MCPTools          []string
	Models            weknora.ModelConfig
}

// Service turns stable team/agent names into WeKnora resources. It is
// idempotent by name and serializes operations per team inside this process.
// Run it as a single replica (or make its locks distributed) so concurrent
// reconciles cannot create duplicate tenants/endpoints.
type Service struct {
	cfg   Config
	wk    *weknora.Client
	locks sync.Map
	log   *slog.Logger
}

func NewService(cfg Config, wk *weknora.Client, log *slog.Logger) *Service {
	if cfg.TenantPrefix == "" {
		cfg.TenantPrefix = "agentteams-"
	}
	if cfg.KnowledgeBaseName == "" {
		cfg.KnowledgeBaseName = "knowledge"
	}
	if cfg.EndpointPrefix == "" {
		cfg.EndpointPrefix = "agentteams-"
	}
	if cfg.RateLimitPerMin <= 0 {
		cfg.RateLimitPerMin = defaultMCPRateLimit
	}
	if len(cfg.MCPTools) == 0 {
		cfg.MCPTools = append([]string(nil), defaultMCPTools...)
	}

	if log == nil {
		log = slog.Default()
	}
	return &Service{cfg: cfg, wk: wk, log: log}
}

func (s *Service) EnsureTeam(ctx context.Context, team string) (*knowledge.EnsureTeamResponse, error) {
	team = strings.TrimSpace(team)
	if team == "" {
		return nil, errors.New("team name is required")
	}
	lock := s.lockFor(team)
	lock.Lock()
	defer lock.Unlock()
	return s.ensureTeamLocked(ctx, team)
}

func (s *Service) ensureTeamLocked(ctx context.Context, team string) (*knowledge.EnsureTeamResponse, error) {
	tenantName := s.cfg.TenantPrefix + team
	tenants, err := s.wk.ListTenants(ctx)
	if err != nil {
		return nil, fmt.Errorf("list weknora tenants: %w", err)
	}
	var tenant *weknora.Tenant
	for i := range tenants {
		if tenants[i].Name == tenantName {
			tenant = &tenants[i]
			break
		}
	}
	out := &knowledge.EnsureTeamResponse{TenantName: tenantName}
	if tenant == nil {
		tenant, err = s.wk.CreateTenant(ctx, tenantName, "AgentTeams team "+team+" knowledge space")
		if err != nil {
			// A concurrent creator may have won the race even with our local
			// lock (for example during a rolling restart). Re-list once.
			again, listErr := s.wk.ListTenants(ctx)
			if listErr == nil {
				for i := range again {
					if again[i].Name == tenantName {
						tenant = &again[i]
						break
					}
				}
			}
			if tenant == nil {
				return nil, fmt.Errorf("create weknora tenant %q: %w", tenantName, err)
			}
		} else {
			out.CreatedTenant = true
		}
	}
	out.TenantID = tenant.ID

	models, changed, err := s.ensureModels(ctx, tenant.ID)
	if err != nil {
		return nil, err
	}
	out.ModelsProvisioned = changed
	embeddingID, chatID, rerankID := models["embedding"], models["chat"], models["rerank"]

	settings, err := s.wk.GetDefaultSettings(ctx, tenant.ID)
	if err != nil {
		return nil, fmt.Errorf("get weknora default settings for tenant %d: %w", tenant.ID, err)
	}
	desired := *settings
	// Only fill defaults. An existing tenant may have been deliberately
	// reconfigured by a human; provisioning must not reset those choices on
	// every reconcile. A tenant created here, a tenant that was missing models,
	// or one with unset core defaults gets the provisioner's template.
	initializeDefaults := out.CreatedTenant || changed
	if initializeDefaults {
		desired.ChatModelID = chatID
		desired.UtilityModelID = chatID
		desired.EmbeddingModelID = embeddingID
		desired.RerankModelID = rerankID
	} else {
		// Fill only unset core defaults. Existing choices belong to the tenant
		// owner and must survive controller reconciles.
		if strings.TrimSpace(desired.ChatModelID) == "" {
			desired.ChatModelID = chatID
		}
		if strings.TrimSpace(desired.UtilityModelID) == "" {
			desired.UtilityModelID = desired.ChatModelID
		}
		if strings.TrimSpace(desired.EmbeddingModelID) == "" {
			desired.EmbeddingModelID = embeddingID
		}
		if strings.TrimSpace(desired.RerankModelID) == "" {
			desired.RerankModelID = rerankID
		}
	}
	if !sameSettings(*settings, desired) {
		if err := s.wk.PutDefaultSettings(ctx, tenant.ID, desired); err != nil {
			return nil, fmt.Errorf("set weknora default settings for tenant %d: %w", tenant.ID, err)
		}
		out.DefaultsUpdated = true
	}

	kbName := s.knowledgeBaseName(team)
	kbs, err := s.wk.ListKnowledgeBases(ctx, tenant.ID)
	if err != nil {
		return nil, fmt.Errorf("list knowledge bases for tenant %d: %w", tenant.ID, err)
	}
	var kb *weknora.KnowledgeBase
	for i := range kbs {
		if kbs[i].Name == kbName {
			kb = &kbs[i]
			break
		}
	}
	if kb == nil {
		kb, err = s.wk.CreateKnowledgeBase(ctx, tenant.ID, kbName,
			"AgentTeams team knowledge for "+team, embeddingID, chatID)
		if err != nil {
			return nil, fmt.Errorf("create knowledge base %q in tenant %d: %w", kbName, tenant.ID, err)
		}
		out.CreatedKnowledgeBase = true
	}
	out.KnowledgeBaseID = kb.ID
	out.KnowledgeBaseName = kbName
	return out, nil
}

func invalidf(format string, args ...any) error {
	return &knowledge.ValidationError{Message: fmt.Sprintf(format, args...)}
}

// ListKnowledgeBases returns the knowledge bases in a team's WeKnora tenant,
// putting the automatically provisioned team knowledge base first.
func (s *Service) ListKnowledgeBases(ctx context.Context, team string) ([]knowledge.KnowledgeBaseSummary, error) {
	team = strings.TrimSpace(team)
	if team == "" {
		return nil, invalidf("team is required")
	}
	lock := s.lockFor(team)
	lock.Lock()
	defer lock.Unlock()
	teamResp, err := s.ensureTeamLocked(ctx, team)
	if err != nil {
		return nil, err
	}
	kbs, err := s.wk.ListKnowledgeBases(ctx, teamResp.TenantID)
	if err != nil {
		return nil, fmt.Errorf("list knowledge bases for tenant %d: %w", teamResp.TenantID, err)
	}
	out := make([]knowledge.KnowledgeBaseSummary, 0, len(kbs))
	for _, kb := range kbs {
		out = append(out, knowledge.KnowledgeBaseSummary{
			ID:                  kb.ID,
			Name:                kb.Name,
			Description:         kb.Description,
			IsTeamKnowledgeBase: kb.ID == teamResp.KnowledgeBaseID,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].IsTeamKnowledgeBase != out[j].IsTeamKnowledgeBase {
			return out[i].IsTeamKnowledgeBase
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

// CreateKnowledgeBase adds an additional knowledge base to the team tenant.
// Agent-level access is granted separately through Worker.spec.knowledgeBaseIds.
func (s *Service) CreateKnowledgeBase(ctx context.Context, team string, req knowledge.CreateKnowledgeBaseRequest) (*knowledge.KnowledgeBaseSummary, error) {
	team = strings.TrimSpace(team)
	name := strings.TrimSpace(req.Name)
	description := strings.TrimSpace(req.Description)
	if team == "" {
		return nil, invalidf("team is required")
	}
	if name == "" {
		return nil, invalidf("name is required")
	}
	if utf8.RuneCountInString(name) > 200 {
		return nil, invalidf("name must be at most 200 characters")
	}
	if utf8.RuneCountInString(description) > 2000 {
		return nil, invalidf("description must be at most 2000 characters")
	}
	lock := s.lockFor(team)
	lock.Lock()
	defer lock.Unlock()
	teamResp, err := s.ensureTeamLocked(ctx, team)
	if err != nil {
		return nil, err
	}
	kbs, err := s.wk.ListKnowledgeBases(ctx, teamResp.TenantID)
	if err != nil {
		return nil, fmt.Errorf("list knowledge bases for tenant %d: %w", teamResp.TenantID, err)
	}
	for _, kb := range kbs {
		if kb.Name == name {
			return nil, invalidf("knowledge base %q already exists", name)
		}
	}
	settings, err := s.wk.GetDefaultSettings(ctx, teamResp.TenantID)
	if err != nil {
		return nil, fmt.Errorf("get weknora default settings for tenant %d: %w", teamResp.TenantID, err)
	}
	if settings.EmbeddingModelID == "" || settings.ChatModelID == "" {
		return nil, fmt.Errorf("team tenant %d has no default embedding/chat model configured", teamResp.TenantID)
	}
	created, err := s.wk.CreateKnowledgeBase(ctx, teamResp.TenantID, name, description, settings.EmbeddingModelID, settings.ChatModelID)
	if err != nil {
		return nil, fmt.Errorf("create knowledge base %q in tenant %d: %w", name, teamResp.TenantID, err)
	}
	return &knowledge.KnowledgeBaseSummary{
		ID:                  created.ID,
		Name:                created.Name,
		Description:         description,
		IsTeamKnowledgeBase: created.ID == teamResp.KnowledgeBaseID,
	}, nil
}

// UploadKnowledgeDocument uploads one document into an existing knowledge base
// of the team tenant. Access to the resulting content is still controlled by
// which Worker endpoints include that knowledge base.
func (s *Service) UploadKnowledgeDocument(ctx context.Context, team, knowledgeBaseID, filename string, content io.Reader) (*knowledge.UploadKnowledgeDocumentResponse, error) {
	team = strings.TrimSpace(team)
	knowledgeBaseID = strings.TrimSpace(knowledgeBaseID)
	filename = strings.TrimSpace(filename)
	if team == "" {
		return nil, invalidf("team is required")
	}
	if knowledgeBaseID == "" {
		return nil, invalidf("knowledge base id is required")
	}
	if filename == "" {
		return nil, invalidf("filename is required")
	}
	if utf8.RuneCountInString(filename) > 255 {
		return nil, invalidf("filename must be at most 255 characters")
	}
	if content == nil {
		return nil, invalidf("file content is required")
	}
	lock := s.lockFor(team)
	lock.Lock()
	defer lock.Unlock()
	teamResp, err := s.ensureTeamLocked(ctx, team)
	if err != nil {
		return nil, err
	}
	kbs, err := s.wk.ListKnowledgeBases(ctx, teamResp.TenantID)
	if err != nil {
		return nil, fmt.Errorf("list knowledge bases for tenant %d: %w", teamResp.TenantID, err)
	}
	found := false
	for _, kb := range kbs {
		if kb.ID == knowledgeBaseID {
			found = true
			break
		}
	}
	if !found {
		return nil, invalidf("knowledge base %q is not in team tenant %d", knowledgeBaseID, teamResp.TenantID)
	}
	uploaded, err := s.wk.CreateKnowledgeFromFile(ctx, teamResp.TenantID, knowledgeBaseID, filename, content)
	if err != nil {
		return nil, fmt.Errorf("upload document to knowledge base %q: %w", knowledgeBaseID, err)
	}
	parseStatus := uploaded.ParseStatus
	if parseStatus == "" {
		parseStatus = uploaded.Status
	}
	return &knowledge.UploadKnowledgeDocumentResponse{
		KnowledgeID: uploaded.ID,
		Title:       uploaded.Title,
		FileName:    filename,
		ParseStatus: parseStatus,
	}, nil
}

func (s *Service) ensureModels(ctx context.Context, tenantID int64) (map[string]string, bool, error) {
	specs := []struct {
		key  string
		spec weknora.ModelSpec
	}{
		{key: "embedding", spec: s.cfg.Models.Embedding},
		{key: "chat", spec: s.cfg.Models.Chat},
		{key: "rerank", spec: s.cfg.Models.Rerank},
	}
	for _, item := range specs {
		if strings.TrimSpace(item.spec.Name) == "" || strings.TrimSpace(item.spec.APIKey) == "" {
			return nil, false, fmt.Errorf("weknora model template %s is missing name or api_key", item.key)
		}
	}

	existing, err := s.wk.ListModels(ctx, tenantID)
	if err != nil {
		return nil, false, fmt.Errorf("list weknora models for tenant %d: %w", tenantID, err)
	}
	ids := make(map[string]string, len(specs))
	changed := false
	for _, item := range specs {
		for _, m := range existing {
			if m.Name == item.spec.Name && m.Type == item.spec.Type {
				ids[item.key] = m.ID
				break
			}
		}
		if ids[item.key] != "" {
			continue
		}
		created, err := s.wk.CreateModel(ctx, tenantID, s.modelRequest(item.spec))
		if err != nil {
			return nil, false, fmt.Errorf("create weknora %s model %q in tenant %d: %w", item.key, item.spec.Name, tenantID, err)
		}
		ids[item.key] = created.ID
		changed = true
	}
	return ids, changed, nil
}

func (s *Service) modelRequest(spec weknora.ModelSpec) weknora.CreateModelRequest {
	source := spec.Source
	if source == "" {
		source = "remote"
	}
	params := map[string]any{
		"model_name":     spec.Name,
		"base_url":       s.cfg.Models.BaseURL,
		"api_key":        spec.APIKey,
		"provider":       spec.Provider,
		"interface_type": spec.InterfaceType,
		"embedding_parameters": map[string]any{
			"dimension": spec.Dimension,
		},
	}
	if spec.ContextWindow > 0 {
		params["context_window"] = spec.ContextWindow
	}
	if spec.MaxOutputTokens > 0 {
		params["max_output_tokens"] = spec.MaxOutputTokens
	}
	if spec.SupportsVision {
		params["supports_vision"] = true
	}
	return weknora.CreateModelRequest{
		Name:        spec.Name,
		DisplayName: spec.Name + " (AgentTeams)",
		Type:        spec.Type,
		Source:      source,
		Description: "Provisioned by the AgentTeams knowledge service",
		Parameters:  params,
	}
}

func (s *Service) EnsureAgent(ctx context.Context, req knowledge.EnsureAgentRequest) (*knowledge.EnsureAgentResponse, error) {
	team := strings.TrimSpace(req.Team)
	worker := strings.TrimSpace(req.Worker)
	if team == "" || worker == "" {
		return nil, errors.New("team and worker are required")
	}
	lock := s.lockFor(team)
	lock.Lock()
	defer lock.Unlock()

	teamResp, err := s.ensureTeamLocked(ctx, team)
	if err != nil {
		return nil, err
	}
	tenantID := teamResp.TenantID

	endpointName := s.cfg.EndpointPrefix + worker
	description := "AgentTeams worker " + worker + " knowledge access (team " + team + ")"
	if req.Writer {
		endpointName += knowledge.EndpointWriterSuffix
		description = "AgentTeams team " + team + " knowledge curation by " + worker
	}
	kbIDs := []string{teamResp.KnowledgeBaseID}
	if !req.Writer {
		kbs, err := s.wk.ListKnowledgeBases(ctx, tenantID)
		if err != nil {
			return nil, fmt.Errorf("list knowledge bases for tenant %d: %w", tenantID, err)
		}
		byID := make(map[string]weknora.KnowledgeBase, len(kbs))
		for _, kb := range kbs {
			byID[kb.ID] = kb
		}
		seen := map[string]bool{teamResp.KnowledgeBaseID: true}
		for _, raw := range req.KnowledgeBaseIDs {
			id := strings.TrimSpace(raw)
			if id == "" {
				continue
			}
			if seen[id] {
				continue
			}
			if _, ok := byID[id]; !ok {
				return nil, fmt.Errorf("knowledge base %q is not in team tenant %d", id, tenantID)
			}
			seen[id] = true
			kbIDs = append(kbIDs, id)
		}
	}

	// Keep the generated order stable for comparison and API responses.
	// The team KB stays first; external KBs follow in request order.
	tools := append([]string(nil), s.cfg.MCPTools...)
	if req.Writer {
		tools = appendUniqueStrings(tools, defaultWriteTools...)
	}
	existing, err := s.wk.ListMCPEndpoints(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("list MCP endpoints for tenant %d: %w", tenantID, err)
	}
	var endpoint *weknora.MCPEndpoint
	for i := range existing {
		if existing[i].Name == endpointName {
			endpoint = &existing[i]
			break
		}
	}
	desired := weknora.MCPEndpointRequest{
		Name:               endpointName,
		Description:        description,
		Enabled:            true,
		KnowledgeBaseIDs:   kbIDs,
		Tools:              tools,
		RateLimitPerMinute: s.cfg.RateLimitPerMin,
	}
	out := &knowledge.EnsureAgentResponse{
		TenantID:          tenantID,
		TenantName:        teamResp.TenantName,
		KnowledgeBaseName: teamResp.KnowledgeBaseName,
		EndpointName:      endpointName,
		KnowledgeBaseIDs:  kbIDs,
	}
	needToken := false
	if endpoint == nil {
		created, err := s.wk.CreateMCPEndpoint(ctx, tenantID, desired)
		if err != nil {
			return nil, fmt.Errorf("create MCP endpoint %q in tenant %d: %w", endpointName, tenantID, err)
		}
		endpoint = created
		out.EndpointCreated = true
		out.KnowledgeBaseID = teamResp.KnowledgeBaseID
		if endpoint.Token != "" {
			out.Token = endpoint.Token
			out.TokenRotated = true
		} else {
			needToken = true
		}
	} else {
		if endpointIDChanged(req.EndpointID, endpoint.ID) || req.RotateToken {
			needToken = true
		}
		if !endpointMatches(endpoint, desired) {
			updated, err := s.wk.UpdateMCPEndpoint(ctx, tenantID, endpoint.ID, desired)
			if err != nil {
				return nil, fmt.Errorf("update MCP endpoint %q in tenant %d: %w", endpointName, tenantID, err)
			}
			if updated != nil && updated.ID != "" {
				endpoint = updated
			} else {
				endpoint.Enabled = desired.Enabled
				endpoint.KnowledgeBaseIDs = append([]string(nil), kbIDs...)
				endpoint.Tools = append([]string(nil), tools...)
				endpoint.RateLimitPerMinute = desired.RateLimitPerMinute
				endpoint.Description = desired.Description
			}
			out.EndpointUpdated = true
		}
		out.KnowledgeBaseID = teamResp.KnowledgeBaseID
	}
	out.EndpointID = endpoint.ID
	path := endpoint.Path
	if path == "" {
		path = "/mcp/" + endpoint.ID
	}
	base := strings.TrimRight(s.cfg.PublicBaseURL, "/")
	if base == "" {
		return nil, errors.New("knowledge provisioner public base URL is not configured")
	}
	out.MCPURL = base + path
	if needToken {
		token, err := s.wk.RotateMCPEndpointToken(ctx, tenantID, endpoint.ID)
		if err != nil {
			return nil, fmt.Errorf("rotate token for MCP endpoint %q in tenant %d: %w", endpointName, tenantID, err)
		}
		out.Token = token
		out.TokenRotated = true
	}
	return out, nil
}

// RevokeAgent removes the deterministic read and write WeKnora MCP endpoints
// for a Worker. The team tenant and team knowledge base are intentionally
// retained: they are the team's knowledge accumulation, not the Worker's
// ephemeral grant.
func (s *Service) RevokeAgent(ctx context.Context, team, worker, endpointID string) error {
	return s.revokeAgentEndpoints(ctx, team, worker, endpointID, false)
}

// RevokeAgentWriter removes only the team leader's curation endpoint, for
// example when the Worker is no longer the team's leader.
func (s *Service) RevokeAgentWriter(ctx context.Context, team, worker, endpointID string) error {
	return s.revokeAgentEndpoints(ctx, team, worker, endpointID, true)
}

func (s *Service) revokeAgentEndpoints(ctx context.Context, team, worker, endpointID string, writerOnly bool) error {
	team = strings.TrimSpace(team)
	worker = strings.TrimSpace(worker)
	if team == "" || worker == "" {
		return errors.New("team and worker are required")
	}
	lock := s.lockFor(team)
	lock.Lock()
	defer lock.Unlock()

	tenantName := s.cfg.TenantPrefix + team
	tenants, err := s.wk.ListTenants(ctx)
	if err != nil {
		return fmt.Errorf("list weknora tenants: %w", err)
	}
	var tenantID int64
	for i := range tenants {
		if tenants[i].Name == tenantName {
			tenantID = tenants[i].ID
			break
		}
	}
	if tenantID == 0 {
		return nil
	}
	endpoints, err := s.wk.ListMCPEndpoints(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("list MCP endpoints for tenant %d: %w", tenantID, err)
	}
	readName := s.cfg.EndpointPrefix + worker
	names := map[string]bool{readName + knowledge.EndpointWriterSuffix: true}
	if !writerOnly {
		names[readName] = true
	}
	for i := range endpoints {
		ep := endpoints[i]
		if !names[ep.Name] && (writerOnly || endpointID == "" || ep.ID != endpointID) {
			continue
		}
		if err := s.wk.DeleteMCPEndpoint(ctx, tenantID, ep.ID); err != nil {
			return fmt.Errorf("delete MCP endpoint %q in tenant %d: %w", ep.ID, tenantID, err)
		}
	}
	return nil
}

func endpointIDChanged(provided, actual string) bool {
	return strings.TrimSpace(provided) != actual
}

func endpointMatches(ep *weknora.MCPEndpoint, desired weknora.MCPEndpointRequest) bool {
	if ep == nil {
		return false
	}
	if ep.Enabled != desired.Enabled || ep.Description != desired.Description ||
		ep.RateLimitPerMinute != desired.RateLimitPerMinute {
		return false
	}
	return sameStrings(ep.KnowledgeBaseIDs, desired.KnowledgeBaseIDs) && sameStrings(ep.Tools, desired.Tools)
}

func sameSettings(a, b weknora.DefaultSettings) bool {
	return a.ChatModelID == b.ChatModelID && a.UtilityModelID == b.UtilityModelID &&
		a.EmbeddingModelID == b.EmbeddingModelID && a.RerankModelID == b.RerankModelID &&
		a.VLMModelID == b.VLMModelID && a.ASRModelID == b.ASRModelID
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	aa := append([]string(nil), a...)
	bb := append([]string(nil), b...)
	sort.Strings(aa)
	sort.Strings(bb)
	for i := range aa {
		if aa[i] != bb[i] {
			return false
		}
	}
	return true
}

func appendUniqueStrings(base []string, extra ...string) []string {
	seen := make(map[string]bool, len(base)+len(extra))
	for _, item := range base {
		seen[item] = true
	}
	for _, item := range extra {
		if item == "" || seen[item] {
			continue
		}
		base = append(base, item)
		seen[item] = true
	}
	return base
}

func (s *Service) knowledgeBaseName(team string) string {
	return s.cfg.TenantPrefix + team + "-" + s.cfg.KnowledgeBaseName
}

func (s *Service) lockFor(team string) *sync.Mutex {
	value, _ := s.locks.LoadOrStore(team, &sync.Mutex{})
	return value.(*sync.Mutex)
}
