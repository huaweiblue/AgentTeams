// Package gitcodewebhook ingests GitCode webhook deliveries into a durable,
// ordered inbox and dispatches normalized intents to downstream consumers.
//
// Trust model: the webhook endpoint is unauthenticated at the transport layer
// and authenticates each delivery with an HMAC-SHA256 signature over the raw
// body (X-GitCode-Signature or X-Hub-Signature-256). Deliveries are recorded in
// a CAS-guarded object-store ledger keyed by delivery id, deduplicated, ordered
// per repository/ref, retried a bounded number of times and dead-lettered with
// a manual replay entry point.
package gitcodewebhook

import (
	"errors"
	"time"
)

// Event status values stored in the ledger.
const (
	StatusProcessing   = "processing"
	StatusProcessed    = "processed"
	StatusStale        = "stale"
	StatusDeadLettered = "deadlettered"
)

// Normalized intents consumed by downstream components.
const (
	IntentCodeSync        = "code_sync"
	IntentPendingReminder = "pending_reminder"
	IntentRelease         = "release"
)

// Sentinel errors mapped by the HTTP layer.
var (
	ErrInvalidSignature = errors.New("gitcodewebhook: invalid or missing signature")
	ErrInvalidEvent     = errors.New("gitcodewebhook: unsupported or malformed event")
	ErrNotFound         = errors.New("gitcodewebhook: event not found")
	ErrNotDeadLettered  = errors.New("gitcodewebhook: event is not dead-lettered")
)

// Event is the durable ledger record for one webhook delivery. It never
// contains credentials or the raw request body.
type Event struct {
	DeliveryID    string     `json:"delivery_id"`
	Event         string     `json:"event"`
	Action        string     `json:"action,omitempty"`
	Repo          string     `json:"repo,omitempty"`
	Ref           string     `json:"ref,omitempty"`
	Sha           string     `json:"sha,omitempty"`
	Timestamp     time.Time  `json:"timestamp"`
	Intents       []string   `json:"intents,omitempty"`
	Status        string     `json:"status"`
	Attempts      int        `json:"attempts"`
	OutOfOrder    bool       `json:"out_of_order,omitempty"`
	DeadLetterKey string     `json:"dead_letter_key,omitempty"`
	Error         string     `json:"error,omitempty"`
	ReceivedAt    time.Time  `json:"received_at"`
	ProcessedAt   *time.Time `json:"processed_at,omitempty"`
	ReplayedBy    string     `json:"replayed_by,omitempty"`
}

// Result is returned by Ingest. Duplicate is true when the delivery id was
// already recorded (the stored record is returned unchanged).
type Result struct {
	Event     Event  `json:"event"`
	Duplicate bool   `json:"duplicate"`
	Status    string `json:"status"`
}
