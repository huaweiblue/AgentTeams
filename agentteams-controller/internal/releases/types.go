// Package releases implements the controller-side release ledger and the
// human approval gate for production deployments (stage 3 of the GitCode
// staged integration). Jenkins builds and pushes images; the controller
// records the release, verifies the callback, and only allows the production
// deploy hook to run after an eligible human approves the release.
package releases

import (
	"context"
	"errors"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/casstore"
)

// Environment of a release.
type Environment string

const (
	EnvStaging Environment = "staging"
	EnvProd    Environment = "prod"
)

// Release states.
const (
	StatusTriggered        = "triggered"
	StatusStaged           = "staged"
	StatusAwaitingApproval = "awaiting_approval"
	StatusApproved         = "approved"
	StatusProdDeploying    = "prod_deploying"
	StatusDeployed         = "deployed"
	StatusProdFailed       = "prod_failed"
	StatusRejected         = "rejected"
	StatusFailed           = "failed"
	StatusRolledBack       = "rolled_back"
)

// Sentinel errors. Handlers map these to HTTP status codes.
var (
	ErrInvalidInput     = errors.New("invalid release input")
	ErrForbidden        = errors.New("release action forbidden")
	ErrNotFound         = errors.New("release not found")
	ErrConflict         = errors.New("release conflict")
	ErrInvalidState     = errors.New("invalid release state")
	ErrInvalidSignature = errors.New("invalid release callback signature")
	ErrNotConfigured    = errors.New("release trigger is not configured")
)

// Release is the durable release record stored at
// releases/<app>/<version>.json (CAS guarded).
type Release struct {
	ReleaseID     string      `json:"release_id"`
	RequestID     string      `json:"request_id,omitempty"`
	App           string      `json:"app"`
	Repo          string      `json:"repo"`
	Ref           string      `json:"ref,omitempty"`
	SHA           string      `json:"sha,omitempty"`
	Tag           string      `json:"tag,omitempty"`
	Version       string      `json:"version"`
	Env           Environment `json:"env"`
	Status        string      `json:"status"`
	TriggeredBy   string      `json:"triggered_by"`
	TriggeredRole string      `json:"triggered_role,omitempty"`
	TriggeredAt   time.Time   `json:"triggered_at"`
	JenkinsJob    string      `json:"jenkins_job,omitempty"`
	CallbackURL   string      `json:"callback_url,omitempty"`
	Image         string      `json:"image,omitempty"`
	Digest        string      `json:"digest,omitempty"`
	LogsURL       string      `json:"logs_url,omitempty"`
	CallbackState string      `json:"callback_state,omitempty"`
	CallbackAt    *time.Time  `json:"callback_at,omitempty"`
	Error         string      `json:"error,omitempty"`
	StagedAt      *time.Time  `json:"staged_at,omitempty"`
	ApprovedBy    string      `json:"approved_by,omitempty"`
	ApprovedRole  string      `json:"approved_role,omitempty"`
	ApprovedAt    *time.Time  `json:"approved_at,omitempty"`
	ApprovalNote  string      `json:"approval_note,omitempty"`
	RejectedBy    string      `json:"rejected_by,omitempty"`
	RejectedAt    *time.Time  `json:"rejected_at,omitempty"`
	RejectReason  string      `json:"reject_reason,omitempty"`
	DeployedAt    *time.Time  `json:"deployed_at,omitempty"`
	RolledBackBy  string      `json:"rolled_back_by,omitempty"`
	RolledBackAt  *time.Time  `json:"rolled_back_at,omitempty"`
	RollbackTo    string      `json:"rollback_to,omitempty"`
	RollbackNote  string      `json:"rollback_note,omitempty"`
}

// TriggerRequest is the body of POST /api/v1/releases/trigger.
type TriggerRequest struct {
	App       string `json:"app"`
	Repo      string `json:"repo"`
	Ref       string `json:"ref"`
	SHA       string `json:"sha"`
	Tag       string `json:"tag"`
	Version   string `json:"version"`
	Env       string `json:"env"`
	RequestID string `json:"request_id,omitempty"`
}

// CallbackRequest is the body Jenkins posts to /api/v1/releases/callback.
type CallbackRequest struct {
	ReleaseID string `json:"release_id"`
	Status    string `json:"status"`
	Image     string `json:"image"`
	Digest    string `json:"digest"`
	LogsURL   string `json:"logs_url"`
	Message   string `json:"message,omitempty"`
}

// Callback statuses accepted from Jenkins.
const (
	CallbackSucceeded = "succeeded"
	CallbackFailed    = "failed"
)

// Actor identifies who performs a release action.
type Actor struct {
	Who        string
	Role       string
	HumanLevel int
}

// CanTrigger reports whether the actor may trigger a release. Triggering is
// an internal/administrator action; workers cannot start builds.
func (a Actor) CanTrigger() bool {
	return a.Role == "admin" || a.Role == "manager"
}

// CanDecide reports whether the actor may approve or reject a production
// release: administrators, managers, or humans with permission level >= 3.
func (a Actor) CanDecide() bool {
	if a.Role == "admin" || a.Role == "manager" {
		return true
	}
	return a.Role == "human" && a.HumanLevel >= 3
}

// CanRollback reports whether the actor may roll back a release: the same
// population that may approve production releases.
func (a Actor) CanRollback() bool { return a.CanDecide() }

// BuildParams is the Jenkins build payload. It intentionally carries no
// secrets: Jenkins credentials stay on the Jenkins side.
type BuildParams struct {
	ReleaseID   string `json:"release_id"`
	RequestID   string `json:"request_id,omitempty"`
	App         string `json:"app"`
	Repo        string `json:"repo"`
	Ref         string `json:"ref,omitempty"`
	SHA         string `json:"sha,omitempty"`
	Tag         string `json:"tag,omitempty"`
	Version     string `json:"version"`
	Env         string `json:"env"`
	ImageTag    string `json:"image_tag"`
	CallbackURL string `json:"callback_url,omitempty"`
}

// DeployPayload is sent to the production deploy hook after approval.
type DeployPayload struct {
	ReleaseID  string `json:"release_id"`
	App        string `json:"app"`
	Version    string `json:"version"`
	Env        string `json:"env"`
	Image      string `json:"image,omitempty"`
	Digest     string `json:"digest,omitempty"`
	ApprovedBy string `json:"approved_by"`
}

// RollbackPayload is sent to the rollback hook.
type RollbackPayload struct {
	ReleaseID     string `json:"release_id"`
	App           string `json:"app"`
	Version       string `json:"version"`
	Env           string `json:"env"`
	Image         string `json:"image,omitempty"`
	Digest        string `json:"digest,omitempty"`
	TargetVersion string `json:"target_version,omitempty"`
	Reason        string `json:"reason,omitempty"`
	Actor         string `json:"actor"`
}

// Builder triggers the Jenkins build for a release. The returned string is a
// job reference (job name or queue URL) recorded on the release.
type Builder interface {
	Trigger(ctx context.Context, params BuildParams) (string, error)
}

// Deployer performs the production deploy after human approval.
type Deployer interface {
	Deploy(ctx context.Context, payload DeployPayload) error
}

// Rollbacker restores the previously deployed version.
type Rollbacker interface {
	Rollback(ctx context.Context, payload RollbackPayload) error
}

// Notifier announces that a release is awaiting production approval. It is
// best-effort: notification failures never block the state machine.
type Notifier interface {
	ApprovalRequested(ctx context.Context, release Release)
}

// Recorder records audit events (compatible with audit.Client).
type Recorder interface {
	Record(ctx context.Context, ev audit.Event)
}

// Options configures the release Service.
type Options struct {
	Storage        casstore.Storage
	Prefix         string
	CallbackSecret string
	CallbackURL    string
	Builder        Builder
	Deployer       Deployer
	Rollbacker     Rollbacker
	Notifier       Notifier
	Recorder       Recorder
	Now            func() time.Time
}
