package releases

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// JenkinsClient triggers the release Jenkins job with buildWithParameters.
// The callback URL, release id and request id are passed as build
// parameters; the job is responsible for building/pushing the image and
// posting the signed callback to /api/v1/releases/callback.
type JenkinsClient struct {
	BaseURL      string
	Job          string
	User         string
	APIToken     string
	TriggerToken string
	HTTP         *http.Client
}

// Trigger starts the build and returns a job reference (the Jenkins queue URL
// when the server reports one, otherwise the job name).
func (c *JenkinsClient) Trigger(ctx context.Context, p BuildParams) (string, error) {
	base := strings.TrimSpace(c.BaseURL)
	job := strings.TrimSpace(c.Job)
	if base == "" || job == "" {
		return "", ErrNotConfigured
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid Jenkins base URL")
	}
	segments := make([]string, 0, 2*len(strings.Split(job, "/"))+2)
	segments = append(segments, "job")
	for _, seg := range strings.Split(job, "/") {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			return "", fmt.Errorf("invalid Jenkins job name")
		}
		segments = append(segments, seg, "job")
	}
	segments = append(segments[:len(segments)-1], "buildWithParameters")
	u = u.JoinPath(segments...)
	q := u.Query()
	if c.TriggerToken != "" {
		q.Set("token", c.TriggerToken)
	}
	for k, v := range map[string]string{
		"release_id":   p.ReleaseID,
		"request_id":   p.RequestID,
		"app":          p.App,
		"repo":         p.Repo,
		"ref":          p.Ref,
		"sha":          p.SHA,
		"tag":          p.Tag,
		"version":      p.Version,
		"env":          p.Env,
		"image_tag":    p.ImageTag,
		"callback_url": p.CallbackURL,
	} {
		if v != "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), nil)
	if err != nil {
		return "", fmt.Errorf("build Jenkins request failed")
	}
	if c.User != "" || c.APIToken != "" {
		req.SetBasicAuth(c.User, c.APIToken)
	}
	client := c.httpClient()
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("jenkins trigger failed: %s", sanitizeError(err))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated &&
		resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusFound &&
		resp.StatusCode != http.StatusSeeOther {
		return "", fmt.Errorf("jenkins trigger returned %d: %s", resp.StatusCode, sanitizeText(string(body)))
	}
	if queue := strings.TrimSpace(resp.Header.Get("Location")); queue != "" {
		return queue, nil
	}
	return job, nil
}

func (c *JenkinsClient) httpClient() *http.Client {
	base := c.HTTP
	if base == nil {
		base = &http.Client{Timeout: 30 * time.Second}
	}
	clone := *base
	// Keep the initial buildWithParameters response so the Location header
	// (the queue item) is visible instead of following the redirect to HTML.
	clone.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &clone
}
