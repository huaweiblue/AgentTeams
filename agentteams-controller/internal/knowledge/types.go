// Package knowledge defines the control-plane contract between the
// AgentTeams controller and the knowledge provisioner. The provisioner owns
// all WeKnora tenant, model, knowledge-base and MCP-endpoint lifecycle; the
// controller only asks it to ensure resources by stable names.
package knowledge

import "context"

const (
	// MCPServerName is the stable name of the WeKnora MCP server projected
	// into a Worker's runtime configuration.
	MCPServerName = "weknora"
)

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
}

// Provisioner is the controller-side provisioner client interface.
type Provisioner interface {
	EnsureTeam(ctx context.Context, team string) (*EnsureTeamResponse, error)
	EnsureAgent(ctx context.Context, req EnsureAgentRequest) (*EnsureAgentResponse, error)
	RevokeAgent(ctx context.Context, team, worker, endpointID string) error
}
