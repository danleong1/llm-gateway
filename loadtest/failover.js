// Failover under load: traffic runs through the `bench` route (mock -> mock-b)
// while the primary mock fails. Measures client success rate, upstream attempts
// per request (X-Gateway-Attempts) and latency, and checks that the retry
// budget caps how much extra load failures put on the upstreams.
//
//   VARIANT=partial k6 run loadtest/failover.js   # mock A: 30% of requests -> 503
//   VARIANT=down    k6 run loadtest/failover.js   # mock A: every request -> 503
//   VARIANT=slow    k6 run loadtest/failover.js   # mock A: answers after SLOW_MS (200)
//
// Faults are restored in teardown. The primary's circuit must be closed at the
// start: setup sends healthy requests until it is (up to ~40s after a `down` run).
import http from 'k6/http';
import { check, fail, sleep } from 'k6';
import { Counter, Rate, Trend } from 'k6/metrics';
import {
  GW1, MOCK_A, MOCK_B, KEY_LOADTEST, ROUTE, MOCK_MODEL, ZERO_LATENCY,
  chatBody, gwParams, getFaults, setFaults, scrapeCounter, fmt, thresholdReport, summaryOutputs,
} from './lib/common.js';

const VARIANT = __ENV.VARIANT || 'partial';
const RATE = parseInt(__ENV.RATE || '200', 10);
const DURATION = __ENV.DURATION || '40s';
const VARIANTS = {
  // Breaker stays closed (30% < 50% trip threshold): every failure needs a retry.
  partial: { fault: { ...ZERO_LATENCY, error_rate: 0.3, error_status: 503 }, minSuccess: 0.85, maxAttempts: 1.25 },
  // Breaker opens after a handful of failures; traffic then skips mock A.
  down: { fault: { ...ZERO_LATENCY, error_rate: 1, error_status: 503 }, minSuccess: 0.99, maxAttempts: 1.05 },
  // No errors, a slow primary: for least_latency and hedge_after routes (loadtest/host/).
  slow: { fault: { ...ZERO_LATENCY, latency_ms: parseInt(__ENV.SLOW_MS || '200', 10) }, minSuccess: 0.99, maxAttempts: 1.25 },
};
const V = VARIANTS[VARIANT];
if (!V) {
  throw new Error(`VARIANT must be one of ${Object.keys(VARIANTS).join(', ')}`);
}
// Ablation and host runs (loadtest/ablation/, loadtest/host/) expect different numbers: override them.
const LABEL = __ENV.LABEL || '';
const MIN_SUCCESS = parseFloat(__ENV.MIN_SUCCESS || V.minSuccess);
const MAX_ATTEMPTS = parseFloat(__ENV.MAX_ATTEMPTS || V.maxAttempts);
const P99_MS = parseInt(__ENV.P99_MS || '100', 10);
const attemptThresholds = [`avg<=${MAX_ATTEMPTS}`];
if (__ENV.MIN_ATTEMPTS) {
  attemptThresholds.push(`avg>=${__ENV.MIN_ATTEMPTS}`);
}

const clientSuccess = new Rate('client_success');
const attemptsPerRequest = new Trend('attempts_per_request');
const servedByA = new Counter('served_by_mock_a');
const servedByB = new Counter('served_by_mock_b');
const status502 = new Counter('status_502');
const status503 = new Counter('status_503');
const unexpectedStatus = new Counter('unexpected_status');
// Filled in teardown from the gateway's own /metrics.
const gwAttemptsA = new Counter('gw_upstream_attempts_mock_a');
const gwAttemptsB = new Counter('gw_upstream_attempts_mock_b');
const gwRequests = new Counter('gw_client_requests');
const gwHedges = new Counter('gw_hedges');

export const options = {
  scenarios: {
    failover: {
      executor: 'constant-arrival-rate',
      rate: RATE,
      timeUnit: '1s',
      duration: DURATION,
      preAllocatedVUs: 50,
      maxVUs: 500,
    },
  },
  thresholds: {
    client_success: [`rate>=${MIN_SUCCESS}`],
    attempts_per_request: attemptThresholds,
    unexpected_status: ['count==0'],
    'http_req_duration{scenario:failover}': [`p(99)<${P99_MS}`],
    'http_req_duration{scenario:failover,status:200}': [`p(99)<${P99_MS}`],
    'dropped_iterations{scenario:failover}': ['count==0'],
    'http_reqs{scenario:failover}': [`count>=${Math.floor(RATE * parseInt(DURATION, 10) * 0.99)}`],
  },
  summaryTrendStats: ['avg', 'min', 'p(50)', 'p(95)', 'p(99)', 'max'],
};

function gatewayCounts() {
  return {
    a: scrapeCounter(GW1, 'gateway_upstream_attempts_total', [`target="mock/${MOCK_MODEL}"`]),
    b: scrapeCounter(GW1, 'gateway_upstream_attempts_total', [`target="mock-b/${MOCK_MODEL}"`]),
    req: scrapeCounter(GW1, 'gateway_requests_total', ['team="loadtest"', `model="${ROUTE}"`]),
    hedges: scrapeCounter(GW1, 'gateway_hedges_total'),
  };
}

// A breaker only leaves Open when a request asks for it, so send healthy traffic
// until mock A's circuit is closed (at most open_duration plus a few seconds).
function waitForClosedCircuit() {
  for (let i = 0; i < 40; i++) {
    if (scrapeCounter(GW1, 'gateway_circuit_state', [`target="mock/${MOCK_MODEL}"`]) === 0) {
      return;
    }
    http.post(`${GW1}/v1/chat/completions`, chatBody(ROUTE), gwParams(KEY_LOADTEST, { name: 'warmup' }));
    sleep(1);
  }
  fail(`circuit for mock/${MOCK_MODEL} did not close; is mock A healthy?`);
}

export function setup() {
  const saved = { a: getFaults(MOCK_A), b: getFaults(MOCK_B) };
  setFaults(MOCK_A, ZERO_LATENCY);
  setFaults(MOCK_B, ZERO_LATENCY);
  waitForClosedCircuit();
  setFaults(MOCK_A, V.fault);
  return { saved, before: gatewayCounts(), startUTC: new Date().toISOString() };
}

export default function () {
  const res = http.post(`${GW1}/v1/chat/completions`, chatBody(ROUTE), gwParams(KEY_LOADTEST));
  const ok = res.status === 200;
  clientSuccess.add(ok);
  attemptsPerRequest.add(parseInt(res.headers['X-Gateway-Attempts'] || '0', 10));
  if (ok) {
    if (res.headers['X-Gateway-Model'] === `mock/${MOCK_MODEL}`) {
      servedByA.add(1);
    } else if (res.headers['X-Gateway-Model'] === `mock-b/${MOCK_MODEL}`) {
      servedByB.add(1);
    }
  } else if (res.status === 502) {
    status502.add(1);
  } else if (res.status === 503) {
    status503.add(1);
  } else {
    unexpectedStatus.add(1);
  }
  check(res, { 'served by a mock': (r) => r.status !== 200 || String(r.headers['X-Gateway-Model']).includes(MOCK_MODEL) });
}

export function teardown(data) {
  setFaults(MOCK_A, data.saved.a);
  setFaults(MOCK_B, data.saved.b);
  const after = gatewayCounts();
  gwAttemptsA.add(after.a - data.before.a);
  gwAttemptsB.add(after.b - data.before.b);
  gwRequests.add(after.req - data.before.req);
  gwHedges.add(after.hedges - data.before.hedges);
}

export function handleSummary(data) {
  // Counters that were never incremented are absent from the summary: read as 0.
  const val = (name, stat) => (data.metrics[name] ? data.metrics[name].values[stat] : 0);
  const reqs = val('http_reqs{scenario:failover}', 'count');
  const a = val('gw_upstream_attempts_mock_a', 'count');
  const b = val('gw_upstream_attempts_mock_b', 'count');
  const gwReq = val('gw_client_requests', 'count');
  const d = (stat) => fmt(val('http_req_duration{scenario:failover}', stat));
  const d200 = (stat) => fmt(val('http_req_duration{scenario:failover,status:200}', stat));
  const lines = [
    `failover under load: variant=${VARIANT}${LABEL ? ' [' + LABEL + ']' : ''} (mock A fault ${JSON.stringify(V.fault)}), ${RATE} req/s for ${DURATION}, gateway ${GW1}`,
    '',
    `client requests:            ${reqs} (gateway counted ${gwReq})`,
    `client success rate:        ${fmt(100 * val('client_success', 'rate'), 2)}%`,
    `served by mock A / mock-b:  ${val('served_by_mock_a', 'count')} / ${val('served_by_mock_b', 'count')}`,
    `502 / 503 to client:        ${val('status_502', 'count')} / ${val('status_503', 'count')}`,
    `attempts per request (hdr): avg ${fmt(val('attempts_per_request', 'avg'), 3)}, max ${val('attempts_per_request', 'max')}`,
    `upstream attempts (gateway /metrics): mock A ${a}, mock-b ${b}, total ${a + b}`,
    `upstream load factor:       ${fmt((a + b) / gwReq, 3)} upstream attempts per client request`,
    `hedges started (gateway):   ${val('gw_hedges', 'count')}`,
    `latency all (ms):           p50 ${d('p(50)')}  p95 ${d('p(95)')}  p99 ${d('p(99)')}  max ${d('max')}`,
    `latency 200s (ms):          p50 ${d200('p(50)')}  p95 ${d200('p(95)')}  p99 ${d200('p(99)')}  max ${d200('max')}`,
    '',
    `run: ${data.setup_data ? data.setup_data.startUTC : '?'} -> ${new Date().toISOString()}`,
    thresholdReport(data),
  ];
  return summaryOutputs(`failover-${VARIANT}${LABEL ? '-' + LABEL : ''}`, lines.join('\n'));
}
