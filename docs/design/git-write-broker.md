# Git Write Broker (GitCode)

Status: design + implementation (PR series for task `exec-64422ff453f7ed87e4b02774bc8fefb4`).

The Git write broker is the controller-side gate that lets a worker ask for a
Git write instead of receiving a write-capable credential. Requests are
durable, allowlisted records; a human approves each request; the controller
alone talks to the GitCode OpenAPI with a server-side credential.

## Why

Workers (and the agents they run) need to create branches, push file changes
and open draft pull requests in ways that are auditable and reversible. Handing
out a personal access token with write scope would let a compromised or noisy
worker push to any branch, merge, or exfiltrate credentials. The broker keeps
the token in the controller, bounds what can be written (repository allowlist,
branch prefix, draft-only PRs), requires an explicit human decision, and
records every state change with idempotency so retries cannot double-write.

## Trust boundary

- Controller: owns allowlist, GitCode token (from a managed MCP connection or
  the controller environment), approval gate, and all outbound API calls.
- Worker: authenticated with its existing ServiceAccount token; may create and
  read its own requests; cannot approve them.
- Human reviewer: Admin (controller/API admin) or a Level-1/Level-2 human for
  the request's team. The requester and the requesting worker can never approve
  their own request even if they hold an approving role.
- GitCode: only receives allowlisted operations. Credentials never appear in a
  request record, response, log line, or audit detail.

## Allowlisted operations

| Broker tool | GitCode API | Required arguments |
|---|---|---|
| `create_branch` | `POST /repos/{owner}/{repo}/branches` (`refs`, `branch_name`) | `description` (optional) |
| `create_or_update_file` | `GET`/`POST`/`PUT /repos/{owner}/{repo}/contents/{path}` | `path`, `content`, `message` |
| `create_pull_request` | `POST /repos/{owner}/{repo}/pulls` | `title`, `body` (optional) |
| `update_pull_request` | `PATCH /repos/{owner}/{repo}/pulls/{number}` | `number`, `title`/`body`/`draft` |
| `add_issue_comment` | `POST /repos/{owner}/{repo}/issues/{number}/comments` | `number`, `body` |

Broker-controlled invariants:

- `repo` must be in `AGENTTEAMS_GIT_WRITE_REPOS`; an empty allowlist denies
  every repository (fail closed).
- `head` must start with `AGENTTEAMS_GIT_WRITE_HEAD_PREFIX` (default
  `at-squad/`) and must differ from `base`. Protected refs (`main`, `master`,
  `develop`) are rejected as `head`; using a protected ref as `base` is fine.
- Pull requests are always created or updated as drafts. A request may clear
  the draft flag only through `update_pull_request`; the create path ignores
  any client-provided draft value and forces `draft: true`.
- No merge, branch delete, repository create/fork, force-push, protection
  update, release endpoint, or arbitrary URL is exposed.
- Arguments are canonicalized per tool; unknown keys and credential-shaped
  keys (`token`, `secret`, `password`, `authorization`, `header`, `cookie`,
  `credential`, `apikey`, `api_key`, `private_key`) are rejected before any
  record is written.
- Content is stored as plain canonical JSON in the ledger and base64-encoded
  only when sent to GitCode. Request size is bounded (1 MiB body, 256 KiB
  arguments by default).

## Lifecycle

```
pending --approve--> approved --claim--> processing --success--> executed
   |                     |                    |
   |--reject--> rejected |--expire(TTL)--> expired  |--failure--> failed
   |--expire(TTL)--> expired                          (retry up to MaxAttempts)
```

- `pending` requests expire after `AGENTTEAMS_GIT_WRITE_TTL` (default 10m).
  `approve`/`execute` on an expired request marks it `expired` and refuses.
- `approved` requests execute immediately on approval (in the same call) when
  an executor is configured.
- `Execute` claims a request by CAS-writing `processing` and increments
  `attempts`; concurrent execution returns `409` (or `ErrInProgress`). A
  `processing` record older than `AGENTTEAMS_GIT_WRITE_STALE_AFTER` (default
  2m) may be reclaimed by a retry.
- A failed execution stores a redacted error and returns to `failed`; retrying
  is allowed until `attempts >= MaxAttempts` (default 3), after which
  `execute` returns `ErrAttemptsExhausted`.
- `executed` is terminal and idempotent: later `execute` calls return the
  stored result without contacting GitCode again.

### Idempotency key

```
request_id = sha256(task_id | repo | head | base | tool | arguments_digest | attempt)
```

`attempt` is fixed to `"1"` so the same tuple always maps to the same record.
Re-submitting identical inputs returns the existing record (`created: false`)
even if it is already approved, executed or failed. This makes worker retries
and transport replays safe.

### Ledger and concurrency

Records are JSON documents under `git-write/<request_id>.json` in object
storage. Creation uses `If-None-Match:*` and every mutation uses `If-Match`
with the content ETag (MD5) through `internal/casstore`, which retries lost
races up to five times. Backends without strict conditional writes fail closed
with `oss.ErrConditionalUnsupported`; the HTTP surface answers `503` if the
configured object storage cannot provide the strict API.

## HTTP surface

All routes require authentication (`Authorization: Bearer <token>`). The
handler applies the role policy itself; no generic authorizer resource kind is
involved.

| Method + path | Caller | Behaviour |
|---|---|---|
| `POST /api/v1/git-write/requests` | worker, team leader, admin/manager, L1/L2 human | Create or return the existing request. Workers may only request for themselves; L3 humans are read-only. |
| `GET /api/v1/git-write/requests/{id}` | admin/manager, team members, requester worker | Read one request and its result. Cross-team reads return `403`. |
| `POST /api/v1/git-write/requests/{id}/approve` | admin or L1/L2 human | Approve and (when configured) execute. Self-approval is `403`. |
| `POST /api/v1/git-write/requests/{id}/reject` | admin or L1/L2 human | Reject with an optional reason. |
| `POST /api/v1/git-write/requests/{id}/execute` | team members, requester worker, admin/manager, L1/L2 human | Retry execution of an approved/failed request; idempotent after success. |
| `POST /mcp/git-write` | same as create | MCP JSON-RPC (`initialize`, `notifications/initialized`, `tools/list`, `tools/call`) over HTTP. `tools/call` only creates a request; it never executes before approval. |

Example:

```bash
curl -X POST "$CONTROLLER/api/v1/git-write/requests" \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"task_id":"exec-...","repo":"huaweiblue/AgentTeams","base":"main",
       "head":"at-squad/20261229-1600-feat-x","tool":"create_pull_request",
       "arguments":{"title":"feat: x"}}'
```

## Credential resolution

`GitCodeClient` resolves the API base URL and token per request time; nothing
is stored in the ledger. Order:

1. `AGENTTEAMS_GITCODE_TOKEN` (and `AGENTTEAMS_GITCODE_API_BASE`, default
   `https://api.gitcode.com/api/v5`).
2. The controller's managed MCP record written by secure input for provider
   `gitcode`: `mcp-servers/gitcode-<team>.json` or `mcp-servers/gitcode.json`
   (override with `AGENTTEAMS_GITCODE_MCP_CONNECTION`). The token is read from
   `connection.auth.secret`; the same record exposes read-only GitCode tools
   to workers without giving them the write path.

A missing credential fails the execution attempt (`failed`) without
contacting GitCode. Executor errors are redacted (`Bearer ...`,
`token=...`, `secret=...`, `password=...`) and truncated before persistence.

## Audit

Every transition appends a best-effort event through the controller audit
client (`internal/audit`):

- `git.write.requested`
- `git.write.approved` / `git.write.rejected`
- `git.write.executing` (attempt number)
- `git.write.executed`
- `git.write.failed` (redacted error summary)

Events carry the request id, tool, repo, refs, actor and (for success) no
credential material. The durable ledger is the source of truth; audit is the
secondary record for operators.

## Tests

```bash
cd agentteams-controller
go test ./internal/gitwrite ./internal/casstore
go test -run TestGitWrite ./internal/server
```

- `internal/gitwrite/service_test.go`: policy validation, idempotent create,
  forced draft, self/role approval boundaries, approve→execute once, rejected
  and unapproved requests never execute, retry bounds, expiry, stale processing
  takeover, no credential leakage in stored errors.
- `internal/server/gitwrite_handler_test.go`: end-to-end create/approve/execute
  over HTTP with worker/human callers, cross-team isolation, policy/validation
  failures, reject flow, MCP initialize/tools-list/tools-call, authentication.

## Out of scope (follow-up PRs)

- GitCode webhook receiver (signature verification, event dedupe, delivery
  ledger, PR/comment synchronization).
- Release orchestration (Jenkins trigger/callback, environment gates,
  release records and rollback runbook).
- S3 read/write debug skill and dashboard changes (shipped separately).
