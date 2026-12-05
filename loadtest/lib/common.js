// Shared settings and helpers for the k6 load tests. Everything targets the
// compose stack (deploy/docker-compose.yml) and only ever the mock providers:
// the load-test keys are restricted to the `bench` route (mock -> mock-b).
import http from 'k6/http';

export const GW1 = __ENV.GW1 || 'http://localhost:8080';
export const GW2 = __ENV.GW2 || 'http://localhost:8081';
export const MOCK_A = __ENV.MOCK_A || 'http://localhost:9000';
export const MOCK_B = __ENV.MOCK_B || 'http://localhost:9001';

// Local-dev keys from deploy/gateway.yaml (sha256 hashes only are stored there).
export const KEY_LOADTEST = 'gw-dev-loadtest';
export const KEY_LIMITED = 'gw-dev-limited';
export const KEY_BUDGET = 'gw-dev-budget';

// The route and the model name the mock sees behind it.
export const ROUTE = 'bench';
export const MOCK_MODEL = 'mock-large';

// Mock faults for zero-latency upstreams: no header delay, no TTFT delay, and
// streamed tokens sent back to back.
export const ZERO_LATENCY = { error_rate: 0, error_status: 503, latency_ms: 0, ttft_ms: 0, tokens_per_sec: 0, fail_after_tokens: 0 };

// One fixed request shape for every test.
export function chatBody(model, { stream = false, maxTokens = 20 } = {}) {
  const b = { model, max_tokens: maxTokens, messages: [{ role: 'user', content: 'hi' }] };
  if (stream) {
    b.stream = true;
  }
  return JSON.stringify(b);
}

export function gwParams(key, tags = {}) {
  return {
    headers: { Authorization: `Bearer ${key}`, 'Content-Type': 'application/json' },
    tags,
  };
}

export function getFaults(base) {
  const r = http.get(`${base}/admin/faults`, { tags: { name: 'admin' } });
  if (r.status !== 200) {
    throw new Error(`GET ${base}/admin/faults: ${r.status}`);
  }
  return r.json();
}

export function setFaults(base, f) {
  const r = http.post(`${base}/admin/faults`, JSON.stringify(f), { tags: { name: 'admin' } });
  if (r.status !== 200) {
    throw new Error(`POST ${base}/admin/faults: ${r.status} ${r.body}`);
  }
}

// Sums a Prometheus counter from the gateway's /metrics, optionally only the
// series whose labels contain every `match` substring (e.g. 'target="mock/mock-large"').
export function scrapeCounter(base, name, match = []) {
  const r = http.get(`${base}/metrics`, { tags: { name: 'metrics' } });
  let total = 0;
  for (const line of r.body.split('\n')) {
    if (!line.startsWith(name + '{') && !line.startsWith(name + ' ')) {
      continue;
    }
    if (match.every((m) => line.includes(m))) {
      // OpenMetrics lines may carry an exemplar after '#'.
      const value = line.split(' # ')[0].trim().split(' ').pop();
      total += parseFloat(value);
    }
  }
  return total;
}

// --- summary helpers -------------------------------------------------------

export function fmt(x, digits = 2) {
  if (x === undefined || x === null || Number.isNaN(x)) {
    return 'n/a';
  }
  return Number(x).toFixed(digits);
}

export function pad(s, n) {
  s = String(s);
  return s.length >= n ? s : s + ' '.repeat(n - s.length);
}

// Lists every threshold with its pass/fail state.
export function thresholdReport(data) {
  const lines = [];
  let failed = 0;
  for (const [name, m] of Object.entries(data.metrics)) {
    for (const [expr, t] of Object.entries(m.thresholds || {})) {
      if (!t.ok) {
        failed++;
      }
      lines.push(`  ${t.ok ? 'PASS' : 'FAIL'}  ${name}: ${expr}`);
    }
  }
  lines.sort();
  lines.unshift(`thresholds: ${failed === 0 ? 'ALL PASSED' : failed + ' FAILED'}`);
  return lines.join('\n');
}

// handleSummary output: the text report on stdout and, when RESULTS_DIR is
// set, also in RESULTS_DIR/<name>.txt (run.sh adds k6's --summary-export JSON).
export function summaryOutputs(name, text) {
  const out = { stdout: text + '\n' };
  if (__ENV.RESULTS_DIR) {
    out[`${__ENV.RESULTS_DIR}/${name}.txt`] = text + '\n';
  }
  return out;
}
