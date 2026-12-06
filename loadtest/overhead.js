// Gateway overhead: the same request sent straight to the mock provider and
// through the gateway's `bench` route, at fixed arrival rates, non-streaming
// and streaming. Overhead = gateway latency - direct latency, per percentile.
//
//   k6 run loadtest/overhead.js
//   RATES=4000,5000 STAGE=20s LABEL=saturation k6 run loadtest/overhead.js
//
// The mock is switched to zero latency for the run and restored afterwards.
import http from 'k6/http';
import { check } from 'k6';
import exec from 'k6/execution';
import {
  GW1, MOCK_A, MOCK_B, KEY_LOADTEST, ROUTE, MOCK_MODEL, ZERO_LATENCY,
  chatBody, gwParams, getFaults, setFaults, fmt, pad, thresholdReport, summaryOutputs,
} from './lib/common.js';

const RATES = (__ENV.RATES || '100,500,1000,2000,3000').split(',').map((r) => parseInt(r, 10));
const STAGE = __ENV.STAGE || '30s';
const GAP_S = 5; // idle seconds between stages
// Fails a stage whose gateway p99 exceeds this (ms). Generous for a laptop,
// tight enough to catch queueing collapse.
const P99_LIMIT_MS = parseFloat(__ENV.P99_LIMIT_MS || '50');

const stageSeconds = parseInt(STAGE, 10) * (STAGE.endsWith('m') ? 60 : 1);
const PATHS = ['direct', 'gateway'];
const MODES = ['nonstream', 'stream'];

// A short unmeasured warm-up (connection pools, VUs, GC) before the first stage.
const WARMUP_S = 10;
const scenarios = {
  warmup: {
    executor: 'constant-arrival-rate', rate: 200, timeUnit: '1s', duration: `${WARMUP_S}s`,
    preAllocatedVUs: 20, maxVUs: 100, gracefulStop: '5s', env: { PATH_KIND: 'warmup' },
  },
};
const thresholds = {};
let offset = WARMUP_S + GAP_S;
for (const rate of RATES) {
  for (const mode of MODES) {
    for (const path of PATHS) {
      const name = `${path}_${mode}_${rate}`;
      scenarios[name] = {
        executor: 'constant-arrival-rate',
        rate,
        timeUnit: '1s',
        duration: STAGE,
        preAllocatedVUs: Math.max(20, Math.ceil(rate / 10)),
        maxVUs: Math.max(100, rate),
        startTime: `${offset}s`,
        gracefulStop: '5s',
        env: { PATH_KIND: path, MODE: mode },
        tags: { path, mode, rate: String(rate) },
      };
      const s = `{scenario:${name}}`;
      const expected = rate * stageSeconds;
      thresholds[`http_req_failed${s}`] = ['rate<0.01'];
      thresholds[`checks${s}`] = ['rate>0.99'];
      thresholds[`http_reqs${s}`] = [`count>=${Math.floor(expected * 0.99)}`];
      thresholds[`dropped_iterations${s}`] = [`count<${Math.ceil(expected * 0.01)}`];
      thresholds[`http_req_duration${s}`] = path === 'gateway' ? [`p(99)<${P99_LIMIT_MS}`] : ['p(99)<1000'];
      if (mode === 'stream') {
        thresholds[`http_req_waiting${s}`] = ['p(99)<1000']; // time to first byte
      }
      offset += stageSeconds + GAP_S;
    }
  }
}

export const options = {
  scenarios,
  thresholds,
  summaryTrendStats: ['avg', 'min', 'p(50)', 'p(95)', 'p(99)', 'max'],
  discardResponseBodies: false,
  setupTimeout: '30s',
  teardownTimeout: '30s',
};

export function setup() {
  const saved = { a: getFaults(MOCK_A), b: getFaults(MOCK_B) };
  setFaults(MOCK_A, ZERO_LATENCY);
  setFaults(MOCK_B, ZERO_LATENCY);
  return { saved, startUTC: new Date().toISOString() };
}

export default function () {
  let path = __ENV.PATH_KIND;
  let stream = __ENV.MODE === 'stream';
  if (path === 'warmup') {
    const i = exec.scenario.iterationInTest;
    path = PATHS[i % 2];
    stream = Math.floor(i / 2) % 2 === 1;
  }
  let res;
  if (path === 'direct') {
    res = http.post(`${MOCK_A}/v1/chat/completions`, chatBody(MOCK_MODEL, { stream }), {
      headers: { 'Content-Type': 'application/json' },
    });
  } else {
    res = http.post(`${GW1}/v1/chat/completions`, chatBody(ROUTE, { stream }), gwParams(KEY_LOADTEST));
  }
  check(res, {
    'status 200': (r) => r.status === 200,
    'complete body': (r) => (stream ? r.body.includes('data: [DONE]') : r.body.includes('"usage"')),
    'served by mock': (r) => path === 'direct' || r.headers['X-Gateway-Model'] === `mock/${MOCK_MODEL}`,
  });
  if (res.status !== 200 && exec.scenario.iterationInTest < 3) {
    console.warn(`${exec.scenario.name}: status ${res.status} ${String(res.body).slice(0, 200)}`);
  }
}

export function teardown(data) {
  setFaults(MOCK_A, data.saved.a);
  setFaults(MOCK_B, data.saved.b);
}

export function handleSummary(data) {
  const m = (metric, scen) => data.metrics[`${metric}{scenario:${scen}}`];
  const v = (metric, scen, stat) => {
    const x = m(metric, scen);
    return x ? x.values[stat] : undefined;
  };
  const lines = [];
  lines.push(`gateway overhead (stage ${STAGE}, mock at zero latency; latencies in ms)`);
  lines.push('');
  const head = ['mode', 'rate', 'path', 'achieved rps', 'err %', 'dropped', 'p50', 'p95', 'p99', 'max', 'ttfb p50', 'ttfb p99'];
  const widths = [10, 5, 8, 13, 7, 8, 7, 7, 7, 8, 9, 9];
  lines.push(head.map((h, i) => pad(h, widths[i])).join(' '));
  for (const mode of MODES) {
    for (const rate of RATES) {
      for (const path of PATHS) {
        const scen = `${path}_${mode}_${rate}`;
        const reqs = v('http_reqs', scen, 'count');
        const row = [
          mode, rate, path,
          fmt(reqs / stageSeconds, 1),
          fmt(100 * v('http_req_failed', scen, 'rate'), 2),
          fmt(v('dropped_iterations', scen, 'count'), 0),
          fmt(v('http_req_duration', scen, 'p(50)')),
          fmt(v('http_req_duration', scen, 'p(95)')),
          fmt(v('http_req_duration', scen, 'p(99)')),
          fmt(v('http_req_duration', scen, 'max')),
          mode === 'stream' ? fmt(v('http_req_waiting', scen, 'p(50)')) : '-',
          mode === 'stream' ? fmt(v('http_req_waiting', scen, 'p(99)')) : '-',
        ];
        lines.push(row.map((c, i) => pad(c, widths[i])).join(' '));
      }
    }
  }
  lines.push('');
  lines.push('overhead = gateway - direct (ms)');
  lines.push(['mode', 'rate', 'p50', 'p95', 'p99'].map((h, i) => pad(h, [10, 5, 7, 7, 7][i])).join(' '));
  for (const mode of MODES) {
    for (const rate of RATES) {
      const d = (stat) => v('http_req_duration', `gateway_${mode}_${rate}`, stat) - v('http_req_duration', `direct_${mode}_${rate}`, stat);
      lines.push([mode, rate, fmt(d('p(50)')), fmt(d('p(95)')), fmt(d('p(99)'))].map((c, i) => pad(c, [10, 5, 7, 7, 7][i])).join(' '));
    }
  }
  lines.push('');
  lines.push(`run: ${data.setup_data ? data.setup_data.startUTC : '?'} -> ${new Date().toISOString()}`);
  lines.push(thresholdReport(data));
  return summaryOutputs(`overhead${__ENV.LABEL ? '-' + __ENV.LABEL : ''}`, lines.join('\n'));
}
