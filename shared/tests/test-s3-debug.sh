#!/bin/bash
# Regression tests for manager/agent/worker-skills/s3-debug/scripts/s3-debug.sh.
# Uses a fake `mc` (and a fake `sleep`) on PATH backed by a local directory.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
S3_DEBUG="${PROJECT_ROOT}/manager/agent/worker-skills/s3-debug/scripts/s3-debug.sh"

TMPDIR_ROOT="$(mktemp -d)"
trap 'rm -rf "${TMPDIR_ROOT}"' EXIT

MOCK_BIN="${TMPDIR_ROOT}/bin"
MOCK_REMOTE="${TMPDIR_ROOT}/remote"
MOCK_MC_LOG="${TMPDIR_ROOT}/mc.log"
MOCK_MC_STATE="${TMPDIR_ROOT}/mc.count"
mkdir -p "${MOCK_BIN}" "${MOCK_REMOTE}"

export PATH="${MOCK_BIN}:${PATH}"
export MOCK_REMOTE MOCK_MC_LOG MOCK_MC_STATE
export AGENTTEAMS_WORKER_NAME="dev-worker"
export AGENTTEAMS_TEAM_NAME="dev-team"
export AGENTTEAMS_TASK_ID="task-1"
export AGENTTEAMS_STORAGE_PREFIX="test/bucket"
export S3_DEBUG_RETRIES="3"

fail() { echo "  FAIL: $*" >&2; exit 1; }
pass() { echo "  PASS: $*"; }

cat > "${MOCK_BIN}/sleep" <<'MOCK_SLEEP'
#!/bin/sh
exit 0
MOCK_SLEEP
chmod +x "${MOCK_BIN}/sleep"

cat > "${MOCK_BIN}/mc" <<'MOCK_MC'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "${MOCK_MC_LOG}"

count="$(cat "${MOCK_MC_STATE}")"
count=$((count + 1))
printf '%s\n' "${count}" > "${MOCK_MC_STATE}"
if [[ -n "${MOCK_MC_FAIL_TIMES:-}" && "${count}" -le "${MOCK_MC_FAIL_TIMES}" ]]; then
    printf '%s\n' "${MOCK_MC_FAIL_MSG:-temporary failure}" >&2
    exit 1
fi

cmd="$1"; shift
json=0
args=()
for a in "$@"; do
    case "$a" in
        --json) json=1 ;;
        -*) ;;
        *) args+=("$a") ;;
    esac
done

case "${cmd}" in
    stat)
        target="${args[0]}"
        path="${MOCK_REMOTE}/${target}"
        if [[ ! -f "${path}" ]]; then
            printf '{"status":"error","error":{"message":"file not found"}}\n' >&2
            exit 1
        fi
        size="$(wc -c < "${path}" | tr -d '[:space:]')"
        if [[ "${json}" == "1" ]]; then
            printf '{"status":"success","name":"%s","size":%s,"type":"file"}\n' "$(basename "${path}")" "${size}"
        else
            printf 'Name      : %s\nSize      : %sB\n' "${target}" "${size}"
        fi
        ;;
    ls)
        target="${args[0]}"
        path="${MOCK_REMOTE}/${target}"
        if [[ -d "${path}" ]]; then
            find "${path}" -type f | sed "s#^${MOCK_REMOTE}/##" | sort
        else
            printf '{"status":"error","error":{"message":"path not found"}}\n' >&2
            exit 1
        fi
        ;;
    cp)
        src="${args[0]}"
        dst="${args[1]}"
        if [[ "${src}" == "${AGENTTEAMS_STORAGE_PREFIX}/"* ]]; then
            # remote -> local download
            remote="${MOCK_REMOTE}/${src}"
            [[ -f "${remote}" ]] || { echo "file not found: ${src}" >&2; exit 1; }
            mkdir -p "$(dirname "${dst}")"
            if [[ "${MOCK_MC_TRUNCATE_DOWNLOAD:-0}" == "1" ]]; then
                head -c 1 "${remote}" > "${dst}"
            else
                cp "${remote}" "${dst}"
            fi
        else
            # local -> remote upload
            [[ -f "${src}" ]] || { echo "local file not found: ${src}" >&2; exit 1; }
            remote="${MOCK_REMOTE}/${dst}"
            mkdir -p "$(dirname "${remote}")"
            if [[ "${MOCK_MC_TRUNCATE_UPLOAD:-0}" == "1" ]]; then
                head -c 1 "${src}" > "${remote}"
            else
                cp "${src}" "${remote}"
            fi
        fi
        ;;
    *)
        echo "mock mc: unsupported command ${cmd}" >&2
        exit 1
        ;;
esac
MOCK_MC
chmod +x "${MOCK_BIN}/mc"

reset_mock() {
    : > "${MOCK_MC_LOG}"
    printf '0\n' > "${MOCK_MC_STATE}"
    unset MOCK_MC_FAIL_TIMES MOCK_MC_FAIL_MSG MOCK_MC_TRUNCATE_UPLOAD MOCK_MC_TRUNCATE_DOWNLOAD || true
}

put_remote() { # key content
    local path="${MOCK_REMOTE}/test/bucket/$1"
    mkdir -p "$(dirname "${path}")"
    printf '%s' "$2" > "${path}"
}

# run_ok <desc> <args...> ; sets OUT
run_ok() {
    local desc="$1"; shift
    local err="${TMPDIR_ROOT}/stderr"
    if OUT="$(bash "${S3_DEBUG}" "$@" 2>"${err}")"; then
        pass "${desc}"
    else
        fail "${desc} (exit $?): $(cat "${err}")"
    fi
}

# run_deny <desc> <args...> ; expects exit 2
run_deny() {
    local desc="$1"; shift
    local err="${TMPDIR_ROOT}/stderr" rc=0
    bash "${S3_DEBUG}" "$@" >/dev/null 2>"${err}" || rc=$?
    if [[ "${rc}" == "2" ]]; then
        pass "${desc}"
    else
        fail "${desc}: expected exit 2, got ${rc}: $(cat "${err}")"
    fi
}

# run_fail <desc> <args...> ; expects exit 1
run_fail() {
    local desc="$1"; shift
    local err="${TMPDIR_ROOT}/stderr" rc=0
    bash "${S3_DEBUG}" "$@" >/dev/null 2>"${err}" || rc=$?
    if [[ "${rc}" == "1" ]]; then
        pass "${desc}"
    else
        fail "${desc}: expected exit 1, got ${rc}: $(cat "${err}")"
    fi
}

# --- read operations -------------------------------------------------------
reset_mock
put_remote "shared/tasks/task-1/input.txt" "hello world"
run_ok "stat reads shared task file" stat "shared/tasks/task-1/input.txt"
printf '%s' "${OUT}" | grep -q "Name" || fail "stat output missing Name: ${OUT}"
grep -q "^stat test/bucket/shared/tasks/task-1/input.txt" "${MOCK_MC_LOG}" || fail "stat not invoked on full target"
grep -q "test/bucket/shared/tasks/task-1/input.txt" "${MOCK_MC_LOG}" || fail "stat not invoked with bucket prefix"

put_remote "agents/dev-worker/workspace/a.txt" "x"
run_ok "stat reads own worker file" stat "agents/dev-worker/workspace/a.txt"
put_remote "teams/dev-team/notes.md" "team-note"
run_ok "stat reads own team file" stat "teams/dev-team/notes.md"
put_remote "agentteams-config/packages/pkg/README.md" "pkg"
run_ok "stat reads install package" stat "agentteams-config/packages/pkg/README.md"

put_remote "shared/tasks/task-1/data.txt" "data-bytes"
dest="${TMPDIR_ROOT}/downloaded/data.txt"
mkdir -p "$(dirname "${dest}")"
run_ok "get downloads and size-checks" get "shared/tasks/task-1/data.txt" "${dest}"
[[ "$(cat "${dest}")" == "data-bytes" ]] || fail "downloaded content mismatch"
printf '%s' "${OUT}" | grep -q "downloaded shared/tasks/task-1/data.txt (10 bytes)" || fail "get output unexpected: ${OUT}"

run_ok "get into existing directory" get "shared/tasks/task-1/data.txt" "${TMPDIR_ROOT}/downloaded"
[[ -f "${TMPDIR_ROOT}/downloaded/data.txt" ]] || fail "get did not place file in directory"

put_remote "shared/tasks/task-1/empty.txt" ""
run_ok "get empty object" get "shared/tasks/task-1/empty.txt" "${TMPDIR_ROOT}/downloaded/empty.txt"

# --- write operations ------------------------------------------------------
reset_mock
src="${TMPDIR_ROOT}/upload.txt"
printf 'upload-body' > "${src}"
run_ok "put uploads to own worker namespace" put "${src}" "agents/dev-worker/out/upload.txt"
[[ "$(cat "${MOCK_REMOTE}/test/bucket/agents/dev-worker/out/upload.txt")" == "upload-body" ]] || fail "uploaded body mismatch"
printf '%s' "${OUT}" | grep -q "uploaded .*upload.txt (11 bytes) to agents/dev-worker/out/upload.txt" || fail "put output unexpected: ${OUT}"

run_ok "put uploads to shared task directory" put "${src}" "shared/tasks/task-1/out/upload.txt"
run_ok "put uploads to team namespace" put "${src}" "teams/dev-team/uploads/upload.txt"
run_ok "put via explicit --worker/--team/--task flags" put --worker dev-worker --team dev-team --task task-1 "${src}" "shared/tasks/task-1/flag.txt"

# --- path guard ------------------------------------------------------------
reset_mock
run_deny "no command"
run_deny "unknown command" frobnicate "shared/x"
run_deny "missing prefix" --prefix "" ls "shared/"
run_deny "ls with no arg" ls
run_deny "abs path rejected" stat "/etc/passwd"
run_deny "dotdot segment rejected" stat "agents/dev-worker/../x"
run_deny "backslash rejected" stat 'agents\\dev-worker\\x'
run_deny "double slash rejected" stat "shared//x"
run_deny "space rejected" stat "shared/a b"
run_deny "leading dash segment rejected" stat "shared/-x"
run_deny "read other worker denied" stat "agents/other-worker/x"
run_deny "read humans denied" stat "humans/h1/secret.txt"
run_deny "read control denied" stat "control/x"
run_deny "read mcp-servers denied" stat "mcp-servers/x"
run_deny "read audit denied" stat "audit/x"
run_deny "read agentteams-config/workers denied" stat "agentteams-config/workers/w/x"
run_deny "read agentteams-config/teams denied" stat "agentteams-config/teams/t/x"
run_deny "read agentteams-config/humans denied" stat "agentteams-config/humans/h/x"
run_deny "read other team denied" stat "teams/other-team/x"
run_deny "read unknown namespace denied" stat "random/x"
run_deny "write shared root denied" put "${src}" "shared/x"
run_deny "write other task denied" put "${src}" "shared/tasks/task-2/x"
run_deny "write shared tasks without task id denied" put --task "" --team dev-team "${src}" "shared/tasks/task-1/x"
run_deny "write other worker denied" put "${src}" "agents/other-worker/x"
run_deny "write shallow own worker path denied" put "${src}" "agents/dev-worker"
run_deny "write other team denied" put "${src}" "teams/other-team/x"
run_deny "write install package denied" put "${src}" "agentteams-config/packages/x"
run_fail "put missing local file fails" put "${TMPDIR_ROOT}/nope.txt" "agents/dev-worker/nope.txt"

# --- lock markers ----------------------------------------------------------
reset_mock
put_remote "agents/dev-worker/locked.txt.processing" "busy"
run_deny "put refuses when object lock marker exists" put "${src}" "agents/dev-worker/locked.txt"
put_remote "shared/tasks/task-1/.processing" "busy"
run_deny "put refuses when directory lock marker exists" put "${src}" "shared/tasks/task-1/new.txt"

# --- size verification -----------------------------------------------------
reset_mock
put_remote "shared/tasks/task-1/big.txt" "0123456789"
MOCK_MC_TRUNCATE_DOWNLOAD=1 run_fail "get fails on truncated download" get "shared/tasks/task-1/big.txt" "${TMPDIR_ROOT}/downloaded/big.txt"
MOCK_MC_TRUNCATE_UPLOAD=1 run_fail "put fails on truncated upload" put "${src}" "agents/dev-worker/trunc.txt"
unset MOCK_MC_TRUNCATE_DOWNLOAD MOCK_MC_TRUNCATE_UPLOAD || true

# --- retry policy ----------------------------------------------------------
reset_mock
put_remote "shared/tasks/task-1/retry.txt" "ok"
printf '0\n' > "${MOCK_MC_STATE}"
MOCK_MC_FAIL_TIMES=2 MOCK_MC_FAIL_MSG="SlowDown: please retry" run_ok "stat retries transient SlowDown twice then succeeds" stat "shared/tasks/task-1/retry.txt"
calls="$(wc -l < "${MOCK_MC_LOG}" | tr -d '[:space:]')"
[[ "${calls}" == "3" ]] || fail "expected 3 mc calls for retryable failure, got ${calls}"

reset_mock
put_remote "shared/tasks/task-1/retry.txt" "ok"
MOCK_MC_FAIL_TIMES=5 MOCK_MC_FAIL_MSG="we got a 503 Service Unavailable" run_fail "stat exhausts 3 attempts on persistent 5xx" stat "shared/tasks/task-1/retry.txt"
calls="$(wc -l < "${MOCK_MC_LOG}" | tr -d '[:space:]')"
[[ "${calls}" == "3" ]] || fail "expected 3 attempts then stop, got ${calls}"

reset_mock
put_remote "shared/tasks/task-1/retry.txt" "ok"
MOCK_MC_FAIL_TIMES=1 MOCK_MC_FAIL_MSG="AccessDenied" run_fail "stat does not retry AccessDenied" stat "shared/tasks/task-1/retry.txt"
calls="$(wc -l < "${MOCK_MC_LOG}" | tr -d '[:space:]')"
[[ "${calls}" == "1" ]] || fail "expected 1 mc call for AccessDenied, got ${calls}"

# --- error paths -----------------------------------------------------------
reset_mock
run_fail "stat missing object fails" stat "shared/tasks/task-1/missing.txt"
run_fail "get missing object fails" get "shared/tasks/task-1/missing.txt" "${TMPDIR_ROOT}/nope/out.txt"
run_ok "ls shared prefix" ls "shared"
grep -q "ls test/bucket/shared/" "${MOCK_MC_LOG}" || fail "ls not invoked with trailing slash"

echo "All s3-debug tests passed."
