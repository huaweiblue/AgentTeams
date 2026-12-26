# MCP tool-level authorization per agent (enforced at the MCP server)

Status: proposed. Scope: authorization first; human approval verification at the server is a follow-up (section 7).

## 1. What exists today (verified in the cluster)

Eleven MCP servers are reachable through Higress 2.2.8 (mcp-server plugin 2.0.3). Every route has a
key-auth rule with an allow list, so **route-level authorization already exists**:

| Route (`/mcp-servers/<name>`) | Allowed consumers |
|---|---|
| `mcp-ops-ro` | `manager`, `worker-ops-lead`, `worker-ops-engineer`, `worker-ops-verify`, `worker-at-devops` |
| `mcp-ops-merge` | `worker-ops-lead` |
| `mcp-ops-pr`, `mcp-ops-wiki` | `worker-ops-engineer` |
| `mcp-ops-jenkins` | `worker-ops-verify` |
| `mcp-at`, `mcp-at-apply`, `mcp-at-jenkins`, `mcp-at-merge` | `worker-at-devops` |
| `mcp-super-k8s` | `worker-super-ops` |
| `mcp-ssh-broker` | disabled |

Two facts follow from the gateway code and the server code:

- key-auth deletes any client-supplied `X-Mse-Consumer` header and, after a successful
  authentication, adds `X-Mse-Consumer: <consumer name>`
  (`plugins/wasm-cpp/extensions/key_auth/plugin.cc:332-350` in Higress). Consumer names are
  `manager` and `worker-<worker name>` (`agentteams-controller/internal/service/provisioner.go:836-870`).
- The MCP server ignores the identity. `agentteams-ops/mcp/server.py:3773-3776` only compares the
  `Authorization` header with one shared upstream token that the gateway sets for every caller.
- On MCP routes the identity does not reach the server today. The mcp-server plugin builds its own
  request to the backend and plugin 2.0.3 forwards only trace headers and `mcp-param-*`
  (`plugins/wasm-go/pkg/mcp/server/proxy_tool.go:103`, `captureForwardHeaders`). Section 6.1 records
  the pilot result and the fix.

## 2. The problem

- Authorization stops at the route. Tools inside one server cannot be separated, so the only way to
  restrict an agent is to deploy another server. That is why there are eleven of them.
- The server cannot tell callers apart, so it cannot deny one tool to one agent.
- Approval runs in the Worker runtime; the server does not check it. A caller that skips the
  runtime can call an approval-gated tool.

## 3. Goals and non-goals

Goals:

1. Each agent gets a per-server, per-tool allow/deny policy declared in the AgentTeams CRDs.
2. The controller keeps the policy in sync without manual steps.
3. The MCP server enforces the policy itself, using the identity the gateway already provides.
4. Rollout is observe-first: audit mode logs every decision before enforce mode blocks anything.

Non-goals for this change:

- Verifying approval results at the server (section 7).
- Merging the eleven servers. This becomes possible once tool-level authorization is enforced; it is
  a separate change.
- Argument-level constraints. The policy matches tool names only.

## 4. Policy model

`spec.mcpServers[i].authz` on Worker and Manager:

```yaml
mcpServers:
  - name: ops
    url: http://higress-gateway.ingress-higress.svc.cluster.local:80/mcp-servers/mcp-ops-ro/mcp
    authz:
      allow: ["*"]                       # omitted or ["*"] means every tool
      deny: ["jenkins_*", "merge_*"]     # deny always wins
```

Rules:

| Case | Result |
|---|---|
| `authz` omitted, or `allow` omitted or `["*"]` | every tool allowed unless denied |
| explicit `allow` list | only matching tools allowed |
| tool matches `deny` | denied, whatever `allow` says |
| caller is not in the policy file | `MCP_AUTHZ_UNKNOWN` setting (default `allow` during rollout) |

Patterns are tool names with a trailing `*` wildcard (`jenkins_*`). `*` is valid only as a whole
pattern. The API server rejects empty strings, malformed patterns, and duplicates.

Initial policies keep today's behaviour: every agent that can reach a server may call all of its
tools (`allow: ["*"]`). Tightening is a later per-agent change.

## 5. How the policy reaches the server

1. **Controller sync.** A loop in the controller lists Workers and Managers, groups their
   `mcpServers` entries by service, and writes one Secret per service:
   `mcp-authz-<service>` in the target namespace, key `policy.json`. The loop runs once at
   startup and then every `AGENTTEAMS_MCP_AUTHZ_INTERVAL_SECONDS` (default 60, minimum 5);
   a failed sync is logged and retried on the next run.
2. **Service name.** Taken from the URL: the path segment after `/mcp-servers/`, otherwise the first
   DNS label of the host. `mcp-ops-ro` for the URL above.
3. **Targets.** `controller.mcpAuthz.targets` in the Helm chart maps service to namespace
   (`mcp-ops-ro=ops-mcp`); the chart passes it as `AGENTTEAMS_MCP_AUTHZ_TARGETS` and
   `controller.mcpAuthz.intervalSeconds` as `AGENTTEAMS_MCP_AUTHZ_INTERVAL_SECONDS`. An empty
   list disables the sync. Services without a target are skipped and logged.
4. **RBAC.** The chart renders a Role and RoleBinding in each target namespace. The controller gets
   `create` on secrets and `get/update/patch/delete` on the `mcp-authz-*` names only. No cluster-wide
   secret write permission is added.
5. **Mount.** Each MCP server Deployment mounts its Secret at a configured path.

`policy.json`:

```json
{
  "version": 1,
  "service": "mcp-ops-ro",
  "generatedAt": "2026-12-26T03:00:00Z",
  "agents": [
    {"name": "ops-lead", "kind": "Worker", "consumer": "worker-ops-lead", "allow": ["*"]},
    {"name": "manager", "kind": "Manager", "consumer": "manager", "allow": ["k8s_*", "wiki_*"]}
  ]
}
```

The file contains consumer names only, never credentials. The controller applies these rules
when building it:

- Every configured target gets a Secret, even when no agent lists the service (`agents: []`).
- An entry without `authz`, or with an empty `allow`, becomes `allow: ["*"]`; `deny` is omitted
  when empty.
- Several entries of the same agent for the same service are merged (patterns unioned).
- Agents are sorted by kind then name, so the output is deterministic. The consumer is
  `manager`, or `worker-<worker name>` where the worker name is `spec.workerName` when set and
  `metadata.name` otherwise (the name the gateway sees, section 1).
- The Secret is rewritten only when its agents change, so `generatedAt` is the time of the last
  change rather than of the latest sync.

## 6. Enforcement in the MCP server

The ops MCP server (`agentteams-ops/mcp/server.py`) is deployed as one file through the ConfigMap
`ops-mcp-src`, so the check lives in a clearly delimited block inside `server.py` rather than in a
separate module. Every instance of that server gets it from the same file. The block is stdlib-only:

- `AuthzEnforcer` loads `policy.json` and reloads it when the file's modification time changes. A
  failed reload keeps the last good policy, so a broken update cannot widen access.
- `authz_decide(policy, consumer, tool)` applies the rules of section 4 and returns the decision with
  the matched rule.
- The caller identity is the `X-Mse-Consumer` header, read in `do_POST` and passed to
  `handle_rpc(msg, consumer)`. The existing upstream-token check stays, so a request must both come
  through the gateway and carry a gateway-asserted identity.
- Settings: `MCP_AUTHZ_POLICY_FILE` (empty disables the check), `MCP_AUTHZ_MODE`
  (`off` [default], `audit`, `enforce`), `MCP_AUTHZ_UNKNOWN` (`allow` [default], `deny`).
- Every checked `tools/call` produces one JSON log line (`mcp_authz_decision`): consumer, tool, mode,
  decision, agent, matched rule. In audit mode the line also carries `would_deny`.
- A denied call returns a JSON-RPC tool error (`isError: true`) that names the tool, the agent and
  the matched rule, and the tool is not executed. `tools/list` is unchanged in this change.
- `/healthz` reports `authz: {mode, unknown, policy_file, service, agents, error}`.
- Offline tests: `python mcp/test_authz.py` (loads `server.py` with a temporary policy file).

Deployment note: mount the Secret as a directory (`mcp-authz` key `policy.json`), not with
`subPath`, because kubelet does not update a `subPath` mount when the Secret changes.

### 6.1 Pilot result (2026-12-26) and the identity header

The server block is deployed to all nine instances of `agentteams-ops/mcp/server.py` in `audit`
mode, with a policy Secret for `mcp-ops-ro`. Verified in the cluster:

- A plain HTTP route behind key-auth receives `x-mse-consumer: <consumer name>`.
- An MCP route does not. A `tools/call` made with a valid Worker key succeeds, and the server logs
  `consumer null`, reason `no_consumer`. The cause is the plugin behaviour described in section 1.
- Upstream Higress `main` changed `captureForwardHeaders` to forward every request header except a
  reserved list (`3212ed76`, "restore main-route proxy compatibility #5029", plugin version
  `2.0.4-alpha`). The plugin registry publishes no release newer than 2.0.3 (tags `2.0.0` to
  `2.0.3`, `latest`, and CI `test-*` tags).
- A staged test with the CI tag `test-10301559` on a temporary route answered `tools: []` with
  `backend tools/list failed`, so the tag is not usable as it is. The temporary route and plugin were
  removed and the gateway configuration was compared with its backup.

Until the header arrives, every decision is logged as `no_consumer`, so the mode must stay `audit`:
in `enforce` mode with `MCP_AUTHZ_UNKNOWN=deny` every call would be denied, and with
`MCP_AUTHZ_UNKNOWN=allow` no call would be checked.

Options to carry the identity:

| Option | Effort | Result |
|---|---|---|
| A. Build `mcp-server` from upstream `main` at the fix commit (`make local-build`), push it to Harbor, point a temporary route at it, then pin the managed plugin by digest | Half a day, needs the TinyGo toolchain | Runs the upstream code for the fix |
| B. Wait for the next upstream plugin release | None now | Same result, unknown date |
| C. One route per agent, each with its key-auth allow list and the plugin's `serverTools` filter | Route and console work | Coarse per-route tool filter on 2.0.3, no server-side policy |

Option A is recommended. Section 8 adds it as a precondition for enforcement.

## 7. Follow-up: approval verified at the server

Once authorization is enforced, approval becomes an exception to it:

1. `authz.ask` lists tools that need human approval.
2. The controller issues a short-lived ticket when a task attention request is approved. The ticket
   binds consumer, service, tool and an arguments hash.
3. The Worker passes the ticket with the call. The server rejects an `ask` tool without a valid
   ticket, and executes it with one.

This needs changes in the controller and the Worker runtime, so it is designed and reviewed
separately after this change is enforced.

## 8. Acceptance criteria

1. Unit tests: wildcard matching, deny precedence, default deny outside an explicit allow list,
   unknown caller handling.
2. Controller tests: Worker and Manager entries aggregate into the expected `policy.json`; an agent
   without `authz` yields `allow: ["*"]`; a deleted agent disappears; a service without a target is
   skipped.
3. Cluster, audit mode: a call by `worker-ops-lead` logs that consumer; a call that the policy
   would deny logs `would_deny` and still executes. This criterion is blocked until the identity
   header reaches the server (section 6.1); today every call logs `no_consumer`.
4. Cluster, enforce mode: the denied call returns an error and is not executed; allowed calls return
   the same result as before. This criterion follows criterion 3.

## 9. Human approval points

1. This design (this issue).
2. The controller rollout diff: image, RBAC, target list.
3. The switch from audit to enforce, per service.

## 10. Risks and rollback

| Risk | Handling |
|---|---|
| The MCP route does not forward `X-Mse-Consumer` (plugin 2.0.3) | Keep `audit` mode until section 6.1 option A or B is in place; check `mcp_authz_decision` logs for a consumer that is not null before switching a service |
| `X-Mse-Consumer` is absent on a route (key-auth disabled) | The caller falls under `MCP_AUTHZ_UNKNOWN`; audit mode shows this before enforcement |
| A wrong policy blocks an agent | `MCP_AUTHZ_MODE=audit` restores previous behaviour without redeploying the controller |
| Policy Secret missing after a controller failure | The server keeps the last loaded policy and logs that the file is unchanged |
| A workload calls the service directly, bypassing the gateway | It still needs the upstream token; `MCP_AUTHZ_UNKNOWN=deny` removes the remaining gap once no legitimate caller is unknown |
