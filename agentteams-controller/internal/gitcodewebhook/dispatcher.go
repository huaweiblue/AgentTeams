package gitcodewebhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// DispatcherFunc adapts a function to the Dispatcher interface.
type DispatcherFunc func(ctx context.Context, ev Event) error

// Dispatch implements Dispatcher.
func (f DispatcherFunc) Dispatch(ctx context.Context, ev Event) error { return f(ctx, ev) }

// NoopDispatcher records intents in the ledger without calling downstream.
type NoopDispatcher struct{}

// Dispatch implements Dispatcher.
func (NoopDispatcher) Dispatch(context.Context, Event) error { return nil }

// HTTPDispatcher forwards normalized events to a downstream HTTP endpoint.
// The JSON body is the Event; when Secret is non-empty the request carries
// X-AgentTeams-Signature: sha256=<hex hmac-sha256(body)> so the receiver can
// authenticate the controller. Non-2xx responses are treated as failures.
type HTTPDispatcher struct {
	URL    string
	Secret []byte
	Client *http.Client
}

// Dispatch implements Dispatcher.
func (d *HTTPDispatcher) Dispatch(ctx context.Context, ev Event) error {
	body, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("gitcodewebhook: encode dispatch: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.URL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("gitcodewebhook: build dispatch request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-AgentTeams-Event", "gitcode.event")
	if len(d.Secret) > 0 {
		mac := hmac.New(sha256.New, d.Secret)
		mac.Write(body)
		req.Header.Set("X-AgentTeams-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	client := d.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("gitcodewebhook: dispatch request failed: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("gitcodewebhook: downstream returned status %d", resp.StatusCode)
	}
	return nil
}
