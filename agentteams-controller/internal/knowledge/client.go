package knowledge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Client is an HTTP client for the knowledge provisioner.
type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

var _ Provisioner = (*Client)(nil)

func NewClient(baseURL, token string) *Client {
	return &Client{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		token:   strings.TrimSpace(token),
		http:    &http.Client{Timeout: 2 * time.Minute},
	}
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
