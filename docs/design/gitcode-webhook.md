# GitCode webhook receiver

This design note covers the controller-side GitCode webhook inbox introduced for
the staged GitCode integration. A webhook delivery is verified, de-duplicated,
ordered against earlier deliveries for the same branch, and then dispatched to
the configured callback as a small set of intents. GitCode write operations are
not performed by the webhook receiver; writes always go through the git-write
broker and its human approval gate.

## Endpoints

| Method | Path | Auth | Purpose |
|--------|------|------|---------|
| POST | `/api/v1/gitcode/webhook` | HMAC over the raw request body | Receive a delivery |
| GET | `/api/v1/gitcode/events/{deliveryId}` | Controller caller | Read the recorded event |
| POST | `/api/v1/gitcode/events/{deliveryId}/replay` | Controller caller (admin, manager, human L1/L2) | Re-dispatch a dead-lettered event |

Delivery responses:

- `202 Accepted` with `{"event": ..., "duplicate": false, "status": "processed"}` for a new delivery. The event is recorded even when dispatch fails; `status` is then `dead_lettered`.
- `200 OK` with `duplicate: true` when the delivery id was already recorded; the delivery is not dispatched again.
- `401` invalid or missing signature, `400` invalid event or body, `413` body larger than 1 MiB, `503` webhook is not configured or storage is unavailable.

Read/replay endpoints return `401` without a controller caller, `403` when the caller's role is not allowed, `404` for an unknown event id, and `409` when replay is requested for an event that is not dead-lettered.

## Signature and event normalisation

The controller verifies `X-GitCode-Signature` (also accepts
`X-GitCode-Signature-256` and `X-Hub-Signature-256`) as
`sha256=<hex HMAC-SHA256(secret, raw body)>` using a constant-time comparison.
`AGENTTEAMS_GITCODE_WEBHOOK_SECRET` is required; without it the endpoint fails
closed with `503`.

`X-GitCode-Event` (or the payload's `event`/`object_kind`; a payload with a
`ref` is treated as `push`) must be one of `push`, `tag_push`, `tag`, `release`,
`pull_request`, `merge_request`, `issue`, `issue_comment` and `note`. Unknown
event types are rejected with `400` and are not recorded.

Normalised fields: `repo` from `repository.full_name` (or path/name fallbacks),
`ref` from `ref` or the PR/MR source branch, `sha` from `after`/`sha`/
`head_commit.id`/the PR head sha, and `timestamp` from the payload (falling back
to the receive time). The delivery id comes from `X-GitCode-Delivery` (or
`X-Delivery`/`X-Hub-Delivery`); without one, `sha256(body)` is used. Delivery ids
are restricted to `[A-Za-z0-9][A-Za-z0-9._-]{0,127}`.

## Intents

| Event | Intent |
|-------|--------|
| `push` | `code_sync` |
| `tag_push`, `tag`, `release` | `release` |
| `pull_request`/`merge_request` opened/reopened | `pending_reminder` |
| `pull_request`/`merge_request` merged | `code_sync` |
| `pull_request`/`merge_request` synchronize/updated/edited | `code_sync` |
| `issue` opened/reopened | `pending_reminder` |
| other actions | none (recorded as processed, nothing dispatched) |

`pending_reminder` never creates a task on its own; the Leader decides whether to
follow up. Release orchestration (`release` intent) is owned by the release
delivery PR; this receiver only records and dispatches the intent.

## Ordering, retries and dead letters

Ordering state is kept per repository and ref at
`control/gitcode-events/state/<sha256(repo\x00ref)>.json`. A delivery whose
timestamp is older than the stored timestamp is recorded with status `stale`,
marked `out_of_order: true`, and is not dispatched. A delivery without a ref
(for example an issue event) is not ordered.

Dispatch is bounded: `AGENTTEAMS_GITCODE_WEBHOOK_MAX_ATTEMPTS` (default 3) with
`AGENTTEAMS_GITCODE_WEBHOOK_BACKOFF_MS` base backoff (default 300 ms,
exponential, capped at 5 s). After the last failure the event becomes
`dead_lettered`, a copy is written to `deadletter/<deliveryId>.json`, and the
stored error is redacted (bearer tokens and `token=`/`secret=`/`password=`
values are removed, and the text is truncated to 300 characters).

Replay only accepts dead-lettered events. It resets attempts/error/dead-letter
state, records `replayed_by` and the audit actor, and dispatches again without
touching ordering state, so a replayed old event cannot overtake a newer one.

When `AGENTTEAMS_GITCODE_WEBHOOK_CALLBACK_URL` is set, each dispatch posts the
event JSON to that URL with `X-AgentTeams-Event: gitcode.event` and, if
`AGENTTEAMS_GITCODE_WEBHOOK_CALLBACK_SECRET` is set,
`X-AgentTeams-Signature: sha256=<HMAC(secret, body)>`. A non-2xx response is a
dispatch failure. Without a callback URL the receiver runs with a no-op
dispatcher, so events are still recorded and queryable.

## Durable ledger and audit

Storage uses the controller CAS store under `control/gitcode-events/`:

- `events/<deliveryId>.json` — event record and delivery state.
- `state/<sha256(repo\x00ref)>.json` — per-ref ordering watermark.
- `deadletter/<deliveryId>.json` — dead-letter copy.

Audit actions recorded by the service: `gitcode.event.received`,
`gitcode.event.stale`, `gitcode.event.processed`,
`gitcode.event.deadlettered`, `gitcode.event.replayed`. Errors are redacted
before they are stored or audited.

## Configuration

| Variable | Default | Meaning |
|----------|---------|---------|
| `AGENTTEAMS_GITCODE_WEBHOOK_SECRET` | — (required) | HMAC secret shared with GitCode |
| `AGENTTEAMS_GITCODE_WEBHOOK_MAX_ATTEMPTS` | `3` | Bounded dispatch attempts |
| `AGENTTEAMS_GITCODE_WEBHOOK_BACKOFF_MS` | `300` | Base retry backoff in ms |
| `AGENTTEAMS_GITCODE_WEBHOOK_CALLBACK_URL` | — | Dispatch target; empty means no-op |
| `AGENTTEAMS_GITCODE_WEBHOOK_CALLBACK_SECRET` | — | Optional callback HMAC secret |

Invalid or non-positive numeric values fall back to the default. The webhook
prefix and the 1 MiB body limit are compile-time constants in
`internal/server/gitcode_webhook_handler.go`.

## Tests

The service tests live in `internal/gitcodewebhook/service_test.go` and cover
signature/event rejection, dedupe, out-of-order staleness per ref, bounded
retries with redaction and dead-letter replay, intent mapping and payload
timestamp variants. Handler tests live in
`internal/server/gitcode_webhook_handler_test.go` and cover delivery/duplicate
responses, read and replay permissions, unconfigured storage/secret failures,
and the oversized-body limit.

```bash
go test ./internal/gitcodewebhook -count=1
go test ./internal/server -run TestGitCodeWebhook -count=1
```

## Limits and follow-ups

- There is no source-IP allowlist; authenticity relies on the HMAC secret.
- Replay is limited to dead-lettered events; a processed event is not
  re-dispatchable through the API.
- The dispatch callback is a single POST per attempt; downstream consumers must
  be idempotent on `delivery_id` (and use `event.intents`).
- Release orchestration, approval cards and rollback for the `release` intent
  are tracked in the release delivery PR, not here.
