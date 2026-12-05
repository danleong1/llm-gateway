// Distributed limit accuracy across two gateway replicas sharing one Redis.
//
// rpm:    N concurrent requests for the `limited` key (team RPM = R), split
//         evenly between gateway 8080 and 8081. Exactly R must get 200 and N-R
//         must get 429: the Lua token bucket is atomic across replicas.
// budget: BUDGET_N concurrent requests for the `budget` key (monthly budget
//         $0.01), split the same way. The cost of what is admitted must never
//         exceed the budget; the rest get 402.
//
//   ./loadtest/run.sh ratelimit        # resets the buckets first, then runs
//   N=200 R=25 BUDGET_N=200 k6 run loadtest/ratelimit.js
//
// Both checks need fresh state: a full RPM bucket (60s idle, or delete
// rl:{limited}:*) and an empty month for the budget team (delete
// budget:{budget}:*). run.sh does this; see loadtest/README.md.
import http from 'k6/http';
import exec from 'k6/execution';
import { Counter, Trend } from 'k6/metrics';
import { GW1, GW2, KEY_LIMITED, KEY_BUDGET, ROUTE, chatBody, gwParams, fmt, thresholdReport, summaryOutputs } from './lib/common.js';

const N = parseInt(__ENV.N || '200', 10);
const R = parseInt(__ENV.R || '25', 10); // must match teams[limited].rpm in deploy/gateway.yaml
const BUDGET_N = parseInt(__ENV.BUDGET_N || '200', 10);
const BUDGET_MICROS = 10000; // teams[budget].monthly_budget_usd = 0.01
// deploy/gateway.yaml prices mock/mock-large and mock-b/mock-large at $3 / $15
// per 1M tokens, i.e. 3 and 15 micro-dollars per token.
const PRICE_IN = 3;
const PRICE_OUT = 15;
// What the gateway holds per request: (3 + 4 + len("hi")/4) prompt tokens
// estimated + max_tokens 20, priced as above (openai.EstimatePromptTokens).
const HOLD_MICROS = 7 * PRICE_IN + 20 * PRICE_OUT;

const admitted = new Counter('rpm_admitted');
const rejected = new Counter('rpm_rejected');
const rpmOther = new Counter('rpm_other_status');
const admittedPerGw = { [GW1]: new Counter('rpm_admitted_gw1'), [GW2]: new Counter('rpm_admitted_gw2') };
const offsetMs = new Trend('burst_offset_ms', false); // when each request started, relative to the scenario

const budgetAdmitted = new Counter('budget_admitted');
const budgetRejected = new Counter('budget_rejected');
const budgetOther = new Counter('budget_other_status');
const budgetCost = new Counter('budget_admitted_cost_micros');

export const options = {
  scenarios: {
    rpm: { executor: 'per-vu-iterations', vus: N, iterations: 1, exec: 'rpm', maxDuration: '30s' },
    budget: { executor: 'per-vu-iterations', vus: BUDGET_N, iterations: 1, exec: 'budget', maxDuration: '30s' },
  },
  thresholds: {
    // Exactly R admitted. A token refills every 60/R s, so the burst must
    // finish well inside that (checked by burst_offset_ms).
    rpm_admitted: [`count==${R}`],
    rpm_rejected: [`count==${N - R}`],
    rpm_other_status: ['count==0'],
    burst_offset_ms: [`max<${Math.floor((60000 / R) * 0.5)}`],
    // Never overspend; and the hold must not be so loose that it under-admits.
    budget_admitted_cost_micros: [`count<=${BUDGET_MICROS}`],
    budget_admitted: [`count>=${Math.floor(BUDGET_MICROS / HOLD_MICROS)}`],
    budget_other_status: ['count==0'],
  },
  summaryTrendStats: ['min', 'p(50)', 'max'],
};

export function setup() {
  return { startUTC: new Date().toISOString() };
}

// Odd VUs go to replica 1, even VUs to replica 2.
function replica() {
  return exec.vu.idInTest % 2 === 1 ? GW1 : GW2;
}

export function rpm() {
  const gw = replica();
  offsetMs.add(Date.now() - exec.scenario.startTime);
  const res = http.post(`${gw}/v1/chat/completions`, chatBody(ROUTE, { maxTokens: 5 }), gwParams(KEY_LIMITED, { test: 'rpm' }));
  if (res.status === 200) {
    admitted.add(1);
    admittedPerGw[gw].add(1);
  } else if (res.status === 429) {
    rejected.add(1);
  } else {
    rpmOther.add(1);
    console.warn(`rpm: unexpected ${res.status} ${String(res.body).slice(0, 200)}`);
  }
}

export function budget() {
  const gw = replica();
  const res = http.post(`${gw}/v1/chat/completions`, chatBody(ROUTE, { maxTokens: 20 }), gwParams(KEY_BUDGET, { test: 'budget' }));
  if (res.status === 200) {
    budgetAdmitted.add(1);
    const u = res.json('usage');
    budgetCost.add(u.prompt_tokens * PRICE_IN + u.completion_tokens * PRICE_OUT);
  } else if (res.status === 402) {
    budgetRejected.add(1);
  } else {
    budgetOther.add(1);
    console.warn(`budget: unexpected ${res.status} ${String(res.body).slice(0, 200)}`);
  }
}

export function handleSummary(data) {
  // Counters that were never incremented are absent from the summary: read as 0.
  const c = (name) => (data.metrics[name] ? data.metrics[name].values.count : 0);
  const off = data.metrics.burst_offset_ms ? data.metrics.burst_offset_ms.values : {};
  const lines = [
    `distributed limits across 2 replicas (${GW1}, ${GW2}) sharing one Redis`,
    '',
    `rpm:    ${N} concurrent requests, team RPM ${R}`,
    `        admitted ${c('rpm_admitted')} (replica 1: ${c('rpm_admitted_gw1')}, replica 2: ${c('rpm_admitted_gw2')}), 429 ${c('rpm_rejected')}, other ${c('rpm_other_status')}`,
    `        burst spread: requests started ${fmt(off.min, 1)}..${fmt(off.max, 1)} ms after scenario start`,
    `budget: ${BUDGET_N} concurrent requests, budget ${BUDGET_MICROS} micro-USD, hold ${HOLD_MICROS} micro-USD/request`,
    `        admitted ${c('budget_admitted')} (cost ${c('budget_admitted_cost_micros')} micro-USD), 402 ${c('budget_rejected')}, other ${c('budget_other_status')}`,
    '',
    `run: ${data.setup_data ? data.setup_data.startUTC : '?'} -> ${new Date().toISOString()}`,
    thresholdReport(data),
  ];
  return summaryOutputs(`ratelimit${__ENV.RUN ? '-' + __ENV.RUN : ''}`, lines.join('\n'));
}
