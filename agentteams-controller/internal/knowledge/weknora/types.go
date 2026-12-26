package weknora

// ModelConfig is the provisioner-side model template. It is stored in a
// Secret (models.json) so model credentials never appear in the controller CR
// or in the provisioner Pod spec.
type ModelConfig struct {
	BaseURL   string    `json:"base_url"`
	Embedding ModelSpec `json:"embedding"`
	Chat      ModelSpec `json:"chat"`
	Rerank    ModelSpec `json:"rerank"`
}

type ModelSpec struct {
	Name            string `json:"name"`
	Type            string `json:"type"`
	APIKey          string `json:"api_key"`
	Source          string `json:"source"`
	Provider        string `json:"provider"`
	InterfaceType   string `json:"interface_type"`
	Dimension       int    `json:"dimension,omitempty"`
	ContextWindow   int    `json:"context_window,omitempty"`
	MaxOutputTokens int    `json:"max_output_tokens,omitempty"`
	SupportsVision  bool   `json:"supports_vision,omitempty"`
}

type Tenant struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type Model struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Type   string `json:"type"`
	Status string `json:"status"`
}

type KnowledgeBase struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Description      string `json:"description,omitempty"`
	EmbeddingModelID string `json:"embedding_model_id"`
	SummaryModelID   string `json:"summary_model_id"`
}

// UploadedKnowledge is the subset of a WeKnora knowledge record returned by
// the file-upload endpoint. Ingestion/parsing continues asynchronously.
type UploadedKnowledge struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	ParseStatus string `json:"parse_status"`
	Status      string `json:"status"`
}

type DefaultSettings struct {
	ChatModelID      string `json:"chat_model_id"`
	UtilityModelID   string `json:"utility_model_id"`
	EmbeddingModelID string `json:"embedding_model_id"`
	RerankModelID    string `json:"rerank_model_id"`
	VLMModelID       string `json:"vlm_model_id"`
	ASRModelID       string `json:"asr_model_id"`
}

type MCPEndpoint struct {
	ID                 string   `json:"id"`
	TenantID           int64    `json:"tenant_id"`
	Name               string   `json:"name"`
	Description        string   `json:"description"`
	Enabled            bool     `json:"enabled"`
	KnowledgeBaseIDs   []string `json:"knowledge_base_ids"`
	Tools              []string `json:"tools"`
	RateLimitPerMinute int      `json:"rate_limit_per_minute"`
	Path               string   `json:"path"`
	Token              string   `json:"token,omitempty"`
}

type MCPEndpointRequest struct {
	Name               string   `json:"name"`
	Description        string   `json:"description,omitempty"`
	Enabled            bool     `json:"enabled"`
	KnowledgeBaseIDs   []string `json:"knowledge_base_ids"`
	Tools              []string `json:"tools"`
	RateLimitPerMinute int      `json:"rate_limit_per_minute,omitempty"`
}

type CreateModelRequest struct {
	Name        string         `json:"name"`
	DisplayName string         `json:"display_name"`
	Type        string         `json:"type"`
	Source      string         `json:"source"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters"`
}
