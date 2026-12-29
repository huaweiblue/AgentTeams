// Package gitwrite implements the GitCode write broker: a server-side gate
// that only executes allowlisted repository writes after an explicit human
// approval. Every request is a durable, CAS-guarded record; GitCode
// credentials never leave the controller and are never stored in a request.
package gitwrite

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
)

// Tool is an allowlisted write capability. Merge, delete, protected-branch
// writes, repository creation and fork creation are intentionally absent.
type Tool string

const (
	ToolCreateBranch       Tool = "create_branch"
	ToolCreateOrUpdateFile Tool = "create_or_update_file"
	ToolCreatePullRequest  Tool = "create_pull_request"
	ToolUpdatePullRequest  Tool = "update_pull_request"
	ToolAddIssueComment    Tool = "add_issue_comment"
)

// Request lifecycle states.
const (
	StatusPending    = "pending"
	StatusApproved   = "approved"
	StatusProcessing = "processing"
	StatusExecuted   = "executed"
	StatusFailed     = "failed"
	StatusRejected   = "rejected"
	StatusExpired    = "expired"
)

// Request is the durable ledger record for one proposed write.
type Request struct {
	ID              string          `json:"id"`
	TaskID          string          `json:"task_id"`
	Worker          string          `json:"worker"`
	Team            string          `json:"team,omitempty"`
	Repo            string          `json:"repo"`
	Base            string          `json:"base"`
	Head            string          `json:"head"`
	Tool            Tool            `json:"tool"`
	Arguments       json.RawMessage `json:"arguments"`
	ArgumentsDigest string          `json:"arguments_digest"`
	Requester       string          `json:"requester"`
	RequesterRole   string          `json:"requester_role"`
	Status          string          `json:"status"`
	ApprovalID      string          `json:"approval_id,omitempty"`
	DecisionBy      string          `json:"decision_by,omitempty"`
	DecisionAt      string          `json:"decision_at,omitempty"`
	DecisionReason  string          `json:"decision_reason,omitempty"`
	ExpiresAt       string          `json:"expires_at"`
	Result          json.RawMessage `json:"result,omitempty"`
	Error           string          `json:"error,omitempty"`
	Attempts        int             `json:"attempts"`
	Revision        int             `json:"revision"`
	CreatedAt       string          `json:"created_at"`
	UpdatedAt       string          `json:"updated_at"`
}

// Actor is the authenticated identity performing an action on a request.
type Actor struct {
	Who          string
	Role         string
	MatrixUserID string
	Team         string
	HumanLevel   int
}

// canApprove enforces the human-approval gate: only Admin (controller/API
// admin) or a Level-1/Level-2 human may approve, and never a worker, manager
// or team leader.
func (a Actor) CanApprove() bool {
	switch a.Role {
	case "admin":
		return true
	case "human":
		return a.HumanLevel == 1 || a.HumanLevel == 2
	default:
		return false
	}
}

// Executor performs the approved external write once. It receives a copy of
// the request; it must never persist credentials.
type Executor interface {
	Execute(ctx context.Context, req *Request) (json.RawMessage, error)
}

// Recorder receives audit events. audit.Client satisfies it; audits are
// best-effort and never carry credential material.
type Recorder interface {
	Record(ctx context.Context, ev audit.Event)
}

// CreateInput is one brokered write request.
type CreateInput struct {
	TaskID        string
	Worker        string
	Team          string
	Repo          string
	Base          string
	Head          string
	Tool          Tool
	Arguments     json.RawMessage
	Requester     string
	RequesterRole string
}

// CreateResult is the idempotent outcome of Create.
type CreateResult struct {
	Request *Request
	Created bool
}

// requestID derives the deterministic idempotency key:
// sha256(task_id|repo|head|base|tool|arguments_digest|attempt).
// The attempt component is fixed to "1": the same (task, repo, refs, tool,
// arguments) tuple always maps to the same ledger record so a retried call
// returns the existing request instead of creating a second write.
func requestID(taskID, repo, base, head string, tool Tool, argumentsDigest string) string {
	h := sha256.New()
	for _, part := range []string{taskID, repo, head, base, string(tool), argumentsDigest, "1"} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func digestArguments(canonical json.RawMessage) string {
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}

// nowString renders a UTC timestamp with second precision (lead UUIDs and
// audit ordering rely on a stable, sortable representation).
func nowString(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

func nowStringPtr(t time.Time) *string {
	s := nowString(t)
	return &s
}
