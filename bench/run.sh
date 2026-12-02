#!/usr/bin/env bash
# Throughput benchmark: N concurrent runs against 1, 2 and 4 workers.
#
# Starts its own throwaway Redis, queue, engine and workers on private
# ports (nothing on 6379/8080/8000 is touched), uses the worker's stub
# LLM provider with a fixed simulated latency so results don't depend on
# an API key or rate limits, and prints a markdown table.
#
#   ./bench/run.sh                      # defaults below
#   RUNS=100 STUB_LATENCY=200ms ./bench/run.sh
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
RUNS="${RUNS:-40}"
STUB_LATENCY="${STUB_LATENCY:-100ms}"
POLL_INTERVAL="${POLL_INTERVAL:-50ms}"
WORKER_COUNTS="${WORKER_COUNTS:-1 2 4}"
REDIS_PORT=6391 QUEUE_PORT=8091 ENGINE_PORT=8092

for port in "$REDIS_PORT" "$QUEUE_PORT" "$ENGINE_PORT"; do
  if lsof -iTCP:"$port" -sTCP:LISTEN >/dev/null 2>&1; then
    echo "port $port is already in use; refusing to benchmark a stale stack" >&2; exit 1
  fi
done

TMP="$(mktemp -d)"
PIDS=()
cleanup() {
  for p in "${PIDS[@]:-}"; do kill "$p" 2>/dev/null || true; done
  # KEEP_LOGS=<dir> copies the service logs out before they're deleted, for debugging.
  if [ -n "${KEEP_LOGS:-}" ]; then cp "$TMP"/*.log "$KEEP_LOGS"/ 2>/dev/null || true; fi
  rm -rf "$TMP"
}
trap cleanup EXIT

(cd "$ROOT/queue"  && go build -o "$TMP/queue"  ./cmd)
(cd "$ROOT/engine" && go build -o "$TMP/engine" ./cmd)
(cd "$ROOT/worker" && go build -o "$TMP/worker" ./cmd)
(cd "$ROOT/bench"  && go build -o "$TMP/bench"  .)

echo "| workers | runs | elapsed (s) | runs/s | p50 latency (s) | p95 latency (s) | failed |"
echo "|---|---|---|---|---|---|---|"

for W in $WORKER_COUNTS; do
  # Fresh Redis per configuration so no run leaks state into the next.
  redis-server --port "$REDIS_PORT" --dir "$TMP" --save "" --appendonly no >"$TMP/redis.log" 2>&1 &
  REDIS=$!; PIDS=("$REDIS")
  until redis-cli -p "$REDIS_PORT" ping >/dev/null 2>&1; do sleep 0.1; done

  "$TMP/queue" -mode api -port "$QUEUE_PORT" -redis "redis://localhost:$REDIS_PORT" >"$TMP/queue.log" 2>&1 & PIDS+=($!)
  (cd "$ROOT/engine" && exec "$TMP/engine" -port "$ENGINE_PORT" -agents agents \
      -queue "http://localhost:$QUEUE_PORT" -redis "redis://localhost:$REDIS_PORT" >"$TMP/engine.log" 2>&1) & PIDS+=($!)
  for _ in $(seq "$W"); do
    (cd "$ROOT/worker" && exec "$TMP/worker" -queue "http://localhost:$QUEUE_PORT" -engine "http://localhost:$ENGINE_PORT" \
        -llm-provider stub -stub-latency "$STUB_LATENCY" -poll-interval "$POLL_INTERVAL" >"$TMP/worker.$W.log" 2>&1) & PIDS+=($!)
  done
  until curl -fs "http://localhost:$ENGINE_PORT/runs" >/dev/null 2>&1; do sleep 0.1; done

  JSON="$("$TMP/bench" -engine "http://localhost:$ENGINE_PORT" -n "$RUNS")"
  python3 - "$W" "$JSON" <<'PY'
import json, sys
w, r = sys.argv[1], json.loads(sys.argv[2])
print(f"| {w} | {r['runs']} | {r['elapsed_sec']:.2f} | {r['runs_per_sec']:.2f} | {r['p50_sec']:.2f} | {r['p95_sec']:.2f} | {r['failed']} |")
PY

  for p in "${PIDS[@]}"; do kill "$p" 2>/dev/null || true; done
  wait 2>/dev/null || true
  PIDS=()
done

echo
echo "_Stack: ${RUNS} concurrent 3-step runs (tool -> llm -> tool), stub LLM latency ${STUB_LATENCY}, worker poll interval ${POLL_INTERVAL}, $(uname -m) $(uname -s), local Redis._"
