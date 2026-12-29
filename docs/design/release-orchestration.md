# Release orchestration

This design note covers the controller-side release orchestration contract
introduced for the staged GitCode integration. Releases are recorded in central
storage, triggered as Jenkins builds, advanced by a signed build callback, and —
for production — gated on an independent human approval before the deploy
callback is invoked. The orchestration layer does not build images or change
deployment manifests itself; Jenkins builds and the configured deploy hook do.

## Endpoints

| Method | Path | Auth | Purpose |
|--------|------|------|---------|
| POST | `/api/v1/releases/trigger` | Controller caller (admin, manager) | Create a release and trigger its build |
| POST | `/api/v1/releases/callback` | HMAC over the raw request body | Receive the build result |
| GET | `/api/v1/releases/{id}` | Controller caller | Read a release |
| POST | `/api/v1/releases/{id}/approve` | Controller caller: admin, manager, human L3 | Approve a production deployment |
| POST | `/api/v1/releases/{id}/reject` | Controller caller: admin, manager, human L3 | Reject a production deployment |
| POST | `/api/v1/releases/{id}/rollback` | Controller caller: admin, manager, human L3 | Invoke the rollback hook |

Responses: `202 Accepted` for a new trigger, `200 OK` for a duplicate trigger
(`duplicate: true`), `401` for a missing/invalid caller or bad callback
signature, `403` when the caller may not perform the action, `400` for invalid
input, `404` for an unknown release, `409` for an invalid state transition or a
conflicting replay of the same idempotency key, `502` when Jenkins or a hook
fails, and `503` when the feature is not configured.

`GET /api/v1/releases/{id}` includes an `approval` object while the release is
awaiting approval. It follows the shared `org.agentteams.approval` shape
(`kind: release_approval`, `reply_format: com.agentteams.answer`, parameters
`app`, `version`, `env`, `image`, `digest`, `ref`, `sha`, `tag`) so the existing
approval card and reply conventions can carry it.

## Release state machine

```
trigger ──▶ triggered ──▶ staged            (staging build succeeded)
                 │
                 └──────▶ awaiting_approval  (prod build succeeded)
                              ├── approve ──▶ approved ──▶ prod_deploying
                              │                              ├──▶ deployed
                              │                              └──▶ prod_failed
                              ├── reject ──▶ rejected
                              └── rollback ──▶ rolled_back  (from approved/prod_deploying/deployed/prod_failed)
trigger / callback failure ──▶ failed
```

Staging releases never call the deploy hook. Production releases never call the
deploy hook before an approval from a human L3 caller (or admin/manager)
different from the triggerer. A rollback requires an explicit target version and
invokes the rollback hook; the record keeps the target version, the reason, and
the actor. Every transition writes an audit event:

`release.triggered`, `release.staged`, `release.awaiting_approval`,
`release.approved`, `release.rejected`, `release.prod_deploying`,
`release.deployed`, `release.prod_failed`, `release.rollback_failed`,
`release.rolled_back`, `release.failed`.

## Storage and history

Records live in the controller OSS storage under `AGENTTEAMS_RELEASE_PREFIX`
(default `releases`):

- `releases/<app>/<version>.json` — the release record; one release per app
  version, so a second trigger for an existing version returns `409`, while a
  replay with the same request id and the same content is idempotent.
- `releases/_index/<releaseId>.json` — the id → record pointer.

All writes use conditional OSS operations (`Create` / `Update` with
preconditions). A release record is appended to the release history, not
overwritten by a new version. A Jenkins trigger that fails still leaves a
`failed` record and an audit event, so operators can see what was attempted.

## Jenkins job contract

`AGENTTEAMS_JENKINS_TRIGGER_URL` enables the Jenkins client. The trigger request
is `POST <url>/job/<job>/buildWithParameters` with the build job defaulting to
`at-squad-release`, optional basic auth (`AGENTTEAMS_JENKINS_USER`,
`AGENTTEAMS_JENKINS_API_TOKEN`) and optional trigger token
(`AGENTTEAMS_JENKINS_TRIGGER_TOKEN`). Parameters sent:

`release_id`, `request_id`, `app`, `repo`, `ref`, `sha`, `tag`, `version`,
`env`, `image_tag`, `callback_url`.

The controller records the Jenkins queue URL from the `Location` response header
as `jenkins_job`. The Jenkins job must build the image from the fork baseline and
ping the callback endpoint with the release id, status (`succeeded` / `failed`),
image, digest, logs URL and a message. Any token-like value in the message is
redacted before it is stored.

Example Jenkinsfile summary:

```groovy
pipeline {
  agent { label params.BUILD_NODE }
  stages {
    stage('build') {
      steps { sh "make build DOCKER_BUILD_ARGS='--build-arg IMAGE_TAG=${params.IMAGE_TAG}'" }
    }
    stage('callback') {
      steps {
        sh '''
          curl -fsS -X POST "$CALLBACK_URL" \
            -H "Content-Type: application/json" \
            -H "X-AgentTeams-Signature: sha256=$(printf '%s' "$PAYLOAD" | openssl dgst -sha256 -hmac "$CALLBACK_SECRET" -r | cut -d' ' -f1)" \
            --data "$PAYLOAD"
        '''
      }
    }
  }
}
```

The callback is signed with `AGENTTEAMS_RELEASE_CALLBACK_SECRET` as
`sha256=<hex HMAC-SHA256(secret, raw body)>` in `X-AgentTeams-Signature`
(`X-Hub-Signature-256` is also accepted). Without the secret the release
endpoints fail closed with `503`.

## Deployment and rollback hooks

`AGENTTEAMS_RELEASE_PROD_DEPLOY_URL` / `_SECRET` configure the production deploy
hook and `AGENTTEAMS_RELEASE_ROLLBACK_URL` / `_SECRET` the rollback hook. Both
receive JSON with `event` (`release.prod_deploy` or `release.rollback`) and a
`payload` (release id, app, version, env, image, digest, actor, and for rollback
the target version and reason), signed with the same HMAC scheme. The hooks are
expected to update the deployment manifests/Helm values in the deployment repo;
the controller does not push to the deployment repo directly. While the hooks
are unset, an approved release stays `approved` and the operational runbook is
followed manually. A production release that never gets approval remains
`awaiting_approval`; there is no automatic expiry, matching the "attention has
no default deadline" rule.

`AGENTTEAMS_RELEASE_APPROVAL_ROOM_ID` optionally posts a plain-text approval
notice to a Matrix room when a production release awaits approval. The
controller does not send a security-sensitive message through this notice; the
approval card is produced by the existing dashboard/approval flow.

## Configuration

| Variable | Required | Purpose |
|----------|----------|---------|
| `AGENTTEAMS_RELEASE_CALLBACK_SECRET` | yes | HMAC secret for callbacks and hooks; feature is disabled without it |
| `AGENTTEAMS_RELEASE_CALLBACK_URL` | yes | Public callback URL sent to Jenkins |
| `AGENTTEAMS_RELEASE_PREFIX` | no | OSS prefix, default `releases` |
| `AGENTTEAMS_JENKINS_TRIGGER_URL` | no | Jenkins base URL; trigger returns `503` without it |
| `AGENTTEAMS_JENKINS_JOB` | no | Build job name, default `at-squad-release` |
| `AGENTTEAMS_JENKINS_USER` / `AGENTTEAMS_JENKINS_API_TOKEN` | no | Basic auth for Jenkins |
| `AGENTTEAMS_JENKINS_TRIGGER_TOKEN` | no | Jenkins job trigger token |
| `AGENTTEAMS_RELEASE_PROD_DEPLOY_URL` / `_SECRET` | no | Production deploy hook |
| `AGENTTEAMS_RELEASE_ROLLBACK_URL` / `_SECRET` | no | Rollback hook |
| `AGENTTEAMS_RELEASE_APPROVAL_ROOM_ID` | no | Matrix room for approval notices |

## Rollback runbook

1. Confirm the release record and the previous deployed version (`GET
   /api/v1/releases/{id}`).
2. Ask a human L3 (or admin/manager) other than the release triggerer to call
   `POST /api/v1/releases/{id}/rollback` with `target_version` and `reason`.
3. Confirm the `release.rolled_back` audit event and the rollback hook response.
4. If the rollback hook is not configured, apply the previous image/Helm values
   from the deployment repo and record the manual rollback in the release note.

Workers and L2 humans cannot approve, reject, or roll back; the release approval
is deliberately not delegable to a worker agent. A release cannot approve itself
through a replayed trigger: the approver must differ from the triggerer, and the
state check rejects a second approval.

## Tests

`internal/releases/service_test.go` covers the state machine, idempotency,
signature verification, redaction, approval authorization, concurrent approval
(single deploy), rollback, and unconfigured hooks.
`internal/server/release_handler_test.go` covers HTTP routing, auth, callback
signature, approval payload, and status mapping. Run:

```
go test ./internal/releases ./internal/server -run 'TestRelease|TestTrigger|TestCallback|TestProduction|TestReject|TestRollback|TestConcurrent|TestVerify'
```

## Limits

Body limit on trigger/callback is 1 MiB and on approval/rollback bodies 64 KiB.
Note and error strings are truncated and token-like values — redacted — before
being stored/audited. The hook client has a 60 s timeout. The orchestrator is
single-controller by design; a second controller instance sees the same release
records via OSS but concurrency safety relies on OSS preconditions.
