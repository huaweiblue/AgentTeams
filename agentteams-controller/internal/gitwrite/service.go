package gitwrite

import (
	"context"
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

// Options configures a Service.
type Options struct {
	Store    *casstore.Store
	Policy   Policy
	Executor Executor
	Recorder Recorder
	Now      func() time.Time
}

// Service owns the git write ledger state machine.
type Service struct {
	store    *casstore.Store
	policy   Policy
	executor Executor
	recorder Recorder
	now      func() time.Time
}

// New creates a broker Service.
func New(opts Options) *Service {
	s := &Service{
		store:    opts.Store,
		policy:   opts.Policy.normalized(),
		executor: opts.Executor,
		recorder: opts.Recorder,
		now:      opts.Now,
	}
	if s.now == nil {
		s.now = time.Now
	}
	return s
}

// Policy returns the effective (normalized) policy.
func (s *Service) Policy() Policy { return s.policy }

func (s *Service) key(id string) string { return id + ".json" }

func (s *Service) audit(ctx context.Context, action string, actor Actor, req *Request, extra string) {
	if s.recorder == nil || req == nil {
		return
	}
	who, role := actor.Who, actor.Role
	if who == "" {
		who, role = req.Requester, req.RequesterRole
	}
	detail := fmt.Sprintf("request_id=%s tool=%s repo=%s head=%s base=%s", req.ID, req.Tool, req.Repo, req.Head, req.Base)
	if extra != "" {
		detail += " " + extra
	}
	s.recorder.Record(ctx, audit.Event{
		Who:        who,
		Role:       role,
		When:       s.now().UTC(),
		Target:     req.Repo,
		TargetTeam: req.Team,
		Action:     action,
		Detail:     truncate(detail, 500),
	})
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= 3 {
		return s[:max]
	}
	return s[:max-3] + "..."
}

var (
	bearerPattern     = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/=-]+`)
	tokenParamPattern = regexp.MustCompile(`(?i)(access_token|token|secret|password)=([^&\s"']+)`)
)

// redactError removes credential-shaped fragments from executor errors before
// they are persisted in the ledger or audit trail.
func redactError(message string) string {
	message = bearerPattern.ReplaceAllString(message, "Bearer [redacted]")
	return tokenParamPattern.ReplaceAllString(message, "$1=[redacted]")
}

// Create validates and records a new write request. Identical inputs return
// the existing record without creating a second write (idempotent).
func (s *Service) Create(ctx context.Context, in CreateInput) (*Request, bool, error) {
	repo := strings.TrimSpace(in.Repo)
	if !validRepo(repo) {
		return nil, false, fmt.Errorf("%w: repo must be owner/name", ErrInvalid)
	}
	if !s.policy.repoAllowed(repo) {
		return nil, false, fmt.Errorf("%w", ErrRepoNotAllowed)
	}
	if !taskIDPattern.MatchString(in.TaskID) {
		return nil, false, fmt.Errorf("%w: task_id is required", ErrInvalid)
	}
	if strings.TrimSpace(in.Worker) == "" {
		return nil, false, fmt.Errorf("%w: worker is required", ErrInvalid)
	}
	base := strings.TrimSpace(in.Base)
	head := strings.TrimSpace(in.Head)
	if err := validateRefs(s.policy, base, head); err != nil {
		return nil, false, err
	}
	args, err := canonicalArguments(in.Tool, in.Arguments, s.policy.MaxArgumentBytes)
	if err != nil {
		return nil, false, err
	}
	digest := digestArguments(args)
	id := requestID(in.TaskID, repo, base, head, in.Tool, digest)
	now := s.now().UTC()
	requesterRole := in.RequesterRole
	if requesterRole == "" {
		requesterRole = "worker"
	}
	requester := in.Requester
	if requester == "" {
		requester = in.Worker
	}
	req := &Request{
		ID:              id,
		TaskID:          in.TaskID,
		Worker:          in.Worker,
		Team:            in.Team,
		Repo:            repo,
		Base:            base,
		Head:            head,
		Tool:            in.Tool,
		Arguments:       args,
		ArgumentsDigest: digest,
		Requester:       requester,
		RequesterRole:   requesterRole,
		Status:          StatusPending,
		ExpiresAt:       nowString(now.Add(s.policy.TTL)),
		Revision:        1,
		CreatedAt:       nowString(now),
		UpdatedAt:       nowString(now),
	}
	data, err := json.Marshal(req)
	if err != nil {
		return nil, false, err
	}
	if err := s.store.Create(ctx, s.key(id), data); err != nil {
		if !errors.Is(err, oss.ErrPreconditionFailed) {
			return nil, false, err
		}
		existing, getErr := s.Get(ctx, id)
		if getErr != nil {
			return nil, false, getErr
		}
		return existing, false, nil
	}
	s.audit(ctx, "git.write.requested", Actor{}, req, "")
	return req, true, nil
}

// Get loads a request by id.
func (s *Service) Get(ctx context.Context, id string) (*Request, error) {
	if id == "" || len(id) > 128 {
		return nil, ErrNotFound
	}
	data, err := s.store.Load(ctx, s.key(id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var req Request
	if err := json.Unmarshal(data, &req); err != nil {
		return nil, fmt.Errorf("corrupt git write request: %w", err)
	}
	return &req, nil
}

func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

func (s *Service) expired(req *Request) bool {
	exp := parseTime(req.ExpiresAt)
	return !exp.IsZero() && s.now().UTC().After(exp)
}

func (s *Service) stale(req *Request) bool {
	updated := parseTime(req.UpdatedAt)
	return updated.IsZero() || s.now().UTC().Sub(updated) >= s.policy.StaleAfter
}

func sameIdentity(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	return a != "" && b != "" && strings.EqualFold(a, b)
}

// Decide approves or rejects a pending request. Only an Admin or a Level-1/2
// human may decide; the requester (and the requesting worker) cannot approve
// their own request. Approval immediately triggers execution when an executor
// is configured.
func (s *Service) Decide(ctx context.Context, id string, approve bool, actor Actor, reason string) (*Request, error) {
	if !actor.CanApprove() {
		return nil, fmt.Errorf("%w: approval requires a human reviewer", ErrForbidden)
	}
	req, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if req.Status == StatusPending && s.expired(req) {
		if _, err := s.update(ctx, id, func(cur *Request) error {
			if cur.Status != StatusPending {
				return nil
			}
			cur.Status = StatusExpired
			cur.UpdatedAt = nowString(s.now())
			return nil
		}); err != nil {
			return nil, err
		}
		return nil, ErrExpired
	}
	if req.Status != StatusPending {
		return nil, fmt.Errorf("%w: request is %s", ErrState, req.Status)
	}
	if sameIdentity(actor.MatrixUserID, req.Requester) || sameIdentity(actor.Who, req.Requester) || sameIdentity(actor.Who, req.Worker) {
		return nil, ErrSelfApproval
	}
	updated, err := s.update(ctx, id, func(cur *Request) error {
		if cur.Status == StatusPending && s.expired(cur) {
			cur.Status = StatusExpired
			cur.UpdatedAt = nowString(s.now())
			return ErrExpired
		}
		if cur.Status != StatusPending {
			return fmt.Errorf("%w: request is %s", ErrState, cur.Status)
		}
		if sameIdentity(actor.MatrixUserID, cur.Requester) || sameIdentity(actor.Who, cur.Requester) || sameIdentity(actor.Who, cur.Worker) {
			return ErrSelfApproval
		}
		now := s.now()
		cur.ApprovalID = cur.ID
		cur.DecisionBy = actorWho(actor)
		cur.DecisionAt = nowString(now)
		cur.DecisionReason = truncate(strings.TrimSpace(reason), 500)
		cur.UpdatedAt = nowString(now)
		if approve {
			cur.Status = StatusApproved
		} else {
			cur.Status = StatusRejected
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if approve {
		s.audit(ctx, "git.write.approved", actor, updated, fmt.Sprintf("approval_id=%s", updated.ID))
		if s.executor != nil {
			executed, execErr := s.Execute(ctx, id, actor)
			if execErr == nil && executed != nil {
				return executed, nil
			}
			// Execution state errors (e.g. a concurrent execute won the
			// claim) leave the approval in place; return the latest record.
			if latest, getErr := s.Get(ctx, id); getErr == nil {
				return latest, nil
			}
		}
		return updated, nil
	}
	s.audit(ctx, "git.write.rejected", actor, updated, fmt.Sprintf("approval_id=%s", updated.ID))
	return updated, nil
}

func actorWho(actor Actor) string {
	if actor.MatrixUserID != "" {
		return actor.MatrixUserID
	}
	return actor.Who
}

// Execute performs the approved write exactly once per claimed attempt. A
// repeated call after success returns the stored result without calling the
// external API again.
func (s *Service) Execute(ctx context.Context, id string, actor Actor) (*Request, error) {
	if s.executor == nil {
		return nil, ErrNotConfigured
	}
	req, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	switch req.Status {
	case StatusExecuted:
		return req, nil
	case StatusPending:
		if s.expired(req) {
			_, _ = s.expire(ctx, id)
			return nil, ErrExpired
		}
		return nil, ErrNotApproved
	case StatusRejected, StatusExpired:
		return nil, fmt.Errorf("%w: request is %s", ErrState, req.Status)
	case StatusApproved:
		// claimable
	case StatusFailed:
		if req.Attempts >= s.policy.MaxAttempts {
			return nil, ErrAttemptsExhausted
		}
	case StatusProcessing:
		if !s.stale(req) {
			return nil, ErrInProgress
		}
	default:
		return nil, fmt.Errorf("%w: request is %s", ErrState, req.Status)
	}
	claimed, err := s.update(ctx, id, func(cur *Request) error {
		switch cur.Status {
		case StatusApproved:
		case StatusFailed:
			if cur.Attempts >= s.policy.MaxAttempts {
				return ErrAttemptsExhausted
			}
		case StatusProcessing:
			if !s.stale(cur) {
				return ErrInProgress
			}
		case StatusExecuted:
			return ErrState // concurrent finisher; caller reloads below
		default:
			return fmt.Errorf("%w: request is %s", ErrState, cur.Status)
		}
		cur.Status = StatusProcessing
		cur.Attempts++
		cur.Error = ""
		cur.UpdatedAt = nowString(s.now())
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrState) {
			if latest, getErr := s.Get(ctx, id); getErr == nil && latest.Status == StatusExecuted {
				return latest, nil
			}
		}
		return nil, err
	}
	s.audit(ctx, "git.write.executing", actor, claimed, fmt.Sprintf("attempt=%d", claimed.Attempts))
	result, execErr := s.executor.Execute(ctx, claimed)
	if execErr == nil {
		if len(result) == 0 || !json.Valid(result) {
			execErr = errors.New("executor returned an invalid result")
		}
	}
	if execErr == nil {
		done, finishErr := s.update(ctx, id, func(cur *Request) error {
			cur.Status = StatusExecuted
			cur.Result = result
			cur.Error = ""
			cur.UpdatedAt = nowString(s.now())
			return nil
		})
		if finishErr != nil {
			if latest, getErr := s.Get(ctx, id); getErr == nil && latest.Status == StatusExecuted {
				return latest, nil
			}
			return nil, finishErr
		}
		s.audit(ctx, "git.write.executed", actor, done, "")
		return done, nil
	}
	failed, failErr := s.update(ctx, id, func(cur *Request) error {
		cur.Status = StatusFailed
		cur.Error = truncate(redactError(execErr.Error()), 1000)
		cur.UpdatedAt = nowString(s.now())
		return nil
	})
	if failErr != nil {
		return nil, failErr
	}
	s.audit(ctx, "git.write.failed", actor, failed, truncate(redactError(execErr.Error()), 200))
	return failed, nil
}

func (s *Service) expire(ctx context.Context, id string) (*Request, error) {
	return s.update(ctx, id, func(cur *Request) error {
		if cur.Status == StatusPending {
			cur.Status = StatusExpired
			cur.UpdatedAt = nowString(s.now())
		}
		return nil
	})
}

func (s *Service) update(ctx context.Context, id string, change func(*Request) error) (*Request, error) {
	var result *Request
	_, err := s.store.Update(ctx, s.key(id), func(current []byte) ([]byte, error) {
		var cur Request
		if err := json.Unmarshal(current, &cur); err != nil {
			return nil, fmt.Errorf("corrupt git write request: %w", err)
		}
		if err := change(&cur); err != nil {
			return nil, err
		}
		cur.Revision++
		out, err := json.Marshal(&cur)
		if err != nil {
			return nil, err
		}
		result = &cur
		return out, nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
