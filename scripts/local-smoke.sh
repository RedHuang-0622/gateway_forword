#!/usr/bin/env bash

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP_DIR="$(mktemp -d)"
STATE_DIR="$TMP_DIR/state"
mkdir -p "$STATE_DIR"

PROXY_PID=""
UPSTREAM_PID=""

cleanup() {
  local exit_code=$?
  if [[ -n "$PROXY_PID" ]] && kill -0 "$PROXY_PID" 2>/dev/null; then
    kill "$PROXY_PID" 2>/dev/null || true
    wait "$PROXY_PID" 2>/dev/null || true
  fi
  if [[ -n "$UPSTREAM_PID" ]] && kill -0 "$UPSTREAM_PID" 2>/dev/null; then
    kill "$UPSTREAM_PID" 2>/dev/null || true
    wait "$UPSTREAM_PID" 2>/dev/null || true
  fi
  rm -rf "$TMP_DIR"
  exit "$exit_code"
}

trap cleanup EXIT

require_cmd() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "missing required command: $1" >&2
    exit 1
  fi
}

require_cmd curl
require_cmd go
require_cmd python3

pick_port() {
  python3 - <<'PY'
import socket
sock = socket.socket()
sock.bind(("127.0.0.1", 0))
print(sock.getsockname()[1])
sock.close()
PY
}

wait_for_http() {
  local url=$1
  local attempts=${2:-100}
  local delay=${3:-0.05}
  local i
  for ((i = 0; i < attempts; i++)); do
    if curl -fsS "$url" >/dev/null 2>&1; then
      return 0
    fi
    sleep "$delay"
  done
  echo "service did not become ready: $url" >&2
  return 1
}

assert_eq() {
  local expected=$1
  local actual=$2
  local message=$3
  if [[ "$expected" != "$actual" ]]; then
    echo "assert failed: $message" >&2
    echo "expected: $expected" >&2
    echo "actual:   $actual" >&2
    exit 1
  fi
}

assert_file_contains_exact_line() {
  local needle=$1
  local file=$2
  if ! grep -Fx "$needle" "$file" >/dev/null 2>&1; then
    echo "assert failed: missing line '$needle' in $file" >&2
    cat "$file" >&2
    exit 1
  fi
}

UPSTREAM_PORT="$(pick_port)"
PROXY_PORT="$(pick_port)"
UPSTREAM_URL="http://127.0.0.1:${UPSTREAM_PORT}"
PROXY_URL="http://127.0.0.1:${PROXY_PORT}"
CONFIG_PATH="$TMP_DIR/smoke-config.json"
UPSTREAM_LOG="$TMP_DIR/upstream.log"
PROXY_LOG="$TMP_DIR/proxy.log"
HITS_LOG="$STATE_DIR/hits.log"

cat >"$CONFIG_PATH" <<EOF
{
  "listen": {
    "host": "127.0.0.1",
    "port": ${PROXY_PORT}
  },
  "public": {
    "base_url": "${PROXY_URL}"
  },
  "upstream": {
    "base_url": "${UPSTREAM_URL}",
    "timeout": 1000000000
  },
  "gate": {
    "max_active": 1,
    "max_waiting": 2,
    "wait": 2000000000
  },
  "limiter": {
    "max_buckets": 128,
    "idle_ttl": 300000000000,
    "key_by": ["client_ip", "route"]
  },
  "policy": {
    "default": {
      "name": "default",
      "cost": 1,
      "capacity": 100,
      "refill_rate": 0
    },
    "routes": [
      {
        "name": "block",
        "exact_path": "/blocked",
        "cost": 0,
        "capacity": 1,
        "refill_rate": 0,
        "block": true,
        "block_code": 204
      },
      {
        "name": "limited",
        "exact_path": "/limited",
        "cost": 1,
        "capacity": 1,
        "refill_rate": 0
      }
    ]
  }
}
EOF

python3 - "$UPSTREAM_PORT" "$STATE_DIR" <<'PY' >"$UPSTREAM_LOG" 2>&1 &
import json
import os
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

port = int(sys.argv[1])
state_dir = sys.argv[2]
hits_log = os.path.join(state_dir, "hits.log")
release_file = os.path.join(state_dir, "release-hold")

class Handler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        return

    def _record_hit(self):
        with open(hits_log, "a", encoding="utf-8") as fh:
            fh.write(self.path + "\n")

    def do_GET(self):
        self._record_hit()

        if self.path == "/__ready":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"ready")
            return

        if self.path == "/ok":
            body = json.dumps({
                "host": self.headers.get("Host", ""),
                "x_forwarded_host": self.headers.get("X-Forwarded-Host", ""),
                "x_forwarded_proto": self.headers.get("X-Forwarded-Proto", ""),
            }).encode("utf-8")
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return

        if self.path == "/redirect":
            self.send_response(302)
            self.send_header("Location", f"http://127.0.0.1:{port}/ok")
            self.end_headers()
            return

        if self.path == "/limited":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"limited")
            return

        if self.path == "/slow":
            import time
            time.sleep(1.2)
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"slow")
            return

        if self.path == "/hold":
            while not os.path.exists(release_file):
                pass
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"held")
            return

        if self.path == "/newest":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"newest")
            return

        if self.path == "/older":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"older")
            return

        self.send_response(404)
        self.end_headers()

server = ThreadingHTTPServer(("127.0.0.1", port), Handler)
server.serve_forever()
PY
UPSTREAM_PID=$!

wait_for_http "${UPSTREAM_URL}/__ready"

(
  cd "$ROOT_DIR"
  go run ./cmd/proxy -config "$CONFIG_PATH"
) >"$PROXY_LOG" 2>&1 &
PROXY_PID=$!

wait_for_http "${PROXY_URL}/ok"

body_file="$TMP_DIR/ok.body"
status="$(curl -sS -o "$body_file" -w '%{http_code}' "${PROXY_URL}/ok")"
assert_eq "200" "$status" "forward request should succeed"

host_json="$(python3 - "$body_file" <<'PY'
import json
import sys
with open(sys.argv[1], "r", encoding="utf-8") as fh:
    data = json.load(fh)
print(data["host"])
print(data["x_forwarded_host"])
print(data["x_forwarded_proto"])
PY
)"
host="$(printf '%s\n' "$host_json" | sed -n '1p')"
xfh="$(printf '%s\n' "$host_json" | sed -n '2p')"
xfp="$(printf '%s\n' "$host_json" | sed -n '3p')"
assert_eq "127.0.0.1:${UPSTREAM_PORT}" "$host" "upstream should see upstream Host by default"
assert_eq "127.0.0.1:${PROXY_PORT}" "$xfh" "upstream should see X-Forwarded-Host"
assert_eq "http" "$xfp" "upstream should see X-Forwarded-Proto"

status="$(curl -sS -o "$TMP_DIR/health.body" -w '%{http_code}' "${PROXY_URL}/_healthz")"
assert_eq "200" "$status" "health endpoint should succeed"
assert_eq "ok" "$(tr -d '\n' < "$TMP_DIR/health.body")" "health body mismatch"

status="$(curl -sS -o "$TMP_DIR/ready.body" -w '%{http_code}' "${PROXY_URL}/_readyz")"
assert_eq "200" "$status" "readiness endpoint should succeed"
assert_eq "ready" "$(tr -d '\n' < "$TMP_DIR/ready.body")" "readiness body mismatch"

headers_file="$TMP_DIR/redirect.headers"
status="$(curl -sS -o /dev/null -D "$headers_file" -w '%{http_code}' "${PROXY_URL}/redirect")"
assert_eq "302" "$status" "redirect should be preserved"
location="$(awk 'BEGIN{IGNORECASE=1} /^Location:/ {print $2}' "$headers_file" | tr -d '\r')"
assert_eq "${PROXY_URL}/ok" "$location" "redirect location should be rewritten"

status="$(curl -sS -o "$TMP_DIR/blocked.body" -w '%{http_code}' "${PROXY_URL}/blocked")"
assert_eq "204" "$status" "blocked route should return configured code"

status="$(curl -sS -o "$TMP_DIR/limited1.body" -w '%{http_code}' "${PROXY_URL}/limited")"
assert_eq "200" "$status" "first limited request should pass"
status="$(curl -sS -o "$TMP_DIR/limited2.body" -w '%{http_code}' "${PROXY_URL}/limited")"
assert_eq "429" "$status" "second limited request should be rate limited"

status="$(curl -sS -o "$TMP_DIR/slow.body" -w '%{http_code}' "${PROXY_URL}/slow")"
assert_eq "502" "$status" "slow upstream should hit proxy timeout"
assert_eq "Bad Gateway" "$(tr -d '\n' < "$TMP_DIR/slow.body")" "slow upstream body mismatch"

curl -sS -o "$TMP_DIR/hold.body" -w '%{http_code}' "${PROXY_URL}/hold" >"$TMP_DIR/hold.status" &
hold_pid=$!

for _ in $(seq 1 100); do
  if [[ -f "$HITS_LOG" ]] && grep -Fx "/hold" "$HITS_LOG" >/dev/null 2>&1; then
    break
  fi
  sleep 0.02
done

curl -sS -o "$TMP_DIR/older.body" -w '%{http_code}' "${PROXY_URL}/older" >"$TMP_DIR/older.status" &
older_pid=$!
sleep 0.05
curl -sS -o "$TMP_DIR/newest.body" -w '%{http_code}' "${PROXY_URL}/newest" >"$TMP_DIR/newest.status" &
newest_pid=$!
sleep 0.05
touch "$STATE_DIR/release-hold"

wait "$hold_pid"
wait "$older_pid"
wait "$newest_pid"

assert_eq "200" "$(cat "$TMP_DIR/hold.status")" "held request should finish after release"
assert_eq "held" "$(cat "$TMP_DIR/hold.body")" "held request body mismatch"
assert_eq "409" "$(cat "$TMP_DIR/older.status")" "older waiter should be superseded"
assert_eq "Request superseded by a newer request" "$(tr -d '\n' < "$TMP_DIR/older.body")" "older waiter body mismatch"
assert_eq "200" "$(cat "$TMP_DIR/newest.status")" "newest waiter should run next"
assert_eq "newest" "$(cat "$TMP_DIR/newest.body")" "newest request body mismatch"

assert_file_contains_exact_line "/hold" "$HITS_LOG"
assert_file_contains_exact_line "/newest" "$HITS_LOG"
if grep -Fx "/older" "$HITS_LOG" >/dev/null 2>&1; then
  echo "assert failed: older waiter should not reach upstream" >&2
  cat "$HITS_LOG" >&2
  exit 1
fi

status="$(curl -sS -o "$TMP_DIR/metrics.body" -w '%{http_code}' "${PROXY_URL}/_metrics")"
assert_eq "200" "$status" "metrics endpoint should succeed"
assert_file_contains_exact_line "go_http_forward_build_info 1" "$TMP_DIR/metrics.body"
assert_file_contains_exact_line "go_http_forward_blocked_total 1" "$TMP_DIR/metrics.body"
assert_file_contains_exact_line "go_http_forward_rate_limited_total 1" "$TMP_DIR/metrics.body"
assert_file_contains_exact_line "go_http_forward_upstream_errors_total 1" "$TMP_DIR/metrics.body"
assert_file_contains_exact_line "go_http_forward_gate_rejected_total 1" "$TMP_DIR/metrics.body"

echo "local smoke passed"
