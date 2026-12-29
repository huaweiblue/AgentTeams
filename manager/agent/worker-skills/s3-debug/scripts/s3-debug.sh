#!/usr/bin/env bash
# s3-debug.sh - guarded MinIO/S3 read/write debugging through the `mc` CLI.
#
# Every operation is confined to the acting Worker's own namespace:
#   read : agents/<worker>/...  shared/...  teams/<team>/...  agentteams-config/packages/...
#   write: agents/<worker>/...  teams/<team>/...  shared/tasks/<task-id>/...
# Protected namespaces (humans/, control/, mcp-servers/, audit/, and the
# controller-managed agentteams-config/{workers,teams,humans}/) are never reachable.
# Uploads check for `.processing` lock markers and verify the stored object size
# after the copy; downloads verify the downloaded size against the remote object.

set -euo pipefail

PROG="s3-debug"

usage() {
    cat <<'EOF'
Usage:
  s3-debug.sh [options] ls   <key-prefix>
  s3-debug.sh [options] stat <key>
  s3-debug.sh [options] get  <key> <local-file-or-dir>
  s3-debug.sh [options] put  <local-file> <key>

Options:
  --worker <name>   acting Worker (default: $AGENTTEAMS_WORKER_NAME)
  --team <name>     acting Team   (default: $AGENTTEAMS_TEAM_NAME)
  --task <id>       task id for shared/tasks/<id>/ writes (default: $AGENTTEAMS_TASK_ID)
  --prefix <p>      storage prefix "<mc-alias>/<bucket>" (default: $AGENTTEAMS_STORAGE_PREFIX)
  -h, --help        show this help

Exit codes:
  0  success
  1  operation failed (mc error, size mismatch, missing object)
  2  usage error or path rejected by the guard

The `mc` alias must already be configured (same alias as AGENTTEAMS_STORAGE_PREFIX).
EOF
}

die() { printf '%s: %s\n' "${PROG}" "$*" >&2; exit 2; }
fail() { printf '%s: %s\n' "${PROG}" "$*" >&2; exit 1; }

WORKER="${AGENTTEAMS_WORKER_NAME:-}"
TEAM="${AGENTTEAMS_TEAM_NAME:-}"
TASK="${AGENTTEAMS_TASK_ID:-}"
PREFIX="${AGENTTEAMS_STORAGE_PREFIX:-}"
MC_RETRIES="${S3_DEBUG_RETRIES:-3}"

POSITIONAL=()
while [[ $# -gt 0 ]]; do
    case "$1" in
        --worker) WORKER="${2:-}"; shift 2 ;;
        --team) TEAM="${2:-}"; shift 2 ;;
        --task) TASK="${2:-}"; shift 2 ;;
        --prefix) PREFIX="${2:-}"; shift 2 ;;
        -h|--help) usage; exit 0 ;;
        --) shift; while [[ $# -gt 0 ]]; do POSITIONAL+=("$1"); shift; done ;;
        -*) die "unknown option: $1" ;;
        *) POSITIONAL+=("$1"); shift ;;
    esac
done

[[ ${#POSITIONAL[@]} -gt 0 ]] || die "missing command (ls|stat|get|put)"
CMD="${POSITIONAL[0]}"
ARGS=("${POSITIONAL[@]:1}")

[[ "${CMD}" == "ls" || "${CMD}" == "stat" || "${CMD}" == "get" || "${CMD}" == "put" ]] \
    || die "unknown command: ${CMD}"

PREFIX="${PREFIX%/}"
[[ -n "${PREFIX}" ]] || die "storage prefix is required (AGENTTEAMS_STORAGE_PREFIX or --prefix)"
[[ "${PREFIX}" =~ ^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$ ]] \
    || die "storage prefix must look like <mc-alias>/<bucket>"

[[ "${MC_RETRIES}" =~ ^[1-9][0-9]*$ ]] || die "S3_DEBUG_RETRIES must be a positive integer"

command -v mc >/dev/null 2>&1 || fail "mc (MinIO client) is not installed; configure the storage alias first"

# validate_key <key> <read|write|ls>
# Validates syntax and namespace authorization, setting KEY to the sanitized key.
validate_key() {
    local raw="$1" mode="$2"
    [[ -n "${raw}" ]] || die "empty key"
    case "${raw}" in
        /*) die "key must be relative (no leading /)" ;;
        *//*|*\\*) die "key must not contain // or backslashes" ;;
        -*) die "key must not start with -" ;;
    esac
    [[ "${raw}" =~ ^[A-Za-z0-9._@+/-]+$ ]] || die "key contains unsupported characters: ${raw}"
    if [[ "${mode}" == "ls" ]]; then
        raw="${raw%/}"
        [[ -n "${raw}" ]] || die "key prefix must not be empty"
    fi
    case "/${raw}/" in
        *"/../"*|*"/./"*) die "key must not contain . or .. segments" ;;
        *"/-"*) die "path segments must not start with -" ;;
    esac

    local -a segs=()
    IFS='/' read -r -a segs <<< "${raw}"
    local top="${segs[0]:-}"
    local second="${segs[1]:-}"

    case "${top}" in
        humans|control|mcp-servers|audit)
            die "access denied: ${raw} is in a protected namespace" ;;
        agentteams-config)
            if [[ "${second}" == "workers" || "${second}" == "teams" || "${second}" == "humans" ]]; then
                die "access denied: agentteams-config/${second} is controller-managed"
            fi ;;
    esac

    if [[ "${mode}" == "read" || "${mode}" == "ls" ]]; then
        case "${top}" in
            agents)
                [[ -n "${WORKER}" && "${second}" == "${WORKER}" && ${#segs[@]} -ge 2 ]] \
                    || die "read denied: agents namespace is limited to agents/${WORKER:-<unset worker>}/" ;;
            shared) : ;;
            teams)
                [[ -n "${TEAM}" && "${second}" == "${TEAM}" && ${#segs[@]} -ge 2 ]] \
                    || die "read denied: teams namespace is limited to teams/${TEAM:-<unset team>}/" ;;
            agentteams-config)
                [[ "${second}" == "packages" && ${#segs[@]} -ge 3 ]] \
                    || die "read denied: agentteams-config access is limited to agentteams-config/packages/" ;;
            *) die "read denied: unsupported namespace: ${raw}" ;;
        esac
    else
        case "${top}" in
            agents)
                [[ -n "${WORKER}" && "${second}" == "${WORKER}" && ${#segs[@]} -ge 3 ]] \
                    || die "write denied: agents namespace is limited to agents/${WORKER:-<unset worker>}/" ;;
            teams)
                [[ -n "${TEAM}" && "${second}" == "${TEAM}" && ${#segs[@]} -ge 3 ]] \
                    || die "write denied: teams namespace is limited to teams/${TEAM:-<unset team>}/" ;;
            shared)
                [[ "${second}" == "tasks" && -n "${TASK}" && "${segs[2]:-}" == "${TASK}" && ${#segs[@]} -ge 4 ]] \
                    || die "write denied: shared writes are limited to shared/tasks/${TASK:-<unset task>}/" ;;
            *) die "write denied: unsupported namespace: ${raw}" ;;
        esac
    fi
    KEY="${raw}"
}

# mc_retry <mc args...>
# Runs mc, retrying only clearly transient failures. Captures output in MC_OUT
# and the final error text in MC_ERR.
mc_retry() {
    local attempt=1 rc=0 err msg
    while :; do
        err="$(mktemp)"
        if MC_OUT="$(mc "$@" 2>"${err}")"; then
            rm -f "${err}"
            return 0
        else
            rc=$?
        fi
        msg="$(cat "${err}")"
        rm -f "${err}"
        if [[ ${attempt} -lt ${MC_RETRIES} ]] \
            && [[ "${msg}" =~ (5[0-9][0-9]|timed?\ out|timeout|connection\ reset|TLS|temporar|Service\ Unavailable|SlowDown|EOF) ]]; then
            attempt=$((attempt + 1))
            sleep $((attempt - 1))
            continue
        fi
        MC_ERR="$(printf '%s' "${msg}" | tr '\n' ' ' | cut -c1-300)"
        MC_RC="${rc}"
        return 1
    done
}

json_size() {
    printf '%s\n' "$1" | sed -n 's/.*"size"[[:space:]]*:[[:space:]]*\([0-9][0-9]*\).*/\1/p' | head -1
}

# remote_size <full-target> : prints the stored object size in bytes.
remote_size() {
    local target="$1" size
    if ! mc_retry stat --json "${target}"; then
        fail "stat failed for ${KEY}: ${MC_ERR}"
    fi
    size="$(json_size "${MC_OUT}")"
    [[ -n "${size}" ]] || fail "could not determine remote size for ${KEY}"
    printf '%s\n' "${size}"
}

check_locks() {
    local target="$1" dir marker
    dir="$(dirname "${target}")"
    for marker in "${target}.processing" "${dir}/.processing"; do
        if mc stat --json "${marker}" >/dev/null 2>&1; then
            die "write denied: lock marker present: ${marker#"${PREFIX}"/}"
        fi
    done
}

case "${CMD}" in
    ls)
        [[ ${#ARGS[@]} -eq 1 ]] || die "ls takes exactly one key prefix"
        validate_key "${ARGS[0]}" ls
        if ! mc_retry ls "${PREFIX}/${KEY}/"; then
            fail "ls failed for ${KEY}: ${MC_ERR}"
        fi
        printf '%s\n' "${MC_OUT}"
        ;;
    stat)
        [[ ${#ARGS[@]} -eq 1 ]] || die "stat takes exactly one key"
        validate_key "${ARGS[0]}" read
        if ! mc_retry stat "${PREFIX}/${KEY}"; then
            fail "stat failed for ${KEY}: ${MC_ERR}"
        fi
        printf '%s\n' "${MC_OUT}"
        ;;
    get)
        [[ ${#ARGS[@]} -eq 2 ]] || die "get takes <key> <local-file-or-dir>"
        validate_key "${ARGS[0]}" read
        local_dest="${ARGS[1]}"
        if [[ -d "${local_dest}" || "${local_dest}" == */ ]]; then
            local_dest="${local_dest%/}/$(basename "${KEY}")"
        fi
        [[ -d "$(dirname "${local_dest}")" ]] || fail "local directory does not exist: $(dirname "${local_dest}")"
        target="${PREFIX}/${KEY}"
        want_size="$(remote_size "${target}")"
        if ! mc_retry cp "${target}" "${local_dest}"; then
            fail "download failed for ${KEY}: ${MC_ERR}"
        fi
        got_size="$(wc -c < "${local_dest}" | tr -d '[:space:]')"
        if [[ "${got_size}" != "${want_size}" ]]; then
            fail "size mismatch after download: remote ${want_size} bytes, local ${got_size} bytes"
        fi
        printf 'downloaded %s (%s bytes) to %s\n' "${KEY}" "${got_size}" "${local_dest}"
        ;;
    put)
        [[ ${#ARGS[@]} -eq 2 ]] || die "put takes <local-file> <key>"
        src="${ARGS[0]}"
        [[ -f "${src}" ]] || fail "local file does not exist: ${src}"
        validate_key "${ARGS[1]}" write
        size="$(wc -c < "${src}" | tr -d '[:space:]')"
        target="${PREFIX}/${KEY}"
        check_locks "${target}"
        if ! mc_retry cp "${src}" "${target}"; then
            fail "upload failed for ${KEY}: ${MC_ERR}"
        fi
        got_size="$(remote_size "${target}")"
        if [[ "${got_size}" != "${size}" ]]; then
            fail "size mismatch after upload: local ${size} bytes, remote ${got_size} bytes"
        fi
        printf 'uploaded %s (%s bytes) to %s\n' "${src}" "${size}" "${KEY}"
        ;;
esac
