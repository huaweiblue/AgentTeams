package gitwrite

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Sentinel errors mapped to HTTP statuses by the server handler.
var (
	ErrInvalid           = errors.New("invalid git write request")
	ErrRepoNotAllowed    = errors.New("repository is not allowed for brokered writes")
	ErrSelfApproval      = errors.New("requester cannot approve their own request")
	ErrForbidden         = errors.New("actor is not allowed to perform this git write action")
	ErrState             = errors.New("request state does not allow this action")
	ErrExpired           = errors.New("git write request expired")
	ErrInProgress        = errors.New("request execution is already in progress")
	ErrAttemptsExhausted = errors.New("execution attempts exhausted")
	ErrNotApproved       = errors.New("request has not been approved")
	ErrNotFound          = errors.New("git write request not found")
	ErrNotConfigured     = errors.New("git write executor is not configured")
)

// Policy is the allowlist configuration for the broker. Zero values are
// intentionally restrictive: no repository is allowed until configured.
type Policy struct {
	AllowedRepos     []string
	HeadPrefix       string
	ProtectedRefs    []string
	TTL              time.Duration
	StaleAfter       time.Duration
	MaxAttempts      int
	MaxArgumentBytes int
}

func (p Policy) normalized() Policy {
	out := p
	if out.HeadPrefix == "" {
		out.HeadPrefix = "at-squad/"
	}
	if len(out.ProtectedRefs) == 0 {
		out.ProtectedRefs = []string{"main", "master", "develop"}
	}
	if out.TTL <= 0 {
		out.TTL = 10 * time.Minute
	}
	if out.StaleAfter <= 0 {
		out.StaleAfter = 2 * time.Minute
	}
	if out.MaxAttempts <= 0 {
		out.MaxAttempts = 3
	}
	if out.MaxArgumentBytes <= 0 {
		out.MaxArgumentBytes = 256 << 10
	}
	return out
}

var (
	repoPattern   = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	taskIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	branchPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)
)

func (p Policy) repoAllowed(repo string) bool {
	for _, allowed := range p.AllowedRepos {
		if strings.EqualFold(strings.TrimSpace(allowed), repo) {
			return true
		}
	}
	return false
}

func (p Policy) protectedRef(ref string) bool {
	for _, protected := range p.ProtectedRefs {
		if ref == protected {
			return true
		}
	}
	return false
}

func validRepo(repo string) bool { return repoPattern.MatchString(repo) }

func validBranchName(name string) bool {
	if !branchPattern.MatchString(name) {
		return false
	}
	if strings.Contains(name, "..") || strings.Contains(name, "//") || strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".lock") {
		return false
	}
	return true
}

func validateRefs(p Policy, base, head string) error {
	if base == "" || head == "" {
		return fmt.Errorf("%w: base and head are required", ErrInvalid)
	}
	if !validBranchName(base) || !validBranchName(head) {
		return fmt.Errorf("%w: invalid branch name", ErrInvalid)
	}
	if base == head {
		return fmt.Errorf("%w: head must differ from base", ErrInvalid)
	}
	if p.protectedRef(head) {
		return fmt.Errorf("%w: head ref %q is protected", ErrInvalid, head)
	}
	if !strings.HasPrefix(head, p.HeadPrefix) {
		return fmt.Errorf("%w: head ref must start with %q", ErrInvalid, p.HeadPrefix)
	}
	return nil
}

// sensitiveKeys rejects credential-shaped keys anywhere in brokered
// arguments so that secrets can never be persisted in the ledger or sent to
// the GitCode API as part of a write payload.
var sensitiveKeys = []string{"token", "secret", "password", "passwd", "authorization", "header", "cookie", "credential", "apikey", "api_key", "private_key"}

func rejectSensitiveKeys(value any, path string) error {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			lower := strings.ToLower(key)
			for _, bad := range sensitiveKeys {
				if strings.Contains(lower, bad) {
					return fmt.Errorf("%w: argument %s%s is not allowed", ErrInvalid, path, key)
				}
			}
			if err := rejectSensitiveKeys(child, path+key+"."); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range v {
			if err := rejectSensitiveKeys(child, path); err != nil {
				return err
			}
		}
	}
	return nil
}

func stringField(m map[string]any, key string, required bool, maxLen int) (string, bool, error) {
	raw, ok := m[key]
	if !ok {
		if required {
			return "", false, fmt.Errorf("%w: %s is required", ErrInvalid, key)
		}
		return "", false, nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", true, fmt.Errorf("%w: %s must be a string", ErrInvalid, key)
	}
	if len(s) > maxLen {
		return "", true, fmt.Errorf("%w: %s is too long", ErrInvalid, key)
	}
	return s, true, nil
}

func intField(m map[string]any, key string, required bool) (int, bool, error) {
	raw, ok := m[key]
	if !ok {
		if required {
			return 0, false, fmt.Errorf("%w: %s is required", ErrInvalid, key)
		}
		return 0, false, nil
	}
	switch n := raw.(type) {
	case json.Number:
		i, err := n.Int64()
		if err != nil || i < 1 {
			return 0, true, fmt.Errorf("%w: %s must be a positive integer", ErrInvalid, key)
		}
		return int(i), true, nil
	case float64:
		if n < 1 || n != float64(int(n)) {
			return 0, true, fmt.Errorf("%w: %s must be a positive integer", ErrInvalid, key)
		}
		return int(n), true, nil
	default:
		return 0, true, fmt.Errorf("%w: %s must be a positive integer", ErrInvalid, key)
	}
}

func boolField(m map[string]any, key string, required bool) (bool, bool, error) {
	raw, ok := m[key]
	if !ok {
		if required {
			return false, false, fmt.Errorf("%w: %s is required", ErrInvalid, key)
		}
		return false, false, nil
	}
	b, ok := raw.(bool)
	if !ok {
		return false, true, fmt.Errorf("%w: %s must be a boolean", ErrInvalid, key)
	}
	return b, true, nil
}

func validFilePath(path string) bool {
	if path == "" || len(path) > 512 || strings.HasPrefix(path, "/") || strings.HasPrefix(path, "\\") {
		return false
	}
	for _, r := range path {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "" || segment == "." || segment == ".." || segment == ".git" {
			return false
		}
	}
	return !strings.Contains(path, "\\")
}

// canonicalArguments validates tool-specific arguments and returns a
// canonical JSON encoding (encoding/json sorts object keys) used for the
// idempotency digest and the persisted record.
func canonicalArguments(tool Tool, raw json.RawMessage, maxBytes int) (json.RawMessage, error) {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	if len(raw) > maxBytes {
		return nil, fmt.Errorf("%w: arguments are too large", ErrInvalid)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var parsed map[string]any
	if err := dec.Decode(&parsed); err != nil || parsed == nil {
		return nil, fmt.Errorf("%w: arguments must be a JSON object", ErrInvalid)
	}
	if err := rejectSensitiveKeys(parsed, ""); err != nil {
		return nil, err
	}
	allowed := map[string]bool{}
	switch tool {
	case ToolCreateBranch:
		allowed["description"] = true
		if _, _, err := stringField(parsed, "description", false, 1000); err != nil {
			return nil, err
		}
		for key := range parsed {
			if key == "branch_name" || key == "refs" {
				return nil, fmt.Errorf("%w: branch_name/refs are derived from head/base", ErrInvalid)
			}
			if !allowed[key] {
				return nil, fmt.Errorf("%w: unknown argument %q", ErrInvalid, key)
			}
		}
	case ToolCreateOrUpdateFile:
		allowed["path"], allowed["content"], allowed["message"] = true, true, true
		path, _, err := stringField(parsed, "path", true, 512)
		if err != nil {
			return nil, err
		}
		if !validFilePath(path) {
			return nil, fmt.Errorf("%w: path must be a clean repository-relative path", ErrInvalid)
		}
		if _, _, err := stringField(parsed, "content", true, 512<<10); err != nil {
			return nil, err
		}
		if msg, _, err := stringField(parsed, "message", true, 500); err != nil {
			return nil, err
		} else if strings.TrimSpace(msg) == "" {
			return nil, fmt.Errorf("%w: message must not be empty", ErrInvalid)
		}
		for key := range parsed {
			if !allowed[key] {
				return nil, fmt.Errorf("%w: unknown argument %q", ErrInvalid, key)
			}
		}
	case ToolCreatePullRequest:
		allowed["title"], allowed["body"], allowed["draft"] = true, true, true
		if title, _, err := stringField(parsed, "title", true, 300); err != nil {
			return nil, err
		} else if strings.TrimSpace(title) == "" {
			return nil, fmt.Errorf("%w: title must not be empty", ErrInvalid)
		}
		if _, _, err := stringField(parsed, "body", false, 64<<10); err != nil {
			return nil, err
		}
		for key := range parsed {
			if key == "draft" {
				continue
			}
			if !allowed[key] {
				return nil, fmt.Errorf("%w: unknown argument %q (head/base/draft are controlled by the broker)", ErrInvalid, key)
			}
		}
		// Draft is always forced: a brokered PR can never be created ready
		// for merge.
		parsed["draft"] = true
	case ToolUpdatePullRequest:
		allowed["number"], allowed["title"], allowed["body"], allowed["draft"] = true, true, true, true
		if _, _, err := intField(parsed, "number", true); err != nil {
			return nil, err
		}
		changed := false
		if _, present, err := stringField(parsed, "title", false, 300); err != nil {
			return nil, err
		} else if present {
			changed = true
		}
		if _, present, err := stringField(parsed, "body", false, 64<<10); err != nil {
			return nil, err
		} else if present {
			changed = true
		}
		if draft, present, err := boolField(parsed, "draft", false); err != nil {
			return nil, err
		} else if present {
			if draft {
				return nil, fmt.Errorf("%w: draft may only be cleared (false), never re-enabled", ErrInvalid)
			}
			changed = true
		}
		if !changed {
			return nil, fmt.Errorf("%w: update_pull_request needs title, body or draft=false", ErrInvalid)
		}
		for key := range parsed {
			if !allowed[key] {
				return nil, fmt.Errorf("%w: unknown argument %q (only title/body/draft may change)", ErrInvalid, key)
			}
		}
	case ToolAddIssueComment:
		allowed["number"], allowed["body"] = true, true
		if _, _, err := intField(parsed, "number", true); err != nil {
			return nil, err
		}
		if body, _, err := stringField(parsed, "body", true, 64<<10); err != nil {
			return nil, err
		} else if strings.TrimSpace(body) == "" {
			return nil, fmt.Errorf("%w: body must not be empty", ErrInvalid)
		}
		for key := range parsed {
			if !allowed[key] {
				return nil, fmt.Errorf("%w: unknown argument %q", ErrInvalid, key)
			}
		}
	default:
		return nil, fmt.Errorf("%w: tool %q is not allowlisted", ErrInvalid, tool)
	}
	out, err := json.Marshal(parsed)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot encode arguments", ErrInvalid)
	}
	if len(out) > maxBytes {
		return nil, fmt.Errorf("%w: arguments are too large", ErrInvalid)
	}
	return out, nil
}
