#!/usr/bin/env bash
# 15-minute stress test for gateway forward proxy
# Tests: rate limiting, gate admission, connection pooling, logging
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP_DIR="$(mktemp -d)"
STATE_DIR="$TMP_DIR/state"
RESULTS_DIR="$TMP_DIR/results"
mkdir -p "$STATE_DIR" "$RESULTS_DIR"

PROXY_PID=""
UPSTREAM_PID=""

cleanup() {
  echo ""
  echo "=== CLEANUP ==="
  if [[ -n "$PROXY_PID" ]] && kill -0 "$PROXY_PID" 2>/dev/null; then
    kill "$PROXY_PID" 2>/dev/null || true
    wait "$PROXY_PID" 2>/dev/null || true
  fi
  if [[ -n "$UPSTREAM_PID" ]] && kill -0 "$UPSTREAM_PID" 2>/dev/null; then
    kill "$UPSTREAM_PID" 2>/dev/null || true
    wait "$UPSTREAM_PID" 2>/dev/null || true
  fi
  echo "Results saved to: $RESULTS_DIR"
  echo "Logs saved to: $STATE_DIR"
  rm -rf "$TMP_DIR" 2>/dev/null || true
  exit "${1:-0}"
}

trap 'cleanup $?' EXIT

# --- pick ports ---
pick_port() {
  python - <<'PY'
import socket
sock = socket.socket()
sock.bind(("127.0.0.1", 0))
print(sock.getsockname()[1])
sock.close()
PY
}

UPSTREAM_PORT="$(pick_port)"
PROXY_PORT="$(pick_port)"
UPSTREAM_URL="http://127.0.0.1:${UPSTREAM_PORT}"
PROXY_URL="http://127.0.0.1:${PROXY_PORT}"
CONFIG_PATH="$TMP_DIR/stress-config.json"

echo "=== Gateway Forward 15-Minute Stress Test ==="
echo "Upstream: $UPSTREAM_URL"
echo "Proxy:    $PROXY_URL"
echo "Start:    $(date '+%H:%M:%S')"
echo ""

# --- generate config ---
cat >"$CONFIG_PATH" <<EOF
{
  "listen": {"host": "127.0.0.1", "port": ${PROXY_PORT}},
  "publics": [{"name": "stress-public", "base_url": "${PROXY_URL}"}],
  "upstreams": [{"name": "stress-upstream", "base_url": "${UPSTREAM_URL}", "timeout": 5000000000}],
  "bindings": [{"public": "stress-public", "upstream": "stress-upstream", "path_prefix": "/"}],
  "gate": {"max_active": 16, "max_waiting": 64, "wait": 3000000000},
  "limiter": {"max_buckets": 1024, "idle_ttl": 300000000000, "key_by": ["client_ip", "route"]},
  "policy": {
    "default": {"name": "default", "cost": 1, "capacity": 30, "refill_rate": 5},
    "routes": [
      {"name": "blocked-route", "exact_path": "/blocked", "cost": 0, "capacity": 1, "refill_rate": 0, "block": true, "block_code": 204},
      {"name": "limited-api", "path_prefix": "/api/", "cost": 1, "capacity": 5, "refill_rate": 1},
      {"name": "expensive", "exact_path": "/expensive", "cost": 5, "capacity": 10, "refill_rate": 0.5}
    ]
  },
  "logging": {"directory": "logs"}
}
EOF

# --- start upstream ---
python - "$UPSTREAM_PORT" "$STATE_DIR" <<'PY' >"$STATE_DIR/upstream.log" 2>&1 &
import json, os, sys, time, threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

port = int(sys.argv[1])
state_dir = sys.argv[2]
hits_file = os.path.join(state_dir, "upstream_hits.log")
conn_count = [0]
conn_lock = threading.Lock()

class Handler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        return

    def do_GET(self):
        with conn_lock:
            conn_count[0] += 1
        with open(hits_file, "a") as f:
            f.write(f"{time.time():.3f} {self.path}\n")

        if self.path == "/__ready":
            self.send_response(200); self.end_headers(); self.wfile.write(b"ready"); return
        if self.path == "/ok":
            self.send_response(200)
            self.send_header("Content-Type", "text/plain")
            self.send_header("Content-Length", "2")
            self.end_headers()
            self.wfile.write(b"ok"); return
        if self.path == "/slow":
            time.sleep(0.5)
            self.send_response(200); self.end_headers(); self.wfile.write(b"slow"); return
        if self.path == "/expensive":
            time.sleep(0.1)
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            body = b'{"result":"expensive","active_conns":' + str(conn_count[0]).encode() + b'}'
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body); return
        if self.path.startswith("/api/"):
            self.send_response(200)
            body = json.dumps({"path": self.path, "method": "GET"}).encode()
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body); return
        self.send_response(404); self.end_headers()

server = ThreadingHTTPServer(("127.0.0.1", port), Handler)
server.serve_forever()
PY
UPSTREAM_PID=$!
echo "[OK] Upstream started (pid=$UPSTREAM_PID)"

# --- wait for upstream ---
for i in $(seq 1 50); do
  if curl -fsS "${UPSTREAM_URL}/__ready" >/dev/null 2>&1; then
    echo "[OK] Upstream ready"
    break
  fi
  sleep 0.1
done

# --- start proxy ---
(
  cd "$ROOT_DIR"
  go run ./cmd/proxy -config "$CONFIG_PATH"
) >"$STATE_DIR/proxy.log" 2>&1 &
PROXY_PID=$!
echo "[OK] Proxy started (pid=$PROXY_PID)"

# --- wait for proxy ---
for i in $(seq 1 50); do
  if curl -fsS "${PROXY_URL}/_healthz" >/dev/null 2>&1; then
    echo "[OK] Proxy ready"
    break
  fi
  sleep 0.1
done

# ============================================================
# STRESS TEST LOOP — 15 minutes
# ============================================================
DURATION_SECONDS=$((15 * 60))
START_TIME=$(date +%s)
END_TIME=$((START_TIME + DURATION_SECONDS))
ROUND=0

echo ""
echo "=== STRESS TEST RUNNING ==="
echo "Duration: 15 minutes"
echo "Press Ctrl+C to stop early"
echo ""

# Summary counters
TOTAL_REQUESTS=0
TOTAL_OK=0
TOTAL_429=0
TOTAL_502=0
TOTAL_204=0
TOTAL_409=0
TOTAL_OTHER=0

while [[ $(date +%s) -lt $END_TIME ]]; do
  ROUND=$((ROUND + 1))
  NOW=$(date +%s)
  ELAPSED=$((NOW - START_TIME))
  REMAINING=$((END_TIME - NOW))

  # --- Batch 1: Normal requests (should pass rate limit) ---
  for i in $(seq 1 3); do
    STATUS=$(curl -sS -o /dev/null -w '%{http_code}' "${PROXY_URL}/ok" 2>/dev/null || echo "000")
    TOTAL_REQUESTS=$((TOTAL_REQUESTS + 1))
    case $STATUS in
      200) TOTAL_OK=$((TOTAL_OK + 1)) ;;
      429) TOTAL_429=$((TOTAL_429 + 1)) ;;
      502) TOTAL_502=$((TOTAL_502 + 1)) ;;
      *)   TOTAL_OTHER=$((TOTAL_OTHER + 1)) ;;
    esac
  done

  # --- Batch 2: API requests (tight rate limit: capacity=5, refill=1/s) ---
  for i in $(seq 1 4); do
    STATUS=$(curl -sS -o /dev/null -w '%{http_code}' "${PROXY_URL}/api/test${i}" 2>/dev/null || echo "000")
    TOTAL_REQUESTS=$((TOTAL_REQUESTS + 1))
    case $STATUS in
      200) TOTAL_OK=$((TOTAL_OK + 1)) ;;
      429) TOTAL_429=$((TOTAL_429 + 1)) ;;
      502) TOTAL_502=$((TOTAL_502 + 1)) ;;
      *)   TOTAL_OTHER=$((TOTAL_OTHER + 1)) ;;
    esac
  done

  # --- Batch 3: Expensive requests (cost=5, capacity=10, refill=0.5/s) ---
  for i in $(seq 1 2); do
    STATUS=$(curl -sS -o /dev/null -w '%{http_code}' "${PROXY_URL}/expensive" 2>/dev/null || echo "000")
    TOTAL_REQUESTS=$((TOTAL_REQUESTS + 1))
    case $STATUS in
      200) TOTAL_OK=$((TOTAL_OK + 1)) ;;
      429) TOTAL_429=$((TOTAL_429 + 1)) ;;
      502) TOTAL_502=$((TOTAL_502 + 1)) ;;
      *)   TOTAL_OTHER=$((TOTAL_OTHER + 1)) ;;
    esac
  done

  # --- Batch 4: Blocked route (should always return 204) ---
  STATUS=$(curl -sS -o /dev/null -w '%{http_code}' "${PROXY_URL}/blocked" 2>/dev/null || echo "000")
  TOTAL_REQUESTS=$((TOTAL_REQUESTS + 1))
  case $STATUS in
    204) TOTAL_204=$((TOTAL_204 + 1)) ;;
    429) TOTAL_429=$((TOTAL_429 + 1)) ;;
    *)   TOTAL_OTHER=$((TOTAL_OTHER + 1)) ;;
  esac

  # --- Every 30 seconds: print metrics snapshot ---
  if [[ $((ROUND % 6)) -eq 0 ]]; then
    METRICS=$(curl -sS "${PROXY_URL}/_metrics" 2>/dev/null || echo "metrics_unavailable")
    BLOCKED=$(echo "$METRICS" | grep "blocked_total" | awk '{print $2}' || echo "?")
    LIMITED=$(echo "$METRICS" | grep "rate_limited_total" | awk '{print $2}' || echo "?")
    FORWARDED=$(echo "$METRICS" | grep "upstream_forwarded_total" | awk '{print $2}' || echo "?")
    GATE_REJ=$(echo "$METRICS" | grep "gate_rejected_total" | awk '{print $2}' || echo "?")
    ERRORS=$(echo "$METRICS" | grep "upstream_errors_total" | awk '{print $2}' || echo "?")
    printf "[%s] elapsed=%4ds remain=%4ds | ok=%-6d 429=%-5d 204=%-5d | metrics: blocked=%s limited=%s forwarded=%s gate_rej=%s errors=%s\n" \
      "$(date '+%H:%M:%S')" "$ELAPSED" "$REMAINING" "$TOTAL_OK" "$TOTAL_429" "$TOTAL_204" \
      "$BLOCKED" "$LIMITED" "$FORWARDED" "$GATE_REJ" "$ERRORS"
  fi

  sleep 5
done

# ============================================================
# FINAL REPORT
# ============================================================
echo ""
echo "=============================================="
echo "        15-MINUTE STRESS TEST COMPLETE"
echo "=============================================="
echo ""

# Final metrics
FINAL_METRICS=$(curl -sS "${PROXY_URL}/_metrics" 2>/dev/null || echo "")
echo "--- Final /_metrics ---"
echo "$FINAL_METRICS"
echo ""

# Request summary
echo "--- Request Summary ---"
echo "Total requests:    $TOTAL_REQUESTS"
echo "200 OK:            $TOTAL_OK"
echo "429 Rate Limited:  $TOTAL_429"
echo "204 Blocked:        $TOTAL_204"
echo "502 Bad Gateway:   $TOTAL_502"
echo "409 Superseded:    $TOTAL_409"
echo "Other:             $TOTAL_OTHER"

if [[ $TOTAL_REQUESTS -gt 0 ]]; then
  echo ""
  echo "Rate-limited %:    $(python -c "print(round($TOTAL_429 / $TOTAL_REQUESTS * 100, 1))")%"
  echo "Success %:         $(python -c "print(round($TOTAL_OK / $TOTAL_REQUESTS * 100, 1))")%"
fi

# Upstream hits
UPSTREAM_HITS=$(wc -l < "$STATE_DIR/upstream_hits.log" 2>/dev/null || echo "0")
echo ""
echo "--- Upstream ---"
echo "Total upstream hits: $UPSTREAM_HITS"

# Log check
echo ""
echo "--- Proxy Logs ---"
if [[ -d "$ROOT_DIR/logs/gateway" ]]; then
  LOG_FILE=$(ls -t "$ROOT_DIR/logs/gateway"/*.log 2>/dev/null | head -1 || echo "")
  if [[ -n "$LOG_FILE" ]]; then
    LOG_LINES=$(wc -l < "$LOG_FILE" 2>/dev/null || echo "0")
    echo "Log file: $LOG_FILE"
    echo "Log lines: $LOG_LINES"
    echo ""
    echo "Last 20 log lines:"
    tail -20 "$LOG_FILE" 2>/dev/null || echo "(log file empty or unreadable)"
  else
    echo "No log file found in logs/gateway/"
  fi
else
  echo "logs/gateway/ directory not found"
fi

# Connection pool analysis
echo ""
echo "--- Connection Pool Analysis ---"
echo "Gate config: max_active=16, max_waiting=64"
echo "Limiter: max_buckets=1024, idle_ttl=5min"
echo ""
echo "Key observations:"
echo "  1. Rate-limited requests (429) should NOT reach upstream"
echo "  2. Blocked requests (204) should NOT reach upstream"
echo "  3. Gate rejects (409/503) should NOT reach upstream"
echo "  4. Upstream hits should be <= forwarded_total in metrics"
echo "  5. Each upstream connection should be reused (HTTP Keep-Alive)"

FORWARDED_VAL=$(echo "$FINAL_METRICS" | grep "upstream_forwarded_total" | awk '{print $2}' || echo "0")
echo ""
echo "  forwarded_total (metrics): $FORWARDED_VAL"
echo "  upstream hits (counted):   $UPSTREAM_HITS"
echo "  Difference (forwarded - hits): $((FORWARDED_VAL - UPSTREAM_HITS))"

# Check for errors in proxy log
if [[ -n "${LOG_FILE:-}" ]] && [[ -f "$LOG_FILE" ]]; then
  ERROR_COUNT=$(grep -c "err=" "$LOG_FILE" 2>/dev/null || echo "0")
  echo ""
  echo "  Proxy errors in log: $ERROR_COUNT"
fi

echo ""
echo "=============================================="
echo "Test finished at $(date '+%H:%M:%S')"
echo "=============================================="

# Save results
echo "$FINAL_METRICS" > "$RESULTS_DIR/final-metrics.txt"
echo "total=$TOTAL_REQUESTS ok=$TOTAL_OK rate_limited=$TOTAL_429 blocked=$TOTAL_204 bad_gateway=$TOTAL_502 superseded=$TOTAL_409 other=$TOTAL_OTHER" > "$RESULTS_DIR/summary.txt"
