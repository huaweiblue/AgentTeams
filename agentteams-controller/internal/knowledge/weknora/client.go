package weknora

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// MaxUploadBytes mirrors WeKnora's default per-file upload cap.
const MaxUploadBytes = 50 << 20

type Client struct {
	baseURL string
	apiKey  string
	http    *http.Client
}

func NewClient(baseURL, apiKey string) *Client {
	return &Client{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		apiKey:  strings.TrimSpace(apiKey),
		http:    &http.Client{Timeout: 2 * time.Minute},
	}
}

type APIError struct {
	Method     string
	Path       string
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("weknora %s %s returned %d: %s", e.Method, e.Path, e.StatusCode, e.Body)
}

func (c *Client) ListTenants(ctx context.Context) ([]Tenant, error) {
	var data struct {
		Items []Tenant `json:"items"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/v1/tenants/all", 0, nil, &data); err != nil {
		return nil, err
	}
	return data.Items, nil
}

func (c *Client) CreateTenant(ctx context.Context, name, description string) (*Tenant, error) {
	body := map[string]string{"name": name, "description": description}
	var out Tenant
	if err := c.do(ctx, http.MethodPost, "/api/v1/tenants", 0, body, &out); err != nil {
		return nil, err
	}
	if out.ID == 0 {
		return nil, fmt.Errorf("weknora created tenant without id (name=%s)", name)
	}
	return &out, nil
}

func (c *Client) ListModels(ctx context.Context, tenantID int64) ([]Model, error) {
	var out []Model
	if err := c.do(ctx, http.MethodGet, "/api/v1/models", tenantID, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) CreateModel(ctx context.Context, tenantID int64, req CreateModelRequest) (*Model, error) {
	var out Model
	if err := c.do(ctx, http.MethodPost, "/api/v1/models", tenantID, req, &out); err != nil {
		return nil, err
	}
	if out.ID == "" {
		return nil, fmt.Errorf("weknora created model without id (name=%s type=%s)", req.Name, req.Type)
	}
	return &out, nil
}

func (c *Client) ListKnowledgeBases(ctx context.Context, tenantID int64) ([]KnowledgeBase, error) {
	var out []KnowledgeBase
	if err := c.do(ctx, http.MethodGet, "/api/v1/knowledge-bases", tenantID, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) CreateKnowledgeBase(ctx context.Context, tenantID int64, name, description, embeddingModelID, summaryModelID string) (*KnowledgeBase, error) {
	body := map[string]string{
		"name":               name,
		"description":        description,
		"embedding_model_id": embeddingModelID,
		"summary_model_id":   summaryModelID,
	}
	var out KnowledgeBase
	if err := c.do(ctx, http.MethodPost, "/api/v1/knowledge-bases", tenantID, body, &out); err != nil {
		return nil, err
	}
	if out.ID == "" {
		return nil, fmt.Errorf("weknora created knowledge base without id (name=%s)", name)
	}
	return &out, nil
}

func (c *Client) GetDefaultSettings(ctx context.Context, tenantID int64) (*DefaultSettings, error) {
	var out DefaultSettings
	if err := c.do(ctx, http.MethodGet, "/api/v1/tenants/kv/default-settings", tenantID, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) PutDefaultSettings(ctx context.Context, tenantID int64, settings DefaultSettings) error {
	return c.do(ctx, http.MethodPut, "/api/v1/tenants/kv/default-settings", tenantID, settings, nil)
}

func (c *Client) ListMCPEndpoints(ctx context.Context, tenantID int64) ([]MCPEndpoint, error) {
	var out []MCPEndpoint
	if err := c.do(ctx, http.MethodGet, "/api/v1/mcp-endpoints", tenantID, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) CreateMCPEndpoint(ctx context.Context, tenantID int64, req MCPEndpointRequest) (*MCPEndpoint, error) {
	var out MCPEndpoint
	if err := c.do(ctx, http.MethodPost, "/api/v1/mcp-endpoints", tenantID, req, &out); err != nil {
		return nil, err
	}
	if out.ID == "" {
		return nil, fmt.Errorf("weknora created MCP endpoint without id (name=%s)", req.Name)
	}
	return &out, nil
}

func (c *Client) UpdateMCPEndpoint(ctx context.Context, tenantID int64, endpointID string, req MCPEndpointRequest) (*MCPEndpoint, error) {
	var out MCPEndpoint
	path := "/api/v1/mcp-endpoints/" + url.PathEscape(endpointID)
	if err := c.do(ctx, http.MethodPut, path, tenantID, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) DeleteMCPEndpoint(ctx context.Context, tenantID int64, endpointID string) error {
	path := "/api/v1/mcp-endpoints/" + url.PathEscape(endpointID)
	return c.do(ctx, http.MethodDelete, path, tenantID, nil, nil)
}

func (c *Client) RotateMCPEndpointToken(ctx context.Context, tenantID int64, endpointID string) (string, error) {
	var out struct {
		Token string `json:"token"`
	}
	path := "/api/v1/mcp-endpoints/" + url.PathEscape(endpointID) + "/rotate-token"
	if err := c.do(ctx, http.MethodPost, path, tenantID, nil, &out); err != nil {
		return "", err
	}
	if out.Token == "" {
		return "", fmt.Errorf("weknora rotated MCP endpoint token without returning a token")
	}
	return out.Token, nil
}

// CreateKnowledgeFromFile uploads one document into a knowledge base. WeKnora
// parses the document asynchronously and returns the created knowledge record.
func (c *Client) CreateKnowledgeFromFile(ctx context.Context, tenantID int64, knowledgeBaseID, filename string, content io.Reader) (*UploadedKnowledge, error) {
	if strings.TrimSpace(knowledgeBaseID) == "" {
		return nil, fmt.Errorf("knowledge base id is required")
	}
	if strings.TrimSpace(filename) == "" {
		return nil, fmt.Errorf("filename is required")
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		return nil, fmt.Errorf("build multipart upload: %w", err)
	}
	n, err := io.Copy(part, io.LimitReader(content, MaxUploadBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read upload content: %w", err)
	}
	if n > MaxUploadBytes {
		return nil, fmt.Errorf("document exceeds the %d MiB upload limit", MaxUploadBytes>>20)
	}
	if err := writer.WriteField("fileName", filename); err != nil {
		return nil, fmt.Errorf("build multipart upload: %w", err)
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("build multipart upload: %w", err)
	}
	path := "/api/v1/knowledge-bases/" + url.PathEscape(knowledgeBaseID) + "/knowledge/file"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", c.apiKey)
	req.Header.Set("X-Tenant-ID", strconv.FormatInt(tenantID, 10))
	req.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("weknora POST %s: %w", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("read weknora response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &APIError{Method: http.MethodPost, Path: path, StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(raw))}
	}
	var envelope struct {
		Success bool              `json:"success"`
		Data    UploadedKnowledge `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("decode weknora upload response: %w", err)
	}
	if !envelope.Success || envelope.Data.ID == "" {
		return nil, fmt.Errorf("weknora upload response has no knowledge id")
	}
	return &envelope.Data, nil
}

func (c *Client) do(ctx context.Context, method, path string, tenantID int64, in, out any) error {
	if c.baseURL == "" {
		return fmt.Errorf("weknora base URL is not configured")
	}
	if c.apiKey == "" {
		return fmt.Errorf("weknora API key is not configured")
	}
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("X-API-Key", c.apiKey)
	if tenantID != 0 {
		req.Header.Set("X-Tenant-ID", strconv.FormatInt(tenantID, 10))
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("weknora %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("read weknora response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &APIError{Method: method, Path: path, StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(raw))}
	}
	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	envelope := struct {
		Success bool            `json:"success"`
		Data    json.RawMessage `json:"data"`
	}{}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("decode weknora %s %s response: %w", method, path, err)
	}
	if len(envelope.Data) == 0 {
		return nil
	}
	if err := json.Unmarshal(envelope.Data, out); err != nil {
		return fmt.Errorf("decode weknora %s %s data: %w", method, path, err)
	}
	return nil
}
