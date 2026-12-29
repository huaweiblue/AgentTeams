package gitwrite

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// TokenResolver returns the server-side GitCode credential and API base URL
// for a team. The credential must come from a controller-owned record (a
// managed MCP connection configured through secure input) or controller env;
// it is never read from the write request.
type TokenResolver func(ctx context.Context, team string) (token, baseURL string, err error)

// GitCodeClient executes approved requests against the GitCode OpenAPI v5.
type GitCodeClient struct {
	HTTP             *http.Client
	Resolve          TokenResolver
	MaxResponseBytes int64
}

type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("GitCode API returned HTTP %d: %s", e.Status, e.Message)
}

func (c *GitCodeClient) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 20_000_000_000}
}

func (c *GitCodeClient) maxResponse() int64 {
	if c.MaxResponseBytes > 0 {
		return c.MaxResponseBytes
	}
	return 1 << 20
}

func apiErrorMessage(body []byte) string {
	var parsed struct {
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if json.Unmarshal(body, &parsed) == nil {
		if parsed.Message != "" {
			return truncate(parsed.Message, 300)
		}
		if parsed.Error != "" {
			return truncate(parsed.Error, 300)
		}
	}
	return truncate(strings.TrimSpace(string(body)), 300)
}

func (c *GitCodeClient) do(ctx context.Context, token, baseURL, method, path string, query url.Values, payload any) (int, map[string]any, error) {
	target := strings.TrimRight(baseURL, "/") + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	var reader io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "agentteams-controller-git-write-broker")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("GitCode API request failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, c.maxResponse()))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("cannot read GitCode API response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, nil, &apiError{Status: resp.StatusCode, Message: apiErrorMessage(body)}
	}
	var out map[string]any
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &out); err != nil {
			return resp.StatusCode, nil, fmt.Errorf("GitCode API returned invalid JSON")
		}
	}
	return resp.StatusCode, out, nil
}

func pick(source map[string]any, keys ...string) map[string]any {
	out := map[string]any{}
	for _, key := range keys {
		if value, ok := source[key]; ok && value != nil {
			out[key] = value
		}
	}
	return out
}

func escapeRepo(repo string) (string, string, error) {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("invalid repository %q", repo)
	}
	return url.PathEscape(parts[0]), url.PathEscape(parts[1]), nil
}

func escapeFilePath(path string) string {
	segments := strings.Split(path, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	return strings.Join(segments, "/")
}

func decodeArguments(req *Request) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(req.Arguments))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil || out == nil {
		return nil, errors.New("stored arguments are invalid")
	}
	return out, nil
}

func argString(args map[string]any, key string) string {
	if v, ok := args[key].(string); ok {
		return v
	}
	return ""
}

func argNumber(args map[string]any, key string) (int, bool) {
	switch n := args[key].(type) {
	case json.Number:
		i, err := n.Int64()
		if err != nil || i < 1 {
			return 0, false
		}
		return int(i), true
	case float64:
		if n < 1 || n != float64(int(n)) {
			return 0, false
		}
		return int(n), true
	default:
		return 0, false
	}
}

func isAlreadyExists(err error) bool {
	var apiErr *apiError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.Status != http.StatusBadRequest && apiErr.Status != http.StatusConflict && apiErr.Status != http.StatusUnprocessableEntity {
		return false
	}
	msg := strings.ToLower(apiErr.Message)
	return strings.Contains(msg, "exist") || strings.Contains(msg, "已存在") || strings.Contains(msg, "duplicate")
}

// Execute performs the GitCode API call for one claimed request.
func (c *GitCodeClient) Execute(ctx context.Context, req *Request) (json.RawMessage, error) {
	if c.Resolve == nil {
		return nil, errors.New("GitCode credential resolver is not configured")
	}
	token, baseURL, err := c.Resolve(ctx, req.Team)
	if err != nil {
		return nil, err
	}
	if token == "" || baseURL == "" {
		return nil, errors.New("GitCode credential is not configured")
	}
	owner, repo, err := escapeRepo(req.Repo)
	if err != nil {
		return nil, err
	}
	args, err := decodeArguments(req)
	if err != nil {
		return nil, err
	}
	prefix := "/repos/" + owner + "/" + repo
	var result map[string]any
	switch req.Tool {
	case ToolCreateBranch:
		payload := map[string]any{"refs": req.Base, "branch_name": req.Head}
		if desc := argString(args, "description"); desc != "" {
			payload["description"] = desc
		}
		_, body, err := c.do(ctx, token, baseURL, http.MethodPost, prefix+"/branches", nil, payload)
		if err != nil {
			if !isAlreadyExists(err) {
				return nil, err
			}
			// Idempotent retry: the branch already exists from an earlier
			// attempt whose response was lost. Read it back and continue.
			_, body, err = c.do(ctx, token, baseURL, http.MethodGet, prefix+"/branches/"+url.PathEscape(req.Head), nil, nil)
			if err != nil {
				return nil, err
			}
		}
		result = pick(body, "name", "commit", "default_branch", "protected")
	case ToolCreateOrUpdateFile:
		path := argString(args, "path")
		content := argString(args, "content")
		message := argString(args, "message")
		escaped := escapeFilePath(path)
		query := url.Values{"ref": {req.Head}}
		_, existing, getErr := c.do(ctx, token, baseURL, http.MethodGet, prefix+"/contents/"+escaped, query, nil)
		if getErr != nil {
			var apiErr *apiError
			if !errors.As(getErr, &apiErr) || apiErr.Status != http.StatusNotFound {
				return nil, getErr
			}
			existing = nil
		}
		payload := map[string]any{
			"content": base64.StdEncoding.EncodeToString([]byte(content)),
			"message": message,
			"branch":  req.Head,
		}
		if existing != nil {
			if sha, ok := existing["sha"].(string); ok && sha != "" {
				payload["sha"] = sha
				_, body, err := c.do(ctx, token, baseURL, http.MethodPut, prefix+"/contents/"+escaped, nil, payload)
				if err != nil {
					return nil, err
				}
				result = pick(body, "content", "commit")
				break
			}
		}
		_, body, err := c.do(ctx, token, baseURL, http.MethodPost, prefix+"/contents/"+escaped, nil, payload)
		if err != nil {
			if !isAlreadyExists(err) {
				return nil, err
			}
			// File appeared between the GET and POST: fetch its sha and
			// update instead of failing the approved write.
			_, existing, err = c.do(ctx, token, baseURL, http.MethodGet, prefix+"/contents/"+escaped, query, nil)
			if err != nil {
				return nil, err
			}
			sha, _ := existing["sha"].(string)
			if sha == "" {
				return nil, errors.New("GitCode file exists but its sha is unavailable")
			}
			payload["sha"] = sha
			_, body, err = c.do(ctx, token, baseURL, http.MethodPut, prefix+"/contents/"+escaped, nil, payload)
			if err != nil {
				return nil, err
			}
		}
		result = pick(body, "content", "commit")
	case ToolCreatePullRequest:
		payload := map[string]any{
			"title": argString(args, "title"),
			"head":  req.Head,
			"base":  req.Base,
			"draft": true,
		}
		if body := argString(args, "body"); body != "" {
			payload["body"] = body
		}
		_, body, err := c.do(ctx, token, baseURL, http.MethodPost, prefix+"/pulls", nil, payload)
		if err != nil {
			return nil, err
		}
		result = pick(body, "id", "number", "state", "draft", "html_url", "web_url", "title")
	case ToolUpdatePullRequest:
		number, ok := argNumber(args, "number")
		if !ok {
			return nil, errors.New("stored pull request number is invalid")
		}
		payload := map[string]any{}
		if title := argString(args, "title"); title != "" {
			payload["title"] = title
		}
		if body, present := args["body"]; present {
			payload["body"] = body
		}
		if draft, present := args["draft"].(bool); present {
			if draft {
				return nil, errors.New("draft may only be cleared")
			}
			payload["draft"] = false
		}
		_, body, err := c.do(ctx, token, baseURL, http.MethodPatch, fmt.Sprintf("%s/pulls/%d", prefix, number), nil, payload)
		if err != nil {
			return nil, err
		}
		result = pick(body, "id", "number", "state", "draft", "html_url", "web_url", "title")
	case ToolAddIssueComment:
		number, ok := argNumber(args, "number")
		if !ok {
			return nil, errors.New("stored issue number is invalid")
		}
		payload := map[string]any{"body": argString(args, "body")}
		_, body, err := c.do(ctx, token, baseURL, http.MethodPost, fmt.Sprintf("%s/issues/%d/comments", prefix, number), nil, payload)
		if err != nil {
			return nil, err
		}
		result = pick(body, "id", "body")
	default:
		return nil, fmt.Errorf("unsupported tool %q", req.Tool)
	}
	out, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return out, nil
}
