package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/casstore"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gitwrite"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

const (
	gitWriteRequestBodyLimit = 1 << 20 // 1 MiB
	gitWriteLedgerPrefix     = "git-write/"
	gitCodeDefaultAPIBase    = "https://api.gitcode.com/api/v5"
)

type gitWriteHandler struct {
	service *gitwrite.Service
	mux     *http.ServeMux
}

type gitWriteAuditRecorder struct {
	client *audit.Client
}

func (r gitWriteAuditRecorder) Record(ctx context.Context, ev audit.Event) {
	if r.client != nil {
		r.client.Record(ctx, ev)
	}
}

// newGitWriteHandler builds the broker HTTP surface from controller deps.
// When durable conditional storage is unavailable the surface still answers
// with 503 instead of silently degrading to a non-atomic ledger.
func newGitWriteHandler(deps ServerDeps, auditClient *audit.Client) http.Handler {
	storage, ok := deps.OSS.(casstore.Storage)
	if !ok || deps.OSS == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httputil.WriteError(w, http.StatusServiceUnavailable, "git write broker requires conditional object storage")
		})
	}
	client := &gitwrite.GitCodeClient{
		HTTP:    &http.Client{Timeout: 30 * time.Second},
		Resolve: gitCodeTokenResolver(deps),
	}
	service := gitwrite.New(gitwrite.Options{
		Store:    casstore.New(storage, gitWriteLedgerPrefix),
		Policy:   gitWritePolicyFromEnv(),
		Executor: client,
		Recorder: gitWriteAuditRecorder{client: auditClient},
	})
	return newGitWriteHandlerWithService(service)
}

func newGitWriteHandlerWithService(service *gitwrite.Service) http.Handler {
	h := &gitWriteHandler{service: service, mux: http.NewServeMux()}
	h.mux.HandleFunc("POST /api/v1/git-write/requests", h.create)
	h.mux.HandleFunc("GET /api/v1/git-write/requests/{id}", h.get)
	h.mux.HandleFunc("POST /api/v1/git-write/requests/{id}/approve", h.decide(true))
	h.mux.HandleFunc("POST /api/v1/git-write/requests/{id}/reject", h.decide(false))
	h.mux.HandleFunc("POST /api/v1/git-write/requests/{id}/execute", h.execute)
	h.mux.HandleFunc("POST /mcp/git-write", h.mcp)
	return h
}

func (h *gitWriteHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

func gitWritePolicyFromEnv() gitwrite.Policy {
	policy := gitwrite.Policy{
		AllowedRepos: gitWriteEnvList("AGENTTEAMS_GIT_WRITE_REPOS"),
		HeadPrefix:   strings.TrimSpace(os.Getenv("AGENTTEAMS_GIT_WRITE_HEAD_PREFIX")),
		TTL:          gitWriteEnvDuration("AGENTTEAMS_GIT_WRITE_TTL"),
		StaleAfter:   gitWriteEnvDuration("AGENTTEAMS_GIT_WRITE_STALE_AFTER"),
	}
	if raw := strings.TrimSpace(os.Getenv("AGENTTEAMS_GIT_WRITE_MAX_ATTEMPTS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			policy.MaxAttempts = n
		}
	}
	if raw := strings.TrimSpace(os.Getenv("AGENTTEAMS_GIT_WRITE_MAX_ARGUMENT_BYTES")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			policy.MaxArgumentBytes = n
		}
	}
	return policy
}

func gitWriteEnvList(name string) []string {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return nil
	}
	var out []string
	for _, item := range strings.Split(raw, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

func gitWriteEnvDuration(name string) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	return 0
}

func gitCodeTokenResolver(deps ServerDeps) gitwrite.TokenResolver {
	return func(ctx context.Context, team string) (string, string, error) {
		base := strings.TrimSpace(os.Getenv("AGENTTEAMS_GITCODE_API_BASE"))
		if base == "" {
			base = gitCodeDefaultAPIBase
		} else {
			base = strings.TrimRight(base, "/")
		}
		if token := strings.TrimSpace(os.Getenv("AGENTTEAMS_GITCODE_TOKEN")); token != "" {
			return token, base, nil
		}
		if deps.OSS == nil {
			return "", "", errors.New("GitCode credential source is not configured")
		}
		var names []string
		if override := strings.TrimSpace(os.Getenv("AGENTTEAMS_GITCODE_MCP_CONNECTION")); override != "" {
			names = append(names, override)
		}
		if team != "" {
			names = append(names, "gitcode-"+team)
		}
		names = append(names, "gitcode")
		for _, name := range names {
			data, err := deps.OSS.GetObject(ctx, mcpRegistryPrefix+name+".json")
			if err != nil {
				continue
			}
			var record struct {
				Connection struct {
					Auth struct {
						Secret string `json:"secret"`
					} `json:"auth"`
				} `json:"connection"`
			}
			if json.Unmarshal(data, &record) != nil {
				continue
			}
			if token := strings.TrimSpace(record.Connection.Auth.Secret); token != "" {
				return token, base, nil
			}
		}
		return "", "", fmt.Errorf("GitCode credential is not configured for team %q; run agt secure-input for provider gitcode", team)
	}
}

func gitWriteActor(caller *auth.CallerIdentity) gitwrite.Actor {
	return gitwrite.Actor{
		Who:          caller.Username,
		Role:         caller.Role,
		MatrixUserID: caller.MatrixUserID,
		Team:         caller.Team,
		HumanLevel:   caller.HumanPermissionLevel,
	}
}

// callerCanRead reports whether the caller may read this request's status.
func callerCanReadRequest(caller *auth.CallerIdentity, req *gitwrite.Request) bool {
	switch caller.Role {
	case auth.RoleAdmin, auth.RoleManager:
		return true
	case auth.RoleHuman:
		if caller.HumanPermissionLevel == 3 {
			for _, worker := range caller.AccessibleWorkers {
				if worker == req.Worker {
					return true
				}
			}
			return false
		}
		for _, team := range caller.Teams {
			if team != "" && team == req.Team {
				return true
			}
		}
		return caller.TeamMatches(req.Team)
	default:
		if req.Team != "" && caller.Team != "" && caller.Team != req.Team {
			return false
		}
		if caller.Role == auth.RoleTeamLeader {
			return true
		}
		return caller.Username == req.Worker || caller.WorkerName == req.Worker
	}
}

func callerCanApproveRequest(caller *auth.CallerIdentity, req *gitwrite.Request) bool {
	a := gitWriteActor(caller)
	if !a.CanApprove() {
		return false
	}
	if caller.Role == auth.RoleHuman && caller.HumanPermissionLevel == 2 {
		for _, team := range caller.Teams {
			if team != "" && team == req.Team {
				return true
			}
		}
		return req.Team == "" && caller.TeamMatches("")
	}
	return true
}

func gitWriteErrorStatus(err error) int {
	switch {
	case errors.Is(err, gitwrite.ErrInvalid):
		return http.StatusBadRequest
	case errors.Is(err, gitwrite.ErrRepoNotAllowed), errors.Is(err, gitwrite.ErrForbidden), errors.Is(err, gitwrite.ErrSelfApproval):
		return http.StatusForbidden
	case errors.Is(err, gitwrite.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, gitwrite.ErrExpired):
		return http.StatusGone
	case errors.Is(err, gitwrite.ErrState), errors.Is(err, gitwrite.ErrInProgress), errors.Is(err, gitwrite.ErrNotApproved), errors.Is(err, gitwrite.ErrAttemptsExhausted):
		return http.StatusConflict
	default:
		return http.StatusInternalServerError
	}
}

func writeGitWriteError(w http.ResponseWriter, err error) {
	status := gitWriteErrorStatus(err)
	message := err.Error()
	if status == http.StatusInternalServerError {
		message = "git write broker failed"
	}
	httputil.WriteError(w, status, message)
}

func (h *gitWriteHandler) caller(w http.ResponseWriter, r *http.Request) (*auth.CallerIdentity, bool) {
	caller := auth.CallerFromContext(r.Context())
	if caller == nil {
		httputil.WriteError(w, http.StatusUnauthorized, "authentication required")
		return nil, false
	}
	return caller, true
}

type gitWriteCreateBody struct {
	TaskID    string          `json:"task_id"`
	Worker    string          `json:"worker"`
	Team      string          `json:"team"`
	Repo      string          `json:"repo"`
	Base      string          `json:"base"`
	Head      string          `json:"head"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
}

func (h *gitWriteHandler) create(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.caller(w, r)
	if !ok {
		return
	}
	var body gitWriteCreateBody
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, gitWriteRequestBodyLimit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid git write request body")
		return
	}
	input, err := gitWriteCreateInput(caller, body, body.Arguments)
	if err != nil {
		writeGitWriteError(w, err)
		return
	}
	req, created, err := h.service.Create(r.Context(), input)
	if err != nil {
		writeGitWriteError(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	httputil.WriteJSON(w, status, map[string]any{"request": req, "created": created})
}

func gitWriteCreateInput(caller *auth.CallerIdentity, body gitWriteCreateBody, rawArguments json.RawMessage) (gitwrite.CreateInput, error) {
	input := gitwrite.CreateInput{
		TaskID:    body.TaskID,
		Worker:    body.Worker,
		Team:      body.Team,
		Repo:      body.Repo,
		Base:      body.Base,
		Head:      body.Head,
		Tool:      gitwrite.Tool(body.Tool),
		Arguments: rawArguments,
	}
	switch caller.Role {
	case auth.RoleWorker:
		worker := caller.WorkerName
		if worker == "" {
			worker = caller.Username
		}
		if body.Worker != "" && body.Worker != worker {
			return input, fmt.Errorf("%w: workers may only request writes for themselves", gitwrite.ErrForbidden)
		}
		input.Worker = worker
		input.Team = caller.Team
		input.Requester = caller.MatrixUserID
		if input.Requester == "" {
			input.Requester = caller.Username
		}
		input.RequesterRole = auth.RoleWorker
	case auth.RoleTeamLeader:
		input.Team = caller.Team
		input.Requester = caller.Username
		input.RequesterRole = auth.RoleTeamLeader
		if strings.TrimSpace(input.Worker) == "" {
			return input, fmt.Errorf("%w: worker is required", gitwrite.ErrInvalid)
		}
	case auth.RoleHuman:
		if caller.HumanPermissionLevel == 3 {
			return input, fmt.Errorf("%w: worker-scoped humans are read-only", gitwrite.ErrForbidden)
		}
		input.Requester = caller.MatrixUserID
		if input.Requester == "" {
			input.Requester = caller.Username
		}
		input.RequesterRole = auth.RoleHuman
		if input.Team == "" && caller.Team != "" {
			input.Team = caller.Team
		}
		if caller.HumanPermissionLevel == 2 && !caller.TeamMatches(input.Team) {
			return input, fmt.Errorf("%w: team-scoped human outside the request team", gitwrite.ErrForbidden)
		}
	case auth.RoleAdmin, auth.RoleManager:
		input.Requester = caller.Username
		input.RequesterRole = caller.Role
	default:
		return input, fmt.Errorf("%w: unsupported caller role", gitwrite.ErrForbidden)
	}
	if strings.TrimSpace(input.Team) == "" && caller.Team != "" {
		input.Team = caller.Team
	}
	return input, nil
}

func (h *gitWriteHandler) get(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.caller(w, r)
	if !ok {
		return
	}
	req, err := h.service.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeGitWriteError(w, err)
		return
	}
	if !callerCanReadRequest(caller, req) {
		httputil.WriteError(w, http.StatusForbidden, "caller cannot read this git write request")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"request": req})
}

type gitWriteDecisionBody struct {
	Reason string `json:"reason"`
}

func (h *gitWriteHandler) decide(approve bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		caller, ok := h.caller(w, r)
		if !ok {
			return
		}
		var body gitWriteDecisionBody
		if r.Body != nil {
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, gitWriteRequestBodyLimit))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&body); err != nil && !errors.Is(err, io.EOF) {
				httputil.WriteError(w, http.StatusBadRequest, "invalid decision body")
				return
			}
		}
		req, err := h.service.Get(r.Context(), r.PathValue("id"))
		if err != nil {
			writeGitWriteError(w, err)
			return
		}
		if !callerCanApproveRequest(caller, req) {
			httputil.WriteError(w, http.StatusForbidden, "approval requires an admin or team-scoped human reviewer")
			return
		}
		updated, err := h.service.Decide(r.Context(), req.ID, approve, gitWriteActor(caller), body.Reason)
		if err != nil {
			writeGitWriteError(w, err)
			return
		}
		httputil.WriteJSON(w, http.StatusOK, map[string]any{"request": updated})
	}
}

func (h *gitWriteHandler) execute(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.caller(w, r)
	if !ok {
		return
	}
	if caller.Role == auth.RoleHuman && caller.HumanPermissionLevel == 3 {
		httputil.WriteError(w, http.StatusForbidden, "worker-scoped humans are read-only")
		return
	}
	req, err := h.service.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeGitWriteError(w, err)
		return
	}
	if !callerCanReadRequest(caller, req) {
		httputil.WriteError(w, http.StatusForbidden, "caller cannot execute this git write request")
		return
	}
	updated, err := h.service.Execute(r.Context(), req.ID, gitWriteActor(caller))
	if err != nil {
		writeGitWriteError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"request": updated})
}

// --- MCP (JSON-RPC 2.0 over HTTP) surface ---------------------------------

var gitWriteMCPTools = []map[string]any{
	{
		"name":        "gitcode_create_branch",
		"description": "Request creation of a working branch from a base ref (requires human approval).",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"task_id":     map[string]any{"type": "string"},
				"repo":        map[string]any{"type": "string", "description": "owner/name"},
				"base":        map[string]any{"type": "string"},
				"head":        map[string]any{"type": "string", "description": "must use the configured head prefix"},
				"description": map[string]any{"type": "string"},
			},
			"required": []string{"task_id", "repo", "base", "head"},
		},
	},
	{
		"name":        "gitcode_create_or_update_file",
		"description": "Request one file create/update on a working branch (requires human approval).",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"task_id": map[string]any{"type": "string"},
				"repo":    map[string]any{"type": "string"},
				"base":    map[string]any{"type": "string"},
				"head":    map[string]any{"type": "string"},
				"path":    map[string]any{"type": "string"},
				"content": map[string]any{"type": "string"},
				"message": map[string]any{"type": "string"},
			},
			"required": []string{"task_id", "repo", "base", "head", "path", "content", "message"},
		},
	},
	{
		"name":        "gitcode_create_pull_request",
		"description": "Request a draft pull request from a working branch into a base ref (requires human approval).",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"task_id": map[string]any{"type": "string"},
				"repo":    map[string]any{"type": "string"},
				"base":    map[string]any{"type": "string"},
				"head":    map[string]any{"type": "string"},
				"title":   map[string]any{"type": "string"},
				"body":    map[string]any{"type": "string"},
			},
			"required": []string{"task_id", "repo", "base", "head", "title"},
		},
	},
	{
		"name":        "gitcode_update_pull_request",
		"description": "Request a draft pull request metadata update (title/body/clear draft; requires human approval).",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"task_id": map[string]any{"type": "string"},
				"repo":    map[string]any{"type": "string"},
				"base":    map[string]any{"type": "string"},
				"head":    map[string]any{"type": "string"},
				"number":  map[string]any{"type": "integer"},
				"title":   map[string]any{"type": "string"},
				"body":    map[string]any{"type": "string"},
				"draft":   map[string]any{"type": "boolean"},
			},
			"required": []string{"task_id", "repo", "base", "head", "number"},
		},
	},
	{
		"name":        "gitcode_add_issue_comment",
		"description": "Request an issue/PR comment (requires human approval).",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"task_id": map[string]any{"type": "string"},
				"repo":    map[string]any{"type": "string"},
				"base":    map[string]any{"type": "string"},
				"head":    map[string]any{"type": "string"},
				"number":  map[string]any{"type": "integer"},
				"body":    map[string]any{"type": "string"},
			},
			"required": []string{"task_id", "repo", "base", "head", "number", "body"},
		},
	},
}

var gitWriteMCPToolMap = map[string]struct {
	tool  gitwrite.Tool
	allow []string
}{
	"gitcode_create_branch":         {tool: gitwrite.ToolCreateBranch, allow: []string{"description"}},
	"gitcode_create_or_update_file": {tool: gitwrite.ToolCreateOrUpdateFile, allow: []string{"path", "content", "message"}},
	"gitcode_create_pull_request":   {tool: gitwrite.ToolCreatePullRequest, allow: []string{"title", "body", "draft"}},
	"gitcode_update_pull_request":   {tool: gitwrite.ToolUpdatePullRequest, allow: []string{"number", "title", "body", "draft"}},
	"gitcode_add_issue_comment":     {tool: gitwrite.ToolAddIssueComment, allow: []string{"number", "body"}},
}

type gitWriteJSONRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

func writeGitWriteJSONRPC(w http.ResponseWriter, r *http.Request, id json.RawMessage, result any) {
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func writeGitWriteJSONRPCError(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": code, "message": message},
	})
}

func (h *gitWriteHandler) mcp(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.caller(w, r)
	if !ok {
		return
	}
	var rpc gitWriteJSONRPCRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, gitWriteRequestBodyLimit))
	if err := dec.Decode(&rpc); err != nil {
		writeGitWriteJSONRPCError(w, json.RawMessage("null"), -32700, "invalid JSON-RPC body")
		return
	}
	switch rpc.Method {
	case "initialize":
		res := map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "agentteams-git-write", "version": "1.0.0"},
		}
		writeGitWriteJSONRPC(w, r, rpc.ID, res)
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "tools/list":
		writeGitWriteJSONRPC(w, r, rpc.ID, map[string]any{"tools": gitWriteMCPTools})
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(rpc.Params, &params); err != nil {
			writeGitWriteJSONRPCError(w, rpc.ID, -32602, "invalid tools/call params")
			return
		}
		spec, found := gitWriteMCPToolMap[params.Name]
		if !found {
			writeGitWriteJSONRPCError(w, rpc.ID, -32602, "unknown tool: "+params.Name)
			return
		}
		var args map[string]json.RawMessage
		if err := json.Unmarshal(params.Arguments, &args); err != nil || args == nil {
			writeGitWriteJSONRPCError(w, rpc.ID, -32602, "tool arguments must be a JSON object")
			return
		}
		body := gitWriteCreateBody{Tool: string(spec.tool)}
		jsonString := func(key string) string {
			var out string
			if raw, found := args[key]; found {
				_ = json.Unmarshal(raw, &out)
			}
			return out
		}
		body.TaskID = jsonString("task_id")
		body.Repo = jsonString("repo")
		body.Base = jsonString("base")
		body.Head = jsonString("head")
		body.Worker = jsonString("worker")
		body.Team = jsonString("team")
		toolArgs := map[string]json.RawMessage{}
		for _, key := range spec.allow {
			if raw, found := args[key]; found {
				toolArgs[key] = raw
			}
		}
		rawArgs, err := json.Marshal(toolArgs)
		if err != nil {
			writeGitWriteJSONRPCError(w, rpc.ID, -32602, "invalid tool arguments")
			return
		}
		input, err := gitWriteCreateInput(caller, body, rawArgs)
		if err != nil {
			writeGitWriteJSONRPCError(w, rpc.ID, -32602, err.Error())
			return
		}
		req, created, err := h.service.Create(r.Context(), input)
		if err != nil {
			writeGitWriteJSONRPC(w, r, rpc.ID, map[string]any{
				"content": []map[string]any{{"type": "text", "text": err.Error()}},
				"isError": true,
			})
			return
		}
		payload, _ := json.Marshal(map[string]any{
			"request_id":        req.ID,
			"status":            req.Status,
			"created":           created,
			"approval_required": req.Status == gitwrite.StatusPending,
			"expires_at":        req.ExpiresAt,
			"repo":              req.Repo,
			"head":              req.Head,
			"base":              req.Base,
			"tool":              req.Tool,
		})
		writeGitWriteJSONRPC(w, r, rpc.ID, map[string]any{
			"content": []map[string]any{{"type": "text", "text": string(payload)}},
			"isError": false,
		})
	default:
		writeGitWriteJSONRPCError(w, rpc.ID, -32601, "method not found: "+rpc.Method)
	}
}
