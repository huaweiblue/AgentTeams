package knowledge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client is an HTTP client for the knowledge provisioner.
type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

var (
	_ Provisioner          = (*Client)(nil)
	_ KnowledgeBaseManager = (*Client)(nil)
)

func NewClient(baseURL, token string) *Client {
	return &Client{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		token:   strings.TrimSpace(token),
		http:    &http.Client{Timeout: 2 * time.Minute},
	}
}

func (c *Client) ListKnowledgeBases(ctx context.Context, team string) ([]KnowledgeBaseSummary, error) {
	var out []KnowledgeBaseSummary
	path := "/v1/teams/" + url.PathEscape(team) + "/knowledge-bases"
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) CreateKnowledgeBase(ctx context.Context, team string, req CreateKnowledgeBaseRequest) (*KnowledgeBaseSummary, error) {
	var out KnowledgeBaseSummary
	path := "/v1/teams/" + url.PathEscape(team) + "/knowledge-bases"
	if err := c.do(ctx, http.MethodPost, path, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) UploadKnowledgeDocument(ctx context.Context, team, knowledgeBaseID, filename string, content io.Reader) (*UploadKnowledgeDocumentResponse, error) {
	if content == nil {
		return nil, errors.New("file content is required")
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		return nil, fmt.Errorf("build knowledge upload: %w", err)
	}
	n, err := io.Copy(part, io.LimitReader(content, MaxDocumentBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read knowledge upload: %w", err)
	}
	if n > MaxDocumentBytes {
		return nil, fmt.Errorf("document exceeds the %d MiB upload limit", MaxDocumentBytes>>20)
	}
	_ = writer.WriteField("fileName", filename)
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("build knowledge upload: %w", err)
	}
	path := "/v1/teams/" + url.PathEscape(team) + "/knowledge-bases/" + url.PathEscape(knowledgeBaseID) + "/documents"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("knowledge provisioner request %s %s: %w", http.MethodPost, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read knowledge provisioner response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &HTTPError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(raw))}
	}
	var envelope struct {
		Data UploadKnowledgeDocumentResponse `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("decode knowledge provisioner response: %w", err)
	}
	return &envelope.Data, nil
}

// HTTPError reports a non-2xx response from the provisioner.
type HTTPError struct {
	StatusCode int
	Body       string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("knowledge provisioner returned %d: %s", e.StatusCode, e.Body)
}

func (c *Client) EnsureTeam(ctx context.Context, team string) (*EnsureTeamResponse, error) {
	var out EnsureTeamResponse
	if err := c.do(ctx, http.MethodPost, "/v1/teams/ensure", EnsureTeamRequest{Team: team}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) EnsureAgent(ctx context.Context, req EnsureAgentRequest) (*EnsureAgentResponse, error) {
	var out EnsureAgentResponse
	if err := c.do(ctx, http.MethodPost, "/v1/agents/ensure", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) RevokeAgent(ctx context.Context, team, worker, endpointID string) error {
	return c.do(ctx, http.MethodPost, "/v1/agents/revoke", RevokeAgentRequest{
		Team:       team,
		Worker:     worker,
		EndpointID: endpointID,
	}, nil)
}

func (c *Client) RevokeAgentWriter(ctx context.Context, team, worker, endpointID string) error {
	return c.do(ctx, http.MethodPost, "/v1/agents/revoke", RevokeAgentRequest{
		Team:       team,
		Worker:     worker,
		EndpointID: endpointID,
		Writer:     true,
	}, nil)
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	if c.baseURL == "" {
		return errors.New("knowledge provisioner URL is not configured")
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
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("knowledge provisioner request %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read knowledge provisioner response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &HTTPError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(raw))}
	}
	envelope := struct {
		Data json.RawMessage `json:"data"`
	}{}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("decode knowledge provisioner response: %w", err)
	}
	if out == nil || len(envelope.Data) == 0 {
		return nil
	}
	if err := json.Unmarshal(envelope.Data, out); err != nil {
		return fmt.Errorf("decode knowledge provisioner data: %w", err)
	}
	return nil
}
