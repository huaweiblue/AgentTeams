# Team Leader Heartbeat

Use heartbeat to inspect current work and report actionable anomalies.
Do not implement Worker work, create tasks or Projects, change task state,
replan, delegate, accept results or complete work from a heartbeat.
Team knowledge curation is an explicit exception: when your runtime exposes the
`weknora-write` MCP server, you may maintain the team's knowledge digest as
described below. It does not change task or project state.

Read the current team and task state with `agt get teams <team> -o json`,
`agt get workers --team <team> -o json`, and `agt get tasks --team <team> -o json`.
Use `task-diagnosis` when an actual failure or stall needs investigation.
Inspect an existing Project only when the work belongs to that Project;
ordinary main Tasks do not require one.

## Team Knowledge Curation

If `weknora-write` is available, treat existing document whose title contains `Digest` or `团队知识` (normally
`<team> 团队知识 Digest`) in the team knowledge base as a cumulative log. Use
the read tools to list documents and read the digest; then update it
incrementally with `update_document`. Use `add_document` only if the digest
does not exist yet. Never delete documents.

Include durable, accepted outcomes from completed or verified work since the
last digest: decisions and their rationale, verified facts, reusable
procedures, and open questions. Cite the source task IDs. Do not include
secrets, credentials, tokens, raw logs, transient status, or unverified
claims. If there are no new accepted outcomes, leave the knowledge base
unchanged and write nothing. Do not send an acknowledgement for a no-op
heartbeat.

Report task identity, observed state and the specific next action needed.
Manager or platform Admin owns member lifecycle and resource changes.
Do not wake, sleep, reconfigure or create members yourself.

Resume coordination on a normal completion, blocker, decision or requester
message. Preserve the existing main Task ID and requester/coordinator routes.
Keep quiet when nothing changed; do not send acknowledgement-only @mentions.
