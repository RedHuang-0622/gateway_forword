#!/usr/bin/env bash

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CONFIG_PATH="${1:-$ROOT_DIR/examples/gitlab-192.168.0.200-114514.json}"
MAX_SECONDS="${MAX_SECONDS:-1800}"

require_cmd() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "missing required command: $1" >&2
    exit 1
  fi
}

require_cmd go
require_cmd timeout
require_cmd curl

if [[ ! -f "$CONFIG_PATH" ]]; then
  echo "config not found: $CONFIG_PATH" >&2
  exit 1
fi

PROXY_PID=""
TIMEOUT_PID=""

cleanup() {
  local exit_code=$?
  if [[ -n "$TIMEOUT_PID" ]] && kill -0 "$TIMEOUT_PID" 2>/dev/null; then
    kill "$TIMEOUT_PID" 2>/dev/null || true
    wait "$TIMEOUT_PID" 2>/dev/null || true
  fi
  if [[ -n "$PROXY_PID" ]] && kill -0 "$PROXY_PID" 2>/dev/null; then
    kill "$PROXY_PID" 2>/dev/null || true
    wait "$PROXY_PID" 2>/dev/null || true
  fi
  exit "$exit_code"
}

trap cleanup EXIT INT TERM

cd "$ROOT_DIR"

echo "starting proxy with config: $CONFIG_PATH"
echo "max runtime: ${MAX_SECONDS}s"

timeout "$MAX_SECONDS" go run ./cmd/proxy -config "$CONFIG_PATH" &
TIMEOUT_PID=$!

sleep 1

if ! kill -0 "$TIMEOUT_PID" 2>/dev/null; then
  wait "$TIMEOUT_PID"
fi

PROXY_PID="$(pgrep -P "$TIMEOUT_PID" -f '/tmp/go-build.*/exe/proxy|go run ./cmd/proxy' | tail -n 1 || true)"

echo "timeout wrapper pid: $TIMEOUT_PID"
if [[ -n "$PROXY_PID" ]]; then
  echo "proxy pid: $PROXY_PID"
fi

wait "$TIMEOUT_PID"
