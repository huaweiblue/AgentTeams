package releases

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/casstore"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

const (
	releaseIndexDir = "_index"
	maxNoteLen      = 500
	maxErrorLen     = 300
)

var (
	nameRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	refRe    = regexp.MustCompile(`^[A-Za-z0-9._/@+-]{1,200}$`)
	shaRe    = regexp.MustCompile(`^[A-Fa-f0-9]{4,64}$`)
	idRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	secretRe = regexp.MustCompile(`(?i)\b(token|secret|password|passwd|authorization|api[_-]?key)\s*[=:]\s*\S+`)
	bearerRe = regexp.MustCompile(`(?i)Bearer\s+\S+`)
)

// Service is the release ledger and approval gate.
type Service struct {
	store *casstore.Store
	opts  Options
	now   func() time.Time
}

// New builds a release Service. Storage is required; the callback secret is
// required for callbacks but not for read/trigger operations.
func New(opts Options) (*Service, error) {
	if opts.Storage == nil {
		return nil, errors.New("releases: storage is required")
	}
	prefix := opts.Prefix
	if prefix == "" {
		prefix = "releases"
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Service{store: casstore.New(opts.Storage, prefix), opts: opts, now: now}, nil
}

type indexDoc struct {
	App     string `json:"app"`
	Version string `json:"version"`
}

// Trigger records a release and triggers the Jenkins build. A repeat of the
// same request_id (or, without a request_id, the same app+version+content)
// returns the existing release with duplicate=true and does not trigger a
// second build.
func (s *Service) Trigger(ctx context.Context, req TriggerRequest, actor Actor) (Release, bool, error) {
	norm, err := normalizeTrigger(req)
	if err != nil {
		return Release{}, false, err
	}
	if !actor.CanTrigger() {
		return Release{}, false, ErrForbidden
	}
	if s.opts.Builder == nil {
		return Release{}, false, ErrNotConfigured
	}
	now := s.now().UTC()
	releaseID := norm.RequestID
	if releaseID == "" {
		sum := sha256.Sum256([]byte(norm.App + "\x00" + norm.Version))
		releaseID = "rel-" + hex.EncodeToString(sum[:8])
	}
	if norm.RequestID != "" {
		if existing, found, err := s.loadByID(ctx, releaseID); err != nil {
			return Release{}, false, err
		} else if found {
			if sameTriggerContent(existing, norm) {
				s.ensureIndex(ctx, existing.ReleaseID, norm.App, norm.Version)
				return existing, true, nil
			}
			return Release{}, false, ErrConflict
		}
	}
	rec := Release{
		ReleaseID:     releaseID,
		RequestID:     norm.RequestID,
		App:           norm.App,
		Repo:          norm.Repo,
		Ref:           norm.Ref,
		SHA:           norm.SHA,
		Tag:           norm.Tag,
		Version:       norm.Version,
		Env:           Environment(norm.Env),
		Status:        StatusTriggered,
		TriggeredBy:   actor.Who,
		TriggeredRole: actor.Role,
		TriggeredAt:   now,
		CallbackURL:   s.opts.CallbackURL,
	}
	name := recordName(norm.App, norm.Version)
	raw, err := json.Marshal(rec)
	if err != nil {
		return Release{}, false, err
	}
	if err := s.store.Create(ctx, name, raw); err != nil {
		if !errors.Is(err, oss.ErrPreconditionFailed) {
			return Release{}, false, err
		}
		existing, lerr := s.loadRecordName(ctx, name)
		if lerr != nil {
			return Release{}, false, lerr
		}
		if sameTriggerContent(existing, norm) {
			s.ensureIndex(ctx, existing.ReleaseID, norm.App, norm.Version)
			return existing, true, nil
		}
		return Release{}, false, ErrConflict
	}
	if err := s.createIndex(ctx, releaseID, norm.App, norm.Version); err != nil {
		// A request id may not be reused for a different app/version, and the
		// record key app+version is already taken: report a conflict.
		if errors.Is(err, oss.ErrPreconditionFailed) {
			return Release{}, false, ErrConflict
		}
		return Release{}, false, err
	}
	s.audit(ctx, actor, "release.triggered", rec,
		fmt.Sprintf("repo=%s ref=%s sha=%s tag=%s", norm.Repo, norm.Ref, norm.SHA, norm.Tag))

	job, err := s.opts.Builder.Trigger(ctx, BuildParams{
		ReleaseID:   releaseID,
		RequestID:   norm.RequestID,
		App:         norm.App,
		Repo:        norm.Repo,
		Ref:         norm.Ref,
		SHA:         norm.SHA,
		Tag:         norm.Tag,
		Version:     norm.Version,
		Env:         norm.Env,
		ImageTag:    norm.Version,
		CallbackURL: s.opts.CallbackURL,
	})
	if err != nil {
		failed, _, uerr := s.update(ctx, releaseID, func(r *Release) (bool, error) {
			if r.Status != StatusTriggered {
				return false, ErrInvalidState
			}
			r.Status = StatusFailed
			r.Error = sanitizeError(err)
			return true, nil
		})
		if uerr == nil {
			s.audit(ctx, actor, "release.failed", failed, "jenkins trigger failed: "+failed.Error)
		}
		return failed, false, fmt.Errorf("trigger build: %w", err)
	}
	updated, _, uerr := s.update(ctx, releaseID, func(r *Release) (bool, error) {
		r.JenkinsJob = job
		return true, nil
	})
	if uerr != nil {
		return Release{}, false, uerr
	}
	return updated, false, nil
}

// Callback verifies the HMAC-signed Jenkins build callback and advances the
// release state. Duplicate callbacks are no-ops.
func (s *Service) Callback(ctx context.Context, headers http.Header, body []byte) (Release, error) {
	if s.opts.CallbackSecret == "" {
		return Release{}, ErrNotConfigured
	}
	if !VerifySignature(s.opts.CallbackSecret, headers, body) {
		return Release{}, ErrInvalidSignature
	}
	var req CallbackRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return Release{}, fmt.Errorf("%w: invalid callback body", ErrInvalidInput)
	}
	if !idRe.MatchString(req.ReleaseID) {
		return Release{}, fmt.Errorf("%w: invalid release_id", ErrInvalidInput)
	}
	status := strings.ToLower(strings.TrimSpace(req.Status))
	req.Image = strings.TrimSpace(req.Image)
	req.Digest = strings.TrimSpace(req.Digest)
	req.LogsURL = strings.TrimSpace(req.LogsURL)
	if len(req.Image) > 512 || len(req.Digest) > 256 || len(req.LogsURL) > 512 {
		return Release{}, fmt.Errorf("%w: callback fields too long", ErrInvalidInput)
	}
	if req.LogsURL != "" && !strings.HasPrefix(req.LogsURL, "https://") && !strings.HasPrefix(req.LogsURL, "http://") {
		return Release{}, fmt.Errorf("%w: invalid logs_url", ErrInvalidInput)
	}
	if status != CallbackSucceeded && status != "success" && status != CallbackFailed {
		return Release{}, fmt.Errorf("%w: unknown callback status", ErrInvalidInput)
	}
	now := s.now().UTC()
	rel, changed, err := s.update(ctx, req.ReleaseID, func(r *Release) (bool, error) {
		if status == CallbackSucceeded || status == "success" {
			if r.CallbackState == CallbackSucceeded {
				return false, nil
			}
			if r.Status != StatusTriggered {
				return false, ErrInvalidState
			}
			r.Image = req.Image
			r.Digest = req.Digest
			r.LogsURL = req.LogsURL
			r.CallbackState = CallbackSucceeded
			r.CallbackAt = &now
			if r.Env == EnvProd {
				r.Status = StatusAwaitingApproval
			} else {
				r.Status = StatusStaged
				r.StagedAt = &now
			}
			return true, nil
		}
		if r.CallbackState == CallbackFailed {
			return false, nil
		}
		if r.Status != StatusTriggered {
			return false, ErrInvalidState
		}
		r.CallbackState = CallbackFailed
		r.CallbackAt = &now
		r.Status = StatusFailed
		msg := strings.TrimSpace(req.Message)
		if msg == "" {
			msg = "build failed"
		}
		r.Error = sanitizeText(msg)
		return true, nil
	})
	if err != nil {
		return Release{}, err
	}
	if !changed {
		return rel, nil
	}
	jenkinsActor := Actor{Who: "jenkins", Role: "system"}
	switch rel.Status {
	case StatusStaged:
		s.audit(ctx, jenkinsActor, "release.staged", rel, fmt.Sprintf("image=%s digest=%s", rel.Image, rel.Digest))
	case StatusAwaitingApproval:
		s.audit(ctx, jenkinsActor, "release.awaiting_approval", rel, fmt.Sprintf("image=%s digest=%s", rel.Image, rel.Digest))
		s.notifyApproval(ctx, rel)
	case StatusFailed:
		s.audit(ctx, jenkinsActor, "release.failed", rel, "callback reported failure: "+rel.Error)
	}
	return rel, nil
}

// Approve records human approval for a production release and runs the
// production deploy hook when one is configured. Self-approval is rejected.
func (s *Service) Approve(ctx context.Context, releaseID string, actor Actor, note string) (Release, error) {
	if !actor.CanDecide() {
		return Release{}, ErrForbidden
	}
	now := s.now().UTC()
	rel, _, err := s.update(ctx, releaseID, func(r *Release) (bool, error) {
		if r.Status != StatusAwaitingApproval {
			return false, ErrInvalidState
		}
		if actor.Who != "" && r.TriggeredBy == actor.Who {
			return false, ErrForbidden
		}
		r.Status = StatusApproved
		r.ApprovedBy = actor.Who
		r.ApprovedRole = actor.Role
		r.ApprovedAt = &now
		r.ApprovalNote = truncate(strings.TrimSpace(note), maxNoteLen)
		return true, nil
	})
	if err != nil {
		return Release{}, err
	}
	s.audit(ctx, actor, "release.approved", rel, "note="+rel.ApprovalNote)
	if s.opts.Deployer == nil {
		// No deploy hook configured: the release stays approved and the
		// operator performs the roll.forward per the runbook.
		return rel, nil
	}
	rel, _, err = s.update(ctx, releaseID, func(r *Release) (bool, error) {
		if r.Status != StatusApproved {
			return false, ErrInvalidState
		}
		r.Status = StatusProdDeploying
		return true, nil
	})
	if err != nil {
		return Release{}, err
	}
	s.audit(ctx, actor, "release.prod_deploying", rel, "")
	depErr := s.opts.Deployer.Deploy(ctx, DeployPayload{
		ReleaseID:  rel.ReleaseID,
		App:        rel.App,
		Version:    rel.Version,
		Env:        string(rel.Env),
		Image:      rel.Image,
		Digest:     rel.Digest,
		ApprovedBy: rel.ApprovedBy,
	})
	done := s.now().UTC()
	if depErr != nil {
		failed, _, uerr := s.update(ctx, releaseID, func(r *Release) (bool, error) {
			if r.Status != StatusProdDeploying {
				return false, ErrInvalidState
			}
			r.Status = StatusProdFailed
			r.Error = sanitizeError(depErr)
			return true, nil
		})
		if uerr == nil {
			s.audit(ctx, actor, "release.prod_failed", failed, "prod deploy failed: "+failed.Error)
		}
		return failed, fmt.Errorf("prod deploy: %w", depErr)
	}
	deployed, _, err := s.update(ctx, releaseID, func(r *Release) (bool, error) {
		if r.Status != StatusProdDeploying {
			return false, ErrInvalidState
		}
		r.Status = StatusDeployed
		r.DeployedAt = &done
		return true, nil
	})
	if err != nil {
		return Release{}, err
	}
	s.audit(ctx, actor, "release.deployed", deployed, fmt.Sprintf("image=%s digest=%s", deployed.Image, deployed.Digest))
	return deployed, nil
}

// Reject refuses a production release awaiting approval.
func (s *Service) Reject(ctx context.Context, releaseID string, actor Actor, reason string) (Release, error) {
	if !actor.CanDecide() {
		return Release{}, ErrForbidden
	}
	now := s.now().UTC()
	rel, _, err := s.update(ctx, releaseID, func(r *Release) (bool, error) {
		if r.Status != StatusAwaitingApproval {
			return false, ErrInvalidState
		}
		r.Status = StatusRejected
		r.RejectedBy = actor.Who
		r.RejectedAt = &now
		r.RejectReason = sanitizeText(strings.TrimSpace(reason))
		return true, nil
	})
	if err != nil {
		return Release{}, err
	}
	s.audit(ctx, actor, "release.rejected", rel, "reason="+rel.RejectReason)
	return rel, nil
}

// Rollback asks the rollback hook to restore the previous version. It is
// allowed after approval has been granted (approved, prod_deploying, deployed
// or prod_failed).
func (s *Service) Rollback(ctx context.Context, releaseID string, actor Actor, target, reason string) (Release, error) {
	if !actor.CanRollback() {
		return Release{}, ErrForbidden
	}
	if s.opts.Rollbacker == nil {
		return Release{}, ErrNotConfigured
	}
	rel, err := s.Get(ctx, releaseID)
	if err != nil {
		return Release{}, err
	}
	if !rollbackable(rel.Status) {
		return Release{}, ErrInvalidState
	}
	payload := RollbackPayload{
		ReleaseID:     rel.ReleaseID,
		App:           rel.App,
		Version:       rel.Version,
		Env:           string(rel.Env),
		Image:         rel.Image,
		Digest:        rel.Digest,
		TargetVersion: truncate(strings.TrimSpace(target), 128),
		Reason:        sanitizeText(strings.TrimSpace(reason)),
		Actor:         actor.Who,
	}
	if err := s.opts.Rollbacker.Rollback(ctx, payload); err != nil {
		s.audit(ctx, actor, "release.rollback_failed", rel, "rollback hook failed: "+sanitizeError(err))
		return Release{}, fmt.Errorf("rollback: %w", err)
	}
	now := s.now().UTC()
	rolled, _, err := s.update(ctx, releaseID, func(r *Release) (bool, error) {
		if !rollbackable(r.Status) {
			return false, ErrInvalidState
		}
		r.Status = StatusRolledBack
		r.RolledBackBy = actor.Who
		r.RolledBackAt = &now
		r.RollbackTo = payload.TargetVersion
		r.RollbackNote = payload.Reason
		return true, nil
	})
	if err != nil {
		return Release{}, err
	}
	s.audit(ctx, actor, "release.rolled_back", rolled,
		fmt.Sprintf("target=%s reason=%s", rolled.RollbackTo, rolled.RollbackNote))
	return rolled, nil
}

// Get returns the release record by release id.
func (s *Service) Get(ctx context.Context, releaseID string) (Release, error) {
	app, version, err := s.locate(ctx, releaseID)
	if err != nil {
		return Release{}, err
	}
	return s.loadRecordName(ctx, recordName(app, version))
}

// ApprovalPayload returns the Dashboard/Leader approval card payload
// (org.agentteams.approval) for a production release awaiting approval.
func ApprovalPayload(rel Release) map[string]any {
	return map[string]any{
		"version":      1,
		"runtime":      "controller",
		"request_id":   rel.ReleaseID,
		"context_id":   "",
		"reply_format": "com.agentteams.answer",
		"task_id":      "",
		"status":       "pending",
		"kind":         "release_approval",
		"tool_name":    "release.prod",
		"parameters": map[string]any{
			"app":     rel.App,
			"version": rel.Version,
			"env":     string(rel.Env),
			"image":   rel.Image,
			"digest":  rel.Digest,
			"ref":     rel.Ref,
			"sha":     rel.SHA,
			"tag":     rel.Tag,
		},
		"severity":     "high",
		"risk_details": "Production release deployment requires human approval",
		"expires_at":   "",
	}
}

// VerifySignature checks the callback HMAC-SHA256 signature carried in
// X-AgentTeams-Signature or X-Hub-Signature-256 ("sha256=<hex>" or bare hex).
func VerifySignature(secret string, headers http.Header, body []byte) bool {
	if secret == "" || headers == nil {
		return false
	}
	sig := ""
	for key, values := range headers {
		switch strings.ToLower(key) {
		case "x-agentteams-signature", "x-hub-signature-256":
			if sig == "" && len(values) > 0 {
				sig = strings.TrimSpace(values[0])
			}
		}
	}
	if sig == "" {
		return false
	}
	sig = strings.ToLower(strings.TrimPrefix(sig, "sha256="))
	if sig == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal([]byte(sig), []byte(hex.EncodeToString(mac.Sum(nil))))
}

// SignPayload returns the "sha256=<hex>" value for a release webhook payload.
func SignPayload(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func rollbackable(status string) bool {
	switch status {
	case StatusApproved, StatusProdDeploying, StatusDeployed, StatusProdFailed:
		return true
	}
	return false
}

func (s *Service) update(ctx context.Context, releaseID string, mutate func(*Release) (bool, error)) (Release, bool, error) {
	app, version, err := s.locate(ctx, releaseID)
	if err != nil {
		return Release{}, false, err
	}
	name := recordName(app, version)
	var result Release
	changed := false
	raw, err := s.store.Update(ctx, name, func(current []byte) ([]byte, error) {
		var rel Release
		if err := json.Unmarshal(current, &rel); err != nil {
			return nil, fmt.Errorf("%w: corrupt release record", ErrInvalidState)
		}
		c, err := mutate(&rel)
		if err != nil {
			return nil, err
		}
		if !c {
			changed = false
			return current, nil
		}
		out, err := json.Marshal(rel)
		if err != nil {
			return nil, err
		}
		changed = true
		result = rel
		return out, nil
	})
	if err != nil {
		return Release{}, false, err
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return Release{}, false, err
	}
	return result, changed, nil
}

func (s *Service) locate(ctx context.Context, releaseID string) (app, version string, err error) {
	if !idRe.MatchString(releaseID) {
		return "", "", ErrInvalidInput
	}
	raw, err := s.store.Load(ctx, releaseIndexDir+"/"+releaseID+".json")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", "", ErrNotFound
		}
		return "", "", err
	}
	var idx indexDoc
	if err := json.Unmarshal(raw, &idx); err != nil {
		return "", "", fmt.Errorf("%w: corrupt release index", ErrInvalidState)
	}
	if !nameRe.MatchString(idx.App) || !nameRe.MatchString(idx.Version) {
		return "", "", fmt.Errorf("%w: corrupt release index", ErrInvalidState)
	}
	return idx.App, idx.Version, nil
}

func (s *Service) loadByID(ctx context.Context, releaseID string) (Release, bool, error) {
	rel, err := s.Get(ctx, releaseID)
	if errors.Is(err, ErrNotFound) {
		return Release{}, false, nil
	}
	if err != nil {
		return Release{}, false, err
	}
	return rel, true, nil
}

func (s *Service) loadRecordName(ctx context.Context, name string) (Release, error) {
	raw, err := s.store.Load(ctx, name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Release{}, ErrNotFound
		}
		return Release{}, err
	}
	var rel Release
	if err := json.Unmarshal(raw, &rel); err != nil {
		return Release{}, fmt.Errorf("%w: corrupt release record", ErrInvalidState)
	}
	return rel, nil
}

func (s *Service) createIndex(ctx context.Context, releaseID, app, version string) error {
	raw, err := json.Marshal(indexDoc{App: app, Version: version})
	if err != nil {
		return err
	}
	return s.store.Create(ctx, releaseIndexDir+"/"+releaseID+".json", raw)
}

func (s *Service) ensureIndex(ctx context.Context, releaseID, app, version string) {
	err := s.createIndex(ctx, releaseID, app, version)
	if err != nil && !errors.Is(err, oss.ErrPreconditionFailed) {
		// Best-effort: a missing index only affects idempotent repeats.
		_ = err
	}
}

func (s *Service) notifyApproval(ctx context.Context, rel Release) {
	if s.opts.Notifier == nil {
		return
	}
	s.opts.Notifier.ApprovalRequested(ctx, rel)
}

func (s *Service) audit(ctx context.Context, actor Actor, action string, rel Release, detail string) {
	if s.opts.Recorder == nil {
		return
	}
	who := actor.Who
	if who == "" {
		who = "controller"
	}
	ev := audit.Event{
		Who:        who,
		Role:       actor.Role,
		When:       s.now().UTC(),
		Target:     rel.App,
		Action:     action,
		Capability: "release",
		Detail:     truncate(fmt.Sprintf("release_id=%s version=%s env=%s status=%s %s", rel.ReleaseID, rel.Version, rel.Env, rel.Status, detail), maxNoteLen),
	}
	s.opts.Recorder.Record(ctx, ev)
}

func normalizeTrigger(req TriggerRequest) (TriggerRequest, error) {
	out := TriggerRequest{
		App:       strings.TrimSpace(req.App),
		Repo:      strings.TrimSpace(req.Repo),
		Ref:       strings.TrimSpace(req.Ref),
		SHA:       strings.TrimSpace(req.SHA),
		Tag:       strings.TrimSpace(req.Tag),
		Version:   strings.TrimSpace(req.Version),
		Env:       strings.ToLower(strings.TrimSpace(req.Env)),
		RequestID: strings.TrimSpace(req.RequestID),
	}
	if !nameRe.MatchString(out.App) || !nameRe.MatchString(out.Version) {
		return out, fmt.Errorf("%w: app and version must match %s", ErrInvalidInput, nameRe.String())
	}
	if out.Repo == "" || len(out.Repo) > 300 || strings.ContainsAny(out.Repo, " \t\r\n") {
		return out, fmt.Errorf("%w: repo is required", ErrInvalidInput)
	}
	if out.Ref != "" && !refRe.MatchString(out.Ref) {
		return out, fmt.Errorf("%w: invalid ref", ErrInvalidInput)
	}
	if out.Tag != "" && !refRe.MatchString(out.Tag) {
		return out, fmt.Errorf("%w: invalid tag", ErrInvalidInput)
	}
	if out.SHA != "" && !shaRe.MatchString(out.SHA) {
		return out, fmt.Errorf("%w: invalid sha", ErrInvalidInput)
	}
	if out.Env != string(EnvStaging) && out.Env != string(EnvProd) {
		return out, fmt.Errorf("%w: env must be staging or prod", ErrInvalidInput)
	}
	if out.RequestID != "" && !idRe.MatchString(out.RequestID) {
		return out, fmt.Errorf("%w: invalid request_id", ErrInvalidInput)
	}
	return out, nil
}

func sameTriggerContent(rel Release, norm TriggerRequest) bool {
	return rel.App == norm.App &&
		rel.Repo == norm.Repo &&
		rel.Ref == norm.Ref &&
		rel.SHA == norm.SHA &&
		rel.Tag == norm.Tag &&
		rel.Version == norm.Version &&
		string(rel.Env) == norm.Env
}

func recordName(app, version string) string { return app + "/" + version + ".json" }

func sanitizeText(v string) string {
	v = bearerRe.ReplaceAllString(v, "Bearer [redacted]")
	v = secretRe.ReplaceAllString(v, "$1=[redacted]")
	return truncate(strings.TrimSpace(v), maxErrorLen)
}

func sanitizeError(err error) string {
	if err == nil {
		return ""
	}
	return sanitizeText(err.Error())
}

func truncate(v string, max int) string {
	if max <= 0 || len(v) <= max {
		return v
	}
	return strings.ToValidUTF8(v[:max], "")
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
