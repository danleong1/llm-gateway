#!/usr/bin/env bash
# Runs the k6 load tests against the compose stack and writes summaries to
# loadtest/results/. Usage:
#
#   ./loadtest/run.sh                 # overhead, failover, ratelimit
#   ./loadtest/run.sh overhead        # one test: overhead | failover | ablation | host | ratelimit
#
# Environment: RATES, STAGE (overhead), RATE, DURATION (failover),
# N, R, BUDGET_N, RUNS (ratelimit), LABEL (result-name suffix for overhead and
# ratelimit). See loadtest/README.md.
set -euo pipefail

cd "$(dirname "$0")/.."
RESULTS_DIR=${RESULTS_DIR:-loadtest/results}
export RESULTS_DIR
mkdir -p "$RESULTS_DIR"
COMPOSE=(docker compose -f deploy/docker-compose.yml)
TIMES="$RESULTS_DIR/runs.log"
status=0

utc() { date -u +%Y-%m-%dT%H:%M:%SZ; }

# k6 exits non-zero when a threshold fails; record it and keep going.
run_k6() {
  local label=$1
  shift
  local start end rc=0
  start=$(utc)
  k6 run --quiet --summary-export "$RESULTS_DIR/$label.k6-summary.json" "$@" || rc=$?
  end=$(utc)
  echo "$label  $start  $end  exit=$rc" | tee -a "$TIMES"
  [[ $rc -eq 0 ]] || status=1
}

redis_cli() { "${COMPOSE[@]}" exec -T redis redis-cli "$@"; }

# Deletes the Redis keys matching a pattern (bucket or budget state of one team).
redis_del() {
  local keys
  keys=$(redis_cli --scan --pattern "$1")
  if [[ -n $keys ]]; then
    # shellcheck disable=SC2086 # one key per word; keys contain no spaces
    redis_cli DEL $keys >/dev/null
  fi
}

overhead() {
  run_k6 "overhead${LABEL:+-$LABEL}" loadtest/overhead.js
}

failover() {
  local variant since
  for variant in partial down; do
    if [[ $variant == down ]]; then
      # Start `down` in a fresh breaker window, as the recorded runs did: with
      # a tumbling window, right after `partial` the breaker needed hundreds
      # more failures to reach 50% (`host` measures both; docs/BENCHMARKS.md).
      sleep 35
    fi
    since=$(utc)
    run_k6 "failover-$variant" -e VARIANT=$variant loadtest/failover.js
    echo "failover-$variant: breaker transitions on gateway 1: $(
      "${COMPOSE[@]}" logs --no-log-prefix --since "$since" gateway 2>/dev/null |
        grep '"circuit breaker state changed"' | sed -E 's/.*"target":"([^"]*)","state":"([a-z_]*)".*/\1=\2/' | paste -sd' ' -
    )" | tee -a "$TIMES"
  done
}

# Failover again, against a gateway run on the host with the circuit breaker
# (and then also the retry budget) disabled, to isolate what each one does.
ablation() {
  local tmp bin pid cfg
  tmp=$(mktemp -d)
  bin=$tmp/gateway
  go build -o "$bin" ./cmd/gateway
  for cfg in no-breaker no-breaker-no-retry-budget; do
    # One access-log line per request: too big to keep in results/.
    "$bin" -config "loadtest/ablation/$cfg.yaml" >"$tmp/$cfg.log" 2>&1 &
    pid=$!
    for _ in $(seq 1 50); do curl -fs localhost:8082/readyz >/dev/null && break || sleep 0.2; done
    if [[ $cfg == no-breaker ]]; then
      # The retry budget caps retries at ~20% of requests.
      run_k6 "failover-partial-$cfg" -e GW1=http://localhost:8082 -e LABEL=$cfg -e VARIANT=partial \
        -e MIN_SUCCESS=0.85 -e MAX_ATTEMPTS=1.25 loadtest/failover.js
      run_k6 "failover-down-$cfg" -e GW1=http://localhost:8082 -e LABEL=$cfg -e VARIANT=down \
        -e MIN_SUCCESS=0.1 -e MAX_ATTEMPTS=1.25 loadtest/failover.js
    else
      # Without it every failure is retried: amplification follows the error rate.
      run_k6 "failover-partial-$cfg" -e GW1=http://localhost:8082 -e LABEL=$cfg -e VARIANT=partial \
        -e MIN_SUCCESS=0.99 -e MIN_ATTEMPTS=1.25 -e MAX_ATTEMPTS=1.4 loadtest/failover.js
      run_k6 "failover-down-$cfg" -e GW1=http://localhost:8082 -e LABEL=$cfg -e VARIANT=down \
        -e MIN_SUCCESS=0.99 -e MIN_ATTEMPTS=1.95 -e MAX_ATTEMPTS=2.0 loadtest/failover.js
    fi
    kill "$pid"
    wait "$pid" 2>/dev/null || true
  done
}

# Failover against a build of the working tree on the host (:8082) with the
# shipped settings (loadtest/host/shipped.yaml), including `down` straight after
# `partial`, then a slow primary under priority, least_latency and hedge_after
# routes. Results get a -v2 suffix, next to the compose-stack runs they repeat.
host() {
  local tmp bin pid cfg
  local gw=(-e GW1=http://localhost:8082)
  tmp=$(mktemp -d)
  bin=$tmp/gateway
  go build -o "$bin" ./cmd/gateway
  for cfg in shipped least-latency hedge; do
    "$bin" -config "loadtest/host/$cfg.yaml" >"$tmp/$cfg.log" 2>&1 &
    pid=$!
    for _ in $(seq 1 50); do curl -fs localhost:8082/readyz >/dev/null && break || sleep 0.2; done
    case $cfg in
      shipped)
        # Each primary failure fails over to mock-b without spending a retry:
        # ~1.3 attempts per request at 30% errors.
        run_k6 failover-partial-v2 "${gw[@]}" -e LABEL=v2 -e VARIANT=partial \
          -e MIN_SUCCESS=0.99 -e MAX_ATTEMPTS=1.35 loadtest/failover.js
        run_k6 failover-down-after-partial-v2 "${gw[@]}" -e LABEL=after-partial-v2 -e VARIANT=down loadtest/failover.js
        sleep 35
        run_k6 failover-down-fresh-window-v2 "${gw[@]}" -e LABEL=fresh-window-v2 -e VARIANT=down loadtest/failover.js
        run_k6 failover-slow-priority-v2 "${gw[@]}" -e LABEL=priority-v2 -e VARIANT=slow -e P99_MS=300 loadtest/failover.js
        ;;
      least-latency)
        run_k6 failover-slow-least-latency-v2 "${gw[@]}" -e LABEL=least-latency-v2 -e VARIANT=slow loadtest/failover.js
        ;;
      hedge)
        # Hedges spend retries: ~20% of requests hedge, the rest wait for mock A.
        run_k6 failover-slow-hedge-v2 "${gw[@]}" -e LABEL=hedge-v2 -e VARIANT=slow -e P99_MS=300 loadtest/failover.js
        ;;
    esac
    echo "host $cfg: breaker transitions: $(
      grep '"circuit breaker state changed"' "$tmp/$cfg.log" |
        sed -E 's/.*"time":"([^"]*)".*"target":"([^"]*)","state":"([a-z_]*)".*/\1 \2=\3/' | paste -sd' ' -
    )" | tee -a "$TIMES"
    kill "$pid"
    wait "$pid" 2>/dev/null || true
  done
}

ratelimit() {
  local i month
  month=$(date -u +%Y-%m)
  for i in $(seq 1 "${RUNS:-3}"); do
    redis_del 'rl:{limited}:*'
    redis_del 'budget:{budget}:*'
    run_k6 "ratelimit-$i${LABEL:+-$LABEL}" -e RUN="$i${LABEL:+-$LABEL}" loadtest/ratelimit.js
    # Every hold must be settled: reserved back to 0, spent <= limit.
    echo "budget:{budget}:$month after run $i: $(redis_cli HGETALL "budget:{budget}:$month" | paste -sd' ' -)" | tee -a "$TIMES"
  done
}

if [[ $# -eq 0 ]]; then
  set -- overhead failover ratelimit
fi
for t in "$@"; do
  case $t in
    overhead | failover | ablation | host | ratelimit) "$t" ;;
    *)
      echo "unknown test: $t (overhead | failover | ablation | host | ratelimit)" >&2
      exit 2
      ;;
  esac
done
exit $status
