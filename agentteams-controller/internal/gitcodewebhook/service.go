package gitcodewebhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/casstore"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

const (
	defaultPrefix       = "control/gitcode-events"
	defaultMaxAttempts  = 3
	defaultBackoffBase  = 300 * time.Millisecond
	maxBackoff          = 5 * time.Second
	maxOrderingAttempts = 5
)

var supportedEvents = map[string]bool{
	"push":          true,
	"tag_push":      true,
	"tag":           true,
	"release":       true,
	"pull_request":  true,
	"merge_request": true,
	"issue":         true,
	"issue_comment": true,
	"note":          true,
}

var (
	deliveryIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	secretPattern     = regexp.MustCompile(`(?i)(bearer\s+[A-Za-z0-9._~+/=-]+|(?:access_token|token|secret|password)=[^&\s"']+)`)
)

// Dispatcher delivers a normalized event to a downstream consumer. Returning
// an error triggers the bounded retry / dead-letter path.
type Dispatcher interface {
	Dispatch(ctx context.Context, ev Event) error
}

// Options configures a Service.
type Options struct {
	Storage     casstore.Storage
	Prefix      string
	Secret      string
	Now         func() time.Time
	MaxAttempts int
	BackoffBase time.Duration
	Backoff     func(attempt int) time.Duration
	Sleep       func(ctx context.Context, d time.Duration) error
	Dispatcher  Dispatcher
	Audit       *audit.Client
}

// Service owns the webhook inbox, ordering state and dispatch loop.
type Service struct {
	store       *casstore.Store
	secret      []byte
	now         func() time.Time
	maxAttempts int
	backoff     func(attempt int) time.Duration
	sleep       func(ctx context.Context, d time.Duration) error
	dispatcher  Dispatcher
	audit       *audit.Client
}

// New constructs a Service. Storage and Secret are required (fail closed).
func New(opts Options) (*Service, error) {
	if opts.Storage == nil {
		return nil, errors.New("gitcodewebhook: storage is required")
	}
	if strings.TrimSpace(opts.Secret) == "" {
		return nil, errors.New("gitcodewebhook: webhook secret is required")
	}
	prefix := strings.TrimSpace(opts.Prefix)
	if prefix == "" {
		prefix = defaultPrefix
	}
	maxAttempts := opts.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = defaultMaxAttempts
	}
	now := opts.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	backoff := opts.Backoff
	if backoff == nil {
		base := opts.BackoffBase
		if base <= 0 {
			base = defaultBackoffBase
		}
		backoff = func(attempt int) time.Duration {
			if attempt < 1 {
				attempt = 1
			}
			d := base << (attempt - 1)
			if d > maxBackoff || d <= 0 {
				d = maxBackoff
			}
			return d
		}
	}
	sleep := opts.Sleep
	if sleep == nil {
		sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-t.C:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	dispatcher := opts.Dispatcher
	if dispatcher == nil {
		dispatcher = NoopDispatcher{}
	}
	return &Service{
		store:       casstore.New(opts.Storage, prefix),
		secret:      []byte(opts.Secret),
		now:         now,
		maxAttempts: maxAttempts,
		backoff:     backoff,
		sleep:       sleep,
		dispatcher:  dispatcher,
		audit:       opts.Audit,
	}, nil
}

// VerifySignature checks the HMAC-SHA256 signature of body against secret.
// Accepted headers: X-GitCode-Signature, X-GitCode-Signature-256 and
// X-Hub-Signature-256, with or without a "sha256=" prefix. Comparison is
// constant time; an empty secret or missing header fails closed.
func VerifySignature(secret []byte, headers map[string][]string, body []byte) bool {
	if len(secret) == 0 {
		return false
	}
	var candidates []string
	for _, name := range []string{"X-GitCode-Signature", "X-GitCode-Signature-256", "X-Hub-Signature-256"} {
		candidates = append(candidates, headerValues(headers, name)...)
	}
	if len(candidates) == 0 {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	want := hex.EncodeToString(mac.Sum(nil))
	for _, candidate := range candidates {
		sig := strings.TrimSpace(candidate)
		if strings.HasPrefix(strings.ToLower(sig), "sha256=") {
			sig = sig[len("sha256="):]
		}
		if hmac.Equal([]byte(want), []byte(strings.ToLower(sig))) {
			return true
		}
	}
	return false
}

func headerValues(headers map[string][]string, name string) []string {
	for key, values := range headers {
		if strings.EqualFold(key, name) {
			return values
		}
	}
	return nil
}

// Ingest verifies, deduplicates, orders and processes one delivery.
func (s *Service) Ingest(ctx context.Context, headers map[string][]string, body []byte) (Result, error) {
	if !VerifySignature(s.secret, headers, body) {
		return Result{}, ErrInvalidSignature
	}
	raw, err := decodePayload(body)
	if err != nil {
		return Result{}, ErrInvalidEvent
	}
	ev, err := buildEvent(s.now(), headers, raw, body)
	if err != nil {
		return Result{}, err
	}
	res := Result{Event: ev}
	ev.ReceivedAt = s.now().UTC()
	ev.Status = StatusProcessing
	data, err := json.Marshal(ev)
	if err != nil {
		return Result{}, fmt.Errorf("gitcodewebhook: encode event: %w", err)
	}
	if err := s.store.Create(ctx, s.recordKey(ev.DeliveryID), data); err != nil {
		if !errors.Is(err, oss.ErrPreconditionFailed) {
			return Result{}, err
		}
		existing, lerr := s.loadRecord(ctx, ev.DeliveryID)
		if lerr != nil {
			return Result{}, lerr
		}
		// An interrupted first attempt that never dispatched can be resumed
		// by the provider's retry; anything else is an idempotent duplicate.
		if !(existing.Status == StatusProcessing && existing.Attempts == 0) {
			res.Event = existing
			res.Duplicate = true
			res.Status = existing.Status
			return res, nil
		}
		ev = existing
	}
	s.auditEvent(ctx, ev, "gitcode.event.received", "")

	stale, err := s.checkOrder(ctx, ev)
	if err != nil {
		return Result{}, err
	}
	if stale {
		ev.Status = StatusStale
		ev.OutOfOrder = true
		if uerr := s.saveRecord(ctx, ev); uerr != nil {
			return Result{}, uerr
		}
		s.auditEvent(ctx, ev, "gitcode.event.stale", "")
		res.Event = ev
		res.Status = ev.Status
		return res, nil
	}
	s.dispatch(ctx, &ev)
	res.Event = ev
	res.Status = ev.Status
	return res, nil
}

// Get returns a stored event by delivery id.
func (s *Service) Get(ctx context.Context, deliveryID string) (Event, error) {
	return s.loadRecord(ctx, deliveryID)
}

// Replay re-dispatches a dead-lettered event. Ordering state is not modified,
// so replaying an old event can never overtake a newer one.
func (s *Service) Replay(ctx context.Context, deliveryID, actor string) (Event, error) {
	ev, err := s.loadRecord(ctx, deliveryID)
	if err != nil {
		return Event{}, err
	}
	if ev.Status != StatusDeadLettered {
		return Event{}, ErrNotDeadLettered
	}
	ev.Status = StatusProcessing
	ev.Attempts = 0
	ev.Error = ""
	ev.DeadLetterKey = ""
	ev.ProcessedAt = nil
	ev.ReplayedBy = strings.TrimSpace(actor)
	s.auditEvent(ctx, ev, "gitcode.event.replayed", ev.ReplayedBy)
	s.dispatch(ctx, &ev)
	return ev, nil
}

func (s *Service) dispatch(ctx context.Context, ev *Event) {
	var dispatchErr error
	if len(ev.Intents) > 0 {
		for attempt := 1; attempt <= s.maxAttempts; attempt++ {
			ev.Attempts = attempt
			dispatchErr = s.dispatcher.Dispatch(ctx, *ev)
			if dispatchErr == nil {
				ev.Error = ""
				break
			}
			ev.Error = sanitizeError(dispatchErr)
			if attempt >= s.maxAttempts {
				break
			}
			if d := s.backoff(attempt); d > 0 {
				if serr := s.sleep(ctx, d); serr != nil {
					dispatchErr = serr
					ev.Error = sanitizeError(serr)
					break
				}
			}
		}
	}
	if dispatchErr != nil {
		ev.Status = StatusDeadLettered
		ev.DeadLetterKey = s.deadLetterKey(ev.DeliveryID)
		if data, err := json.Marshal(*ev); err == nil {
			// Best effort: a dead letter that already exists is harmless.
			_ = s.store.Create(ctx, ev.DeadLetterKey, data)
		}
		s.auditEvent(ctx, *ev, "gitcode.event.deadlettered", ev.Error)
	} else {
		ev.Status = StatusProcessed
		t := s.now().UTC()
		ev.ProcessedAt = &t
		s.auditEvent(ctx, *ev, "gitcode.event.processed", strings.Join(ev.Intents, ","))
	}
	if err := s.saveRecord(ctx, *ev); err != nil {
		ev.Error = sanitizeError(err)
		ev.Status = StatusProcessing
	}
}

type orderState struct {
	Repo           string    `json:"repo"`
	Ref            string    `json:"ref"`
	LastTimestamp  time.Time `json:"last_timestamp"`
	LastDeliveryID string    `json:"last_delivery_id"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// checkOrder records the event in the per-repo/ref ordering state. An event
// older than the last recorded timestamp is stale and must not update state.
func (s *Service) checkOrder(ctx context.Context, ev Event) (bool, error) {
	if ev.Repo == "" {
		return false, nil
	}
	key := s.stateKey(ev.Repo, ev.Ref)
	for attempt := 0; attempt < maxOrderingAttempts; attempt++ {
		current, err := s.store.Load(ctx, key)
		if errors.Is(err, os.ErrNotExist) {
			fresh := orderState{
				Repo:           ev.Repo,
				Ref:            ev.Ref,
				LastTimestamp:  ev.Timestamp,
				LastDeliveryID: ev.DeliveryID,
				UpdatedAt:      s.now().UTC(),
			}
			data, merr := json.Marshal(fresh)
			if merr != nil {
				return false, merr
			}
			if cerr := s.store.Create(ctx, key, data); cerr != nil {
				if errors.Is(cerr, oss.ErrPreconditionFailed) {
					continue
				}
				return false, cerr
			}
			return false, nil
		}
		if err != nil {
			return false, err
		}
		var state orderState
		if jerr := json.Unmarshal(current, &state); jerr != nil {
			return false, fmt.Errorf("gitcodewebhook: decode ordering state: %w", jerr)
		}
		if !state.LastTimestamp.IsZero() && ev.Timestamp.Before(state.LastTimestamp) {
			return true, nil
		}
		if state.LastDeliveryID == ev.DeliveryID {
			return false, nil
		}
		next := orderState{
			Repo:           ev.Repo,
			Ref:            ev.Ref,
			LastTimestamp:  ev.Timestamp,
			LastDeliveryID: ev.DeliveryID,
			UpdatedAt:      s.now().UTC(),
		}
		data, merr := json.Marshal(next)
		if merr != nil {
			return false, merr
		}
		if serr := s.store.Save(ctx, key, data, current); serr != nil {
			if errors.Is(serr, oss.ErrPreconditionFailed) {
				continue
			}
			return false, serr
		}
		return false, nil
	}
	return false, oss.ErrPreconditionFailed
}

func (s *Service) recordKey(id string) string     { return "events/" + id + ".json" }
func (s *Service) deadLetterKey(id string) string { return "deadletter/" + id + ".json" }
func (s *Service) stateKey(repo, ref string) string {
	sum := sha256.Sum256([]byte(repo + "\x00" + ref))
	return "state/" + hex.EncodeToString(sum[:]) + ".json"
}

func (s *Service) loadRecord(ctx context.Context, id string) (Event, error) {
	data, err := s.store.Load(ctx, s.recordKey(id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Event{}, ErrNotFound
		}
		return Event{}, err
	}
	var ev Event
	if err := json.Unmarshal(data, &ev); err != nil {
		return Event{}, fmt.Errorf("gitcodewebhook: decode event: %w", err)
	}
	return ev, nil
}

func (s *Service) saveRecord(ctx context.Context, ev Event) error {
	data, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = s.store.Update(ctx, s.recordKey(ev.DeliveryID), func([]byte) ([]byte, error) {
		return data, nil
	})
	return err
}

func (s *Service) auditEvent(ctx context.Context, ev Event, action, detail string) {
	if s.audit == nil {
		return
	}
	s.audit.Record(ctx, audit.Event{
		Who:    "gitcode",
		Role:   "system",
		Target: ev.Repo,
		Action: action,
		Detail: detail,
	})
}

func sanitizeError(err error) string {
	msg := secretPattern.ReplaceAllString(err.Error(), "[redacted]")
	if len(msg) > 300 {
		msg = msg[:300]
	}
	return msg
}

func decodePayload(body []byte) (map[string]any, error) {
	if len(body) == 0 || len(body) > 2<<20 {
		return nil, ErrInvalidEvent
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return nil, ErrInvalidEvent
	}
	return raw, nil
}

func buildEvent(now time.Time, headers map[string][]string, raw map[string]any, body []byte) (Event, error) {
	evType := normalizeEvent(firstHeader(headers, "X-GitCode-Event"))
	if evType == "" {
		evType = normalizeEvent(firstField(raw, "event", "object_kind"))
	}
	if evType == "" && firstField(raw, "ref") != "" {
		evType = "push"
	}
	if evType == "" || !supportedEvents[evType] {
		return Event{}, ErrInvalidEvent
	}
	repo := repoFromPayload(raw)
	if repo == "" {
		return Event{}, ErrInvalidEvent
	}
	action := strings.ToLower(strings.TrimSpace(firstField(raw, "action")))
	ts := timestampFromPayload(raw)
	if ts.IsZero() {
		ts = now.UTC()
	}
	deliveryRaw := firstHeader(headers, "X-GitCode-Delivery")
	if deliveryRaw == "" {
		deliveryRaw = firstHeader(headers, "X-Delivery")
	}
	if deliveryRaw == "" {
		deliveryRaw = firstHeader(headers, "X-Hub-Delivery")
	}
	return Event{
		DeliveryID: sanitizeDeliveryID(deliveryRaw, body),
		Event:      evType,
		Action:     action,
		Repo:       repo,
		Ref:        refFromPayload(raw),
		Sha:        shaFromPayload(raw),
		Timestamp:  ts,
		Intents:    intentsFor(evType, action, raw),
	}, nil
}

func normalizeEvent(raw string) string {
	e := strings.ToLower(strings.TrimSpace(raw))
	e = strings.ReplaceAll(e, " ", "_")
	e = strings.ReplaceAll(e, "-", "_")
	e = strings.TrimSuffix(e, "_hook")
	e = strings.TrimSuffix(e, "_event")
	return e
}

func sanitizeDeliveryID(raw string, body []byte) string {
	raw = strings.TrimSpace(raw)
	if deliveryIDPattern.MatchString(raw) {
		return raw
	}
	sum := sha256.Sum256(body)
	return "sha256-" + hex.EncodeToString(sum[:])
}

func intentsFor(evType, action string, raw map[string]any) []string {
	var intents []string
	add := func(intent string) {
		for _, existing := range intents {
			if existing == intent {
				return
			}
		}
		intents = append(intents, intent)
	}
	switch evType {
	case "push":
		add(IntentCodeSync)
	case "tag_push", "tag", "release":
		add(IntentRelease)
	case "pull_request", "merge_request":
		merged := false
		if pr := asMap(raw["pull_request"]); pr != nil {
			merged, _ = pr["merged"].(bool)
		}
		if mr := asMap(raw["merge_request"]); mr != nil {
			if m, ok := mr["merged"].(bool); ok {
				merged = m
			}
		}
		switch action {
		case "merged", "merge":
			merged = true
		}
		if merged {
			add(IntentCodeSync)
		} else if action == "opened" || action == "opened_pr" || action == "reopened" || action == "open" {
			add(IntentPendingReminder)
		} else if action == "synchronize" || action == "synchronized" || action == "updated" || action == "edited" {
			add(IntentCodeSync)
		}
	case "issue":
		if action == "opened" || action == "reopened" || action == "open" {
			add(IntentPendingReminder)
		}
	}
	return intents
}

func repoFromPayload(raw map[string]any) string {
	repo := asMap(raw["repository"])
	project := asMap(raw["project"])
	return firstNonEmpty(
		strField(repo, "full_name"),
		strField(repo, "path_with_namespace"),
		strField(repo, "name"),
		strField(project, "full_name"),
		strField(project, "path_with_namespace"),
		strField(project, "name"),
		strField(raw, "repo"),
	)
}

func refFromPayload(raw map[string]any) string {
	pr := asMap(raw["pull_request"])
	mr := asMap(raw["merge_request"])
	return firstNonEmpty(
		strField(raw, "ref"),
		strField(asMap(pr["head"]), "ref"),
		strField(mr, "source_branch"),
		strField(mr, "head"),
	)
}

func shaFromPayload(raw map[string]any) string {
	pr := asMap(raw["pull_request"])
	mr := asMap(raw["merge_request"])
	return firstNonEmpty(
		strField(raw, "after"),
		strField(raw, "sha"),
		strField(asMap(raw["head_commit"]), "id"),
		strField(asMap(pr["head"]), "sha"),
		strField(mr, "sha"),
	)
}

func timestampFromPayload(raw map[string]any) time.Time {
	pr := asMap(raw["pull_request"])
	issue := asMap(raw["issue"])
	release := asMap(raw["release"])
	candidates := []string{
		strField(raw, "timestamp"),
		strField(raw, "created_at"),
		strField(raw, "updated_at"),
		strField(asMap(raw["head_commit"]), "timestamp"),
		strField(pr, "updated_at"),
		strField(pr, "created_at"),
		strField(issue, "updated_at"),
		strField(issue, "created_at"),
		strField(release, "created_at"),
	}
	if commits, ok := raw["commits"].([]any); ok && len(commits) > 0 {
		last := asMap(commits[len(commits)-1])
		candidates = append(candidates, strField(last, "timestamp"), strField(last, "committed_at"))
	}
	for _, candidate := range candidates {
		if t := parseTime(candidate); !t.IsZero() {
			return t
		}
	}
	return time.Time{}
}

func parseTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05Z0700",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func firstHeader(headers map[string][]string, name string) string {
	for key, values := range headers {
		if strings.EqualFold(key, name) {
			for _, value := range values {
				if strings.TrimSpace(value) != "" {
					return strings.TrimSpace(value)
				}
			}
		}
	}
	return ""
}

func asMap(value any) map[string]any {
	m, _ := value.(map[string]any)
	return m
}

func strField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return strings.TrimSpace(s)
}

func firstField(raw map[string]any, keys ...string) string {
	for _, key := range keys {
		if v := strField(raw, key); v != "" {
			return v
		}
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
