// Package knowledge defines the control-plane contract between the
// AgentTeams controller and the knowledge provisioner. The provisioner owns
// all WeKnora tenant, model, knowledge-base and MCP-endpoint lifecycle; the
// controller only asks it to ensure resources by stable names.
package knowledge

import (
	"context"
	"io"
)

const (
	// MCPServerName is the stable name of the WeKnora MCP server projected
	// into a Worker's runtime configuration for read access.
	MCPServerName = "weknora"
	// MCPServerWriterName is the name of the write-capable server granted to
	// a team leader for curating the team's knowledge base.
	MCPServerWriterName = "weknora-write"
	// EndpointWriterSuffix distinguishes the write endpoint from the worker's
	// read endpoint in the team tenant.
	EndpointWriterSuffix = "-writer"
	// MaxDocumentBytes is the largest document the dashboard may upload into
	// a team knowledge base. WeKnora's own default upload cap is 50 MiB.
	MaxDocumentBytes = 50 << 20
)

// ValidationError marks a caller error (bad name, unknown knowledge base...).
// The provisioner and controller map it to HTTP 400 instead of 500.
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

type EnsureTeamRequest struct {
	Team string `json:"team"`
}

type EnsureTeamResponse struct {
	TenantID             int64  `json:"tenantId"`
	TenantName           string `json:"tenantName"`
	KnowledgeBaseID      string `json:"knowledgeBaseId"`
	KnowledgeBaseName    string `json:"knowledgeBaseName"`
	CreatedTenant        bool   `json:"createdTenant,omitempty"`
	CreatedKnowledgeBase bool   `json:"createdKnowledgeBase,omitempty"`
	ModelsProvisioned    bool   `json:"modelsProvisioned,omitempty"`
	DefaultsUpdated      bool   `json:"defaultsUpdated,omitempty"`
}

type EnsureAgentRequest struct {
	Team             string   `json:"team"`
	Worker           string   `json:"worker"`
	KnowledgeBaseIDs []string `json:"knowledgeBaseIds,omitempty"`
	// EndpointID is the endpoint id known from the controller-owned Secret.
	// When it is empty or differs from the endpoint currently registered
	// under the deterministic name, the provisioner rotates the endpoint
	// token and returns it once.
	EndpointID  string `json:"endpointId,omitempty"`
	RotateToken bool   `json:"rotateToken,omitempty"`
	// Writer is true when the endpoint is the team-leader curation endpoint.
	// It is scoped to the team knowledge base and exposes only the read
	// tools plus add_document/update_document.
	Writer bool `json:"writer,omitempty"`
}

type EnsureAgentResponse struct {
	TenantID          int64    `json:"tenantId"`
	TenantName        string   `json:"tenantName,omitempty"`
	KnowledgeBaseID   string   `json:"knowledgeBaseId"`
	KnowledgeBaseName string   `json:"knowledgeBaseName,omitempty"`
	EndpointID        string   `json:"endpointId"`
	EndpointName      string   `json:"endpointName"`
	KnowledgeBaseIDs  []string `json:"knowledgeBaseIds"`
	MCPURL            string   `json:"mcpUrl"`
	Token             string   `json:"token,omitempty"`
	TokenRotated      bool     `json:"tokenRotated,omitempty"`
	EndpointCreated   bool     `json:"endpointCreated,omitempty"`
	EndpointUpdated   bool     `json:"endpointUpdated,omitempty"`
}

type RevokeAgentRequest struct {
	Team       string `json:"team"`
	Worker     string `json:"worker"`
	EndpointID string `json:"endpointId,omitempty"`
	Writer     bool   `json:"writer,omitempty"`
}

// Provisioner is the controller-side provisioner client interface.
type Provisioner interface {
	EnsureTeam(ctx context.Context, team string) (*EnsureTeamResponse, error)
	EnsureAgent(ctx context.Context, req EnsureAgentRequest) (*EnsureAgentResponse, error)
	RevokeAgent(ctx context.Context, team, worker, endpointID string) error
	// RevokeAgentWriter removes only the leader's write endpoint.
	RevokeAgentWriter(ctx context.Context, team, worker, endpointID string) error
}

// KnowledgeBaseSummary is the dashboard-facing view of one knowledge base in
// a team's WeKnora tenant.
type KnowledgeBaseSummary struct {
	ID                  string `json:"id"`
	Name                string `json:"name"`
	Description         string `json:"description,omitempty"`
	IsTeamKnowledgeBase bool   `json:"isTeamKnowledgeBase,omitempty"`
}

type CreateKnowledgeBaseRequest struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type UploadKnowledgeDocumentResponse struct {
	KnowledgeID string `json:"knowledgeId"`
	Title       string `json:"title,omitempty"`
	FileName    string `json:"fileName,omitempty"`
	ParseStatus string `json:"parseStatus,omitempty"`
}

// KnowledgeBaseManager is implemented by the provisioner HTTP client and the
// provisioner service. It manages content under a team's tenant without
// granting an Agent any additional MCP scope.
type KnowledgeBaseManager interface {
	ListKnowledgeBases(ctx context.Context, team string) ([]KnowledgeBaseSummary, error)
	CreateKnowledgeBase(ctx context.Context, team string, req CreateKnowledgeBaseRequest) (*KnowledgeBaseSummary, error)
	UploadKnowledgeDocument(ctx context.Context, team, knowledgeBaseID, filename string, content io.Reader) (*UploadKnowledgeDocumentResponse, error)
}
