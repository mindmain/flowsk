#!/usr/bin/env bash
# ==============================================================================
# Flowsk Docker Compose PostgreSQL 17 End-to-End Test Harness
# ==============================================================================
# Starts an isolated `flowsk` + `postgres:17-alpine` Docker Compose stack on
# free localhost ports with an ephemeral random FLOWSK_AUTH_TOKEN, runs both:
#   1. TestLivePostgresIntegration (./internal/adapter/db/postgres/...)
#   2. TestDockerComposePostgresE2E (./internal/app/...)
# and guarantees full container, network, and volume teardown on exit.
# ==============================================================================

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

if ! command -v docker >/dev/null 2>&1; then
  echo "[e2e-postgres] ERROR: docker CLI not found in PATH" >&2
  exit 1
fi

if ! docker compose version >/dev/null 2>&1; then
  echo "[e2e-postgres] ERROR: docker compose v2+ is required" >&2
  exit 1
fi

is_port_free() {
  local port="$1"
  if command -v python3 >/dev/null 2>&1; then
    python3 - "$port" <<'PY'
import socket, sys
port = int(sys.argv[1])
s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
try:
    s.bind(("127.0.0.1", port))
except OSError:
    sys.exit(1)
finally:
    s.close()
PY
    return $?
  elif command -v nc >/dev/null 2>&1; then
    ! nc -z 127.0.0.1 "$port" >/dev/null 2>&1
    return $?
  fi
  return 0
}

pick_ephemeral_port() {
  if command -v python3 >/dev/null 2>&1; then
    python3 - <<'PY'
import socket
s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
s.bind(("127.0.0.1", 0))
print(s.getsockname()[1])
s.close()
PY
    return 0
  fi
  echo "[e2e-postgres] ERROR: python3 is required to allocate free ephemeral TCP ports" >&2
  exit 1
}

select_port() {
  local env_val="$1"
  local preferred="$2"
  local avoid="${3:-0}"

  if [[ -n "$env_val" ]]; then
    echo "$env_val"
    return 0
  fi
  if [[ "$preferred" != "$avoid" ]] && is_port_free "$preferred"; then
    echo "$preferred"
    return 0
  fi
  while true; do
    local candidate
    candidate="$(pick_ephemeral_port)"
    if [[ "$candidate" != "$avoid" ]]; then
      echo "$candidate"
      return 0
    fi
  done
}

generate_token() {
  if [[ -n "${FLOWSK_AUTH_TOKEN:-}" ]]; then
    echo "$FLOWSK_AUTH_TOKEN"
    return 0
  fi
  if command -v openssl >/dev/null 2>&1; then
    openssl rand -hex 16
    return 0
  fi
  if command -v python3 >/dev/null 2>&1; then
    python3 -c 'import secrets; print(secrets.token_hex(16))'
    return 0
  fi
  printf 'flowsk-e2e-%s-%s\n' "$$" "$(date +%s)"
}

STACK_PREFIX="${FLOWSK_STACK_PREFIX:-flowsk-e2e-$$}"
FLOWSK_PORT="$(select_port "${FLOWSK_PORT:-}" 18080 0)"
PG_PORT="$(select_port "${POSTGRES_PORT:-}" 15432 "$FLOWSK_PORT")"
AUTH_TOKEN="$(generate_token)"
PG_DSN="postgres://flowsk:flowsk@127.0.0.1:${PG_PORT}/flowsk?sslmode=disable"
SERVER_URL="http://127.0.0.1:${FLOWSK_PORT}"

compose_cmd() {
  FLOWSK_STACK_PREFIX="$STACK_PREFIX" \
  COMPOSE_PROJECT_NAME="$STACK_PREFIX" \
  FLOWSK_PORT="$FLOWSK_PORT" \
  POSTGRES_PORT="$PG_PORT" \
  FLOWSK_AUTH_TOKEN="$AUTH_TOKEN" \
  FLOWSK_DB_DRIVER="postgres" \
  FLOWSK_DB_DSN="postgres://flowsk:flowsk@postgres:5432/flowsk?sslmode=disable" \
  docker compose --profile postgres "$@"
}

cleanup() {
  local rc=$?
  trap - EXIT INT TERM
  if [[ "$rc" -ne 0 ]]; then
    echo "[e2e-postgres] Failure detected (exit=$rc); dumping last 100 log lines..." >&2
    compose_cmd logs --tail=100 >&2 || true
  fi
  echo "[e2e-postgres] Tearing down isolated stack '${STACK_PREFIX}' (containers, networks, volumes)..."
  compose_cmd down -v --remove-orphans >/dev/null 2>&1 || compose_cmd down -v --remove-orphans || true
  exit "$rc"
}
trap cleanup EXIT INT TERM

echo "[e2e-postgres] Starting isolated stack '${STACK_PREFIX}'"
echo "[e2e-postgres]   Flowsk Server : ${SERVER_URL}"
echo "[e2e-postgres]   PostgreSQL 17 : 127.0.0.1:${PG_PORT}"

compose_cmd up -d --build --wait

echo "[e2e-postgres] Running TestLivePostgresIntegration against PostgreSQL 17..."
CGO_ENABLED=1 \
FLOWSK_TEST_POSTGRES_DSN="$PG_DSN" \
go test -race -count=1 -v -run '^TestLivePostgresIntegration$' ./internal/adapter/db/postgres/...

echo "[e2e-postgres] Running TestDockerComposePostgresE2E against ${SERVER_URL}..."
CGO_ENABLED=1 \
FLOWSK_E2E_SERVER_URL="$SERVER_URL" \
FLOWSK_E2E_AUTH_TOKEN="$AUTH_TOKEN" \
FLOWSK_E2E_POSTGRES_DSN="$PG_DSN" \
go test -race -count=1 -v -run '^TestDockerComposePostgresE2E$' ./internal/app/...

echo "[e2e-postgres] ALL CHECKS PASSED (TestLivePostgresIntegration + TestDockerComposePostgresE2E)."
