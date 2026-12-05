#!/usr/bin/env bash
# Walks through failover and circuit-breaker recovery against the compose stack.
set -euo pipefail

GW=${GW:-http://localhost:8080}
MOCK=${MOCK:-http://localhost:9000}
KEY=${KEY:-gw-dev-search}
BODY='{"model":"demo","max_tokens":20,"messages":[{"role":"user","content":"hi"}]}'

call() {
  curl -s -o /dev/null -D - "$GW/v1/chat/completions" -H "Authorization: Bearer $KEY" -d "$BODY" |
    tr -d '\r' | awk -F': ' 'tolower($1)=="x-gateway-model"{m=$2} tolower($1)=="x-gateway-attempts"{a=$2} /^HTTP/{split($0,h," "); s=h[2]} END{printf "%s  served by %-18s attempts %s\n", s, m, a}'
}
faults() { curl -s -X POST "$MOCK/admin/faults" -d "$1" >/dev/null; }

echo "== mock healthy"
faults '{"tokens_per_sec":200}'
call

echo "== mock now fails every request (503)"
faults '{"error_rate":1,"error_status":503}'
for i in $(seq 1 22); do printf "  #%d " "$i"; call; done
echo "   (attempts drop to 1 once the mock's circuit opens)"

echo "== mock healed; waiting out the 15s open period"
faults '{"tokens_per_sec":200}'
sleep 16
for i in $(seq 1 3); do printf "  #%d " "$i"; call; done
echo "   (half-open probes succeeded, so the circuit closed)"

echo
echo "Grafana: http://localhost:3000/d/llm-gateway    Jaeger: http://localhost:16686"
