package releases

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// HTTPHook is a signed JSON webhook used for the production deploy hook and
// the rollback hook. It implements Deployer and Rollbacker.
type HTTPHook struct {
	URL    string
	Secret string
	Action string
	HTTP   *http.Client
}

type hookPayload struct {
	Event   string `json:"event"`
	Payload any    `json:"payload"`
}

func (h *HTTPHook) post(ctx context.Context, event string, payload any) error {
	if strings.TrimSpace(h.URL) == "" {
		return ErrNotConfigured
	}
	body, err := json.Marshal(hookPayload{Event: event, Payload: payload})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("invalid %s hook URL", h.Action)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "agentteams-controller")
	if h.Secret != "" {
		req.Header.Set("X-AgentTeams-Signature", SignPayload(h.Secret, body))
	}
	client := h.HTTP
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%s hook failed: %s", h.Action, sanitizeError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s hook returned %d: %s", h.Action, resp.StatusCode, sanitizeText(string(msg)))
	}
	return nil
}

// Deploy calls the production deploy hook.
func (h *HTTPHook) Deploy(ctx context.Context, payload DeployPayload) error {
	return h.post(ctx, "release.prod_deploy", payload)
}

// Rollback calls the rollback hook.
func (h *HTTPHook) Rollback(ctx context.Context, payload RollbackPayload) error {
	return h.post(ctx, "release.rollback", payload)
}
