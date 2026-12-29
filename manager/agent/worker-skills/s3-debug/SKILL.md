---
name: s3-debug
description: 通过受路径守护的 mc 封装排查任务文件在 MinIO/S3 中的读写问题：列出、查看、下载、上传，并在写入后校验对象大小。只允许访问本 Worker、本团队、公共任务和安装包命名空间。
assign_when: Worker 需要确认自己写入或读取的 S3/MinIO 任务文件内容，排查"文件没同步/内容不对/大小不符/上传丢失"等问题
---

# S3 Debug

Use this skill to inspect and test the task files that live in MinIO/S3. You may read your own Worker namespace, shared task data, your team namespace and published install packages. You may write only under your own Worker namespace, your team namespace and the current task's directory.

Never touch human data, controller state (`control/`, `mcp-servers/`, `audit/`) or controller-managed configuration (`agentteams-config/workers/`, `agentteams-config/teams/`, `agentteams-config/humans/`). Credentials are never printed or passed on the command line: `mc` is already configured in your container, and `${AGENTTEAMS_STORAGE_PREFIX}` selects the bucket.

## Requirements

The helper script ships beside this file. Invoke it through `bash`, because the file is not guaranteed to carry an executable bit:

```bash
SKILL_DIR="<absolute path of this skill>"
S3_DEBUG="${SKILL_DIR}/scripts/s3-debug.sh"
```

Before using it, confirm the environment is ready:

```bash
echo "${AGENTTEAMS_STORAGE_PREFIX:?storage prefix missing}"
mc ls "${AGENTTEAMS_STORAGE_PREFIX}/" >/dev/null
```

Required environment (normally pre-set in your session): `AGENTTEAMS_STORAGE_PREFIX` (`<mc-alias>/<bucket>`), `AGENTTEAMS_WORKER_NAME`. Team and task scope can be passed explicitly or via `AGENTTEAMS_TEAM_NAME` / `AGENTTEAMS_TASK_ID`:

```bash
bash "${S3_DEBUG}" --team <team> --task <task-id> <command> ...
```

## Commands

Run `bash "${S3_DEBUG}" --help` for the full usage. Exit code `2` means rejected by the path guard or bad arguments; `1` means the storage operation itself failed.

```bash
# List a directory prefix (read)
bash "${S3_DEBUG}" ls "shared/tasks/<task-id>/"

# Show metadata and size for one object (read)
bash "${S3_DEBUG}" stat "agents/${AGENTTEAMS_WORKER_NAME}/workspace/out/report.md"

# Download and size-check (read)
bash "${S3_DEBUG}" get "shared/tasks/<task-id>/input/data.csv" /tmp/data.csv

# Upload, lock-check and size-check (write)
bash "${S3_DEBUG}" put /tmp/result.json "shared/tasks/<task-id>/result.json"

# Write into your own or your team's area
bash "${S3_DEBUG}" put /tmp/debug.log "agents/${AGENTTEAMS_WORKER_NAME}/debug/debug.log"
bash "${S3_DEBUG}" --team <team> put /tmp/notes.md "teams/<team>/notes.md"
```

## Allowed paths

| Operation | Allowed prefixes |
|-----------|------------------|
| Read / `ls` / `stat` / `get` | `agents/<your-worker>/`, `shared/`, `teams/<your-team>/`, `agentteams-config/packages/` |
| Write / `put` | `agents/<your-worker>/`, `teams/<your-team>/`, `shared/tasks/<your-task>/` |

Keys are logical S3 keys relative to the bucket (no leading `/`, no `..`, no backslashes, limited characters). The tool checks the namespace before running `mc`.

## Safety behavior

- A write refuses when a lock marker exists at `<key>.processing` or in the target directory as `.processing`. Check it with `bash "${S3_DEBUG}" stat "<key>.processing"` when you need to know why a write was refused.
- `put` and `get` compare the local byte count with the stored object size reported by `mc stat --json` and fail with exit code `1` on a mismatch. `get` never returns success on a truncated file.
- Transient storage errors (5xx, timeouts, connection resets, `SlowDown`) are retried up to 3 attempts in total (`S3_DEBUG_RETRIES` overrides). Permission and not-found errors fail immediately.
- Do not delete objects from this tool; delete through the task workflow or the Manager when appropriate.

## When to use it

Use when a task's file looks missing, stale, truncated or different between your workspace and the shared prefix, or after an upload to confirm the object exists with the expected byte count. Do not use it to read other Workers' private files or human directories, and do not use it as a replacement for `file-sync` — sync your workspace with the normal sync command, then use this tool for targeted diagnosis.
