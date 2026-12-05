# Benchmarks

Load-test results for the gateway, measured with the k6 scripts in [`loadtest/`](../loadtest/README.md) against the Docker Compose stack on one laptop. Every number below is copied from the k6 output in [`loadtest/results/`](../loadtest/results/) (`<test>.txt` reports, `<test>.k6-summary.json`, and `runs.log` for run times and exit codes), or from the gateways' `/metrics` and logs where a paragraph says so.

All runs were on 2026-12-05 (UTC). Traffic went only to the two mock providers (`bench` route: `mock/mock-large` → `mock-b/mock-large`), never to Ollama or a cloud provider.

## Setup

| | |
|---|---|
| Machine | Apple M5, 10 cores, 32 GiB RAM (`hw.memsize` 34359738368), macOS 26.6 (25G72) |
| Docker | Docker Desktop, engine 29.9.2; VM limited to 10 CPUs and 7.75 GiB |
| Load generator | k6 v2.4.0, on the same laptop (outside Docker) |
| Gateway, final build ([section 0](#0-final-build)) | image built 2026-12-05T23:17:58Z from commit `24671c1` (every feature merged: Postgres store and ledger, sliding-window breaker shared over Redis, routing strategies, hedging); both replicas, and the nginx load balancer from the next commit |
| Gateway, sections 1–3 | image built 2026-12-05T21:58Z from commit `00d0e98` plus uncommitted lint-only changes then in the working tree; `deploy/gateway.yaml`. Later commits (up to `f358f1c`) changed budgets and routing; the configs here were re-checked on that build (smoke tests and one `ratelimit.js` run passed) but the numbers were not re-measured |
| Upstream | `cmd/mock-provider`, set to zero latency (`latency_ms`, `ttft_ms`, `tokens_per_sec` all 0) except where noted |
| Request | `{"model": "bench", "max_tokens": 20, "messages": [{"role": "user", "content": "hi"}]}`; mock returns 20 completion tokens |

Every request through the gateway did the full production path: key lookup, one Redis Lua call for the rate limit, one for the budget hold, the upstream call, one Redis call to settle the budget (and one to reconcile TPM where a team has a TPM limit), an OTLP span batch to Jaeger, Prometheus metrics, and one JSON access-log line.

Requests go k6 → Docker Desktop port forward → container. "Direct" requests do that hop once (to the mock); "gateway" requests do it once and then one more container-to-container hop (gateway → mock) plus the Redis calls.

## 0. Final build

Re-run on the final build with the same scripts and rates as sections 1 and 3, results with a `-final` suffix in [`loadtest/results/`](../loadtest/results/). Sections 1–3 below are kept as history; the failover numbers of section 2b were measured on a host build of the same breaker and retry code.

| Run | UTC window | Result |
|---|---|---|
| `overhead-final` | 2026-12-05T23:23:32Z → 23:35:22Z | all thresholds passed |
| `overhead-saturation-final` | 23:35:22Z → 23:38:53Z | 3 thresholds failed at 5,000 req/s streaming (expected, exit 99) |
| `overhead-lb-final` (through nginx, `:8000`) | 23:38:53Z → 23:41:23Z | all thresholds passed |
| `ratelimit-1-final`, `-2-final`, `-3-final` | 23:41:23Z → 23:41:24Z | all thresholds passed |

**Overhead** (`LABEL=final ./loadtest/run.sh overhead`): 396,008 requests through gateway 1 and 396,006 direct, 0 failed requests, 0 failed checks, 0 dropped iterations. Gateway minus direct, in ms:

| Rate (req/s) | Non-streaming p50 | p95 | p99 | Streaming p50 | p95 | p99 |
|---:|---:|---:|---:|---:|---:|---:|
| 100 | 1.38 | 1.77 | 2.02 | 1.37 | 1.89 | 1.56 |
| 500 | 0.47 | 1.01 | 1.20 | −0.00 | −0.40 | −0.44 |
| 1,000 | 0.18 | 0.03 | 0.31 | 0.02 | −0.07 | 0.15 |
| 2,000 | 0.17 | 0.17 | 0.48 | 0.48 | 0.83 | 1.37 |
| 3,000 | 0.30 | 0.46 | 0.92 | 1.19 | 2.41 | 4.80 |

Raw gateway latencies (ms), with the direct path in brackets:

| Rate | Non-streaming p50 | p99 | Streaming p50 | p99 | Streaming TTFB p99 |
|---:|---:|---:|---:|---:|---:|
| 100 | 2.06 (0.68) | 3.19 (1.17) | 3.30 (1.94) | 5.00 (3.44) | 2.93 (1.38) |
| 500 | 1.11 (0.64) | 2.18 (0.97) | 1.12 (1.13) | 1.94 (2.38) | 1.16 (0.86) |
| 1,000 | 0.59 (0.41) | 1.10 (0.79) | 0.64 (0.62) | 1.39 (1.24) | 0.94 (0.65) |
| 2,000 | 0.43 (0.26) | 0.91 (0.44) | 0.78 (0.30) | 1.98 (0.61) | 1.34 (0.35) |
| 3,000 | 0.46 (0.16) | 1.23 (0.30) | 1.48 (0.29) | 5.69 (0.89) | 4.17 (0.53) |

Against the first build (section 1), the worst p99 overhead from 100 to 3,000 req/s fell from 7.57 ms (non-streaming, 2,000 req/s) to 4.80 ms (streaming, 3,000 req/s); the worst p50 overhead was 1.38 ms (non-streaming, 100 req/s) against 1.01 ms. The final build does more per request (a ledger row for every request, through Postgres `COPY`), and each number is one 30 s stage on a shared laptop, so read both as "about a millisecond at p50, a few at p99". Gateway 1's ledger wrote one row for every request it served: 788,122 rows for 788,122 requests from its restart at 23:22Z through the three overhead runs, 0 flush errors, queue depth 0 afterwards.

**Saturation** (`RATES=4000,5000 STAGE=20s`): non-streaming held 5,000 req/s (gateway p50 0.67 ms, p99 4.08 ms, 0 dropped). Streaming held 4,000 req/s (p50 3.29 ms, p99 18.89 ms); at 5,000 req/s the gateway path fell behind (4,948.1 achieved, 1,038 dropped iterations, p50 12.08 ms, p99 254.94 ms) while the direct path kept up (0 dropped). Same ceiling as before: between 4,000 and 5,000 streaming req/s for the whole laptop setup.

**Through the load balancer** (`GW1=http://localhost:8000 RATES=1000`, nginx round-robin over both replicas), overhead over the direct path, in ms:

| Mode | Rate | Achieved req/s | LB + gateway p50 | p99 | Direct p50 | p99 | Overhead p50 / p95 / p99 |
|---|---:|---:|---:|---:|---:|---:|---|
| non-streaming | 1,000 | 1000.0 | 0.64 | 1.12 | 0.62 | 1.06 | 0.02 / 0.01 / 0.07 |
| streaming | 1,000 | 1000.0 | 0.68 | 1.27 | 0.60 | 1.23 | 0.08 / −0.05 / 0.04 |

At 1,000 req/s the extra nginx hop was within noise of gateway 1 alone in the main run (overhead p50 / p99 there: 0.18 / 0.31 ms non-streaming, 0.02 / 0.15 ms streaming). Each replica took half the rate, which probably offsets the hop's cost.

**Distributed limits** (`LABEL=final ./loadtest/run.sh ratelimit`, Redis state reset before each run): every run admitted exactly 25 of 200 concurrent requests against the 25 RPM key (replica split 14/11, 13/12, 16/9; 175 got 429, bursts started within 0–27 ms), and 32 of 200 against the $0.01 budget at 9,696 micro-dollars of real cost (168 got 402); Redis showed `reserved 0 spent 9696` after each run. Identical to section 3.

## 1. Gateway overhead

`loadtest/overhead.js`, run `overhead`, 2026-12-05T22:13:57Z → 22:25:47Z, all thresholds passed.

The same request was sent straight to the mock and through gateway 1 at fixed arrival rates (k6 `constant-arrival-rate`), 30 s per stage, stages run one after another after a 10 s warm-up. 396,006 requests went through the gateway and 396,006 direct, with 0 failed requests and 0 failed checks (status 200, complete body, `X-Gateway-Model: mock/mock-large`). Every stage reached its target rate with 0 dropped iterations.

Overhead is gateway latency minus direct latency at the same percentile and rate, in milliseconds (full response time; for streams, until `[DONE]`):

| Rate (req/s) | Non-streaming p50 | p95 | p99 | Streaming p50 | p95 | p99 |
|---:|---:|---:|---:|---:|---:|---:|
| 100 | 0.67 | 1.41 | 1.93 | 0.30 | 1.32 | 1.16 |
| 500 | 0.55 | 1.16 | 1.92 | −0.07 | −0.42 | 0.17 |
| 1,000 | 0.01 | 0.63 | 2.65 | 0.02 | −0.31 | −1.02 |
| 2,000 | 0.16 | 1.57 | 7.57 | 0.43 | 1.00 | 1.84 |
| 3,000 | 0.29 | 0.75 | 5.44 | 1.01 | 1.75 | 1.14 |

Raw latencies (ms):

| Mode | Rate | Path | Achieved req/s | p50 | p95 | p99 | max | TTFB p50 | TTFB p99 |
|---|---:|---|---:|---:|---:|---:|---:|---:|---:|
| non-streaming | 100 | direct | 100.0 | 0.37 | 0.77 | 0.94 | 11.15 | | |
| non-streaming | 100 | gateway | 100.0 | 1.04 | 2.18 | 2.87 | 11.28 | | |
| non-streaming | 500 | direct | 500.0 | 0.62 | 0.78 | 0.91 | 13.60 | | |
| non-streaming | 500 | gateway | 500.0 | 1.17 | 1.94 | 2.83 | 13.08 | | |
| non-streaming | 1,000 | direct | 1000.0 | 0.64 | 0.73 | 0.92 | 15.65 | | |
| non-streaming | 1,000 | gateway | 1000.0 | 0.65 | 1.36 | 3.58 | 12.31 | | |
| non-streaming | 2,000 | direct | 2000.0 | 0.27 | 0.33 | 0.46 | 5.55 | | |
| non-streaming | 2,000 | gateway | 2000.0 | 0.43 | 1.91 | 8.03 | 75.92 | | |
| non-streaming | 3,000 | direct | 3000.0 | 0.16 | 0.20 | 0.46 | 6.53 | | |
| non-streaming | 3,000 | gateway | 3000.0 | 0.44 | 0.95 | 5.89 | 43.73 | | |
| streaming | 100 | direct | 100.0 | 1.94 | 2.83 | 3.72 | 21.68 | 0.79 | 1.62 |
| streaming | 100 | gateway | 100.0 | 2.24 | 4.15 | 4.88 | 35.02 | 1.41 | 2.77 |
| streaming | 500 | direct | 500.0 | 1.18 | 1.93 | 2.40 | 19.94 | 0.45 | 0.83 |
| streaming | 500 | gateway | 500.0 | 1.11 | 1.51 | 2.57 | 10.04 | 0.69 | 1.71 |
| streaming | 1,000 | direct | 1000.0 | 0.63 | 1.22 | 2.90 | 11.46 | 0.28 | 2.55 |
| streaming | 1,000 | gateway | 1000.0 | 0.65 | 0.91 | 1.87 | 29.91 | 0.39 | 1.43 |
| streaming | 2,000 | direct | 2000.0 | 0.29 | 0.45 | 0.95 | 35.84 | 0.17 | 0.59 |
| streaming | 2,000 | gateway | 2000.0 | 0.73 | 1.45 | 2.79 | 37.47 | 0.46 | 1.98 |
| streaming | 3,000 | direct | 3000.0 | 0.30 | 1.03 | 6.24 | 225.41 | 0.15 | 5.39 |
| streaming | 3,000 | gateway | 3000.0 | 1.31 | 2.78 | 7.38 | 32.01 | 0.85 | 5.58 |

**Saturation probe** (run `overhead-saturation`, 20 s stages, 2026-12-05T22:25:58Z → 22:29:28Z, expected to fail thresholds, exit 99):

| Mode | Rate | Path | Achieved req/s | Dropped | p50 | p95 | p99 | Overhead p50 / p99 |
|---|---:|---|---:|---:|---:|---:|---:|---:|
| non-streaming | 4,000 | gateway | 4000.1 | 0 | 0.49 | 0.85 | 3.46 | 0.36 / 2.91 |
| non-streaming | 5,000 | gateway | 5000.1 | 0 | 0.67 | 1.22 | 4.84 | 0.54 / 3.22 |
| streaming | 4,000 | gateway | 4000.1 | 0 | 3.03 | 13.08 | 27.93 | 2.67 / 23.61 |
| streaming | 5,000 | gateway | 4946.4 | 1072 | 51.32 | 219.91 | 280.24 | 50.78 / 242.76 |
| streaming | 5,000 | direct | 4996.9 | 64 | 0.55 | 6.64 | 37.48 | |

**What this shows.** Up to 3,000 req/s the gateway's full admission path (two Redis Lua calls before forwarding, one after) added at most 1.01 ms at p50 and at most 7.57 ms at p99. Many differences are within run-to-run noise: some are negative, because direct and gateway stages ran at different moments, and direct p50 at 100–1,000 req/s is *higher* than at 2,000–3,000 req/s (the laptop is less warmed up at low load). Non-streaming still held 5,000 req/s with 0.54 ms p50 overhead. Streaming is the limit: at 4,000 req/s gateway p50 rose to 3.03 ms, and at 5,000 req/s the gateway path fell behind (1,072 dropped iterations, p50 51 ms) while the direct path still kept up. On this laptop the gateway's streaming ceiling is between 4,000 and 5,000 req/s; k6, both mocks, Redis and Jaeger shared the same 10 cores, so this is a ceiling of the whole setup, not of the gateway alone.

## 2. Failover under load

`loadtest/failover.js`: 200 req/s for 40 s through gateway 1's `bench` route while mock A (primary) returns 503. "Upstream load factor" is upstream attempts per client request, from the gateway's own `gateway_upstream_attempts_total` (it matched the sum of `X-Gateway-Attempts` in every run). Shipped config: `max_attempts: 3`, retry budget `budget_ratio: 0.2`, `budget_burst: 10`; breaker `window: 30s`, `min_requests: 5`, `failure_rate: 0.5`, `open_duration: 15s`, `half_open_probes: 2`.

| Run (UTC) | Mock A fault | Gateway config | Client success | 502s | Upstream load factor | Served by A / B | p50 / p99 (ms) | Thresholds |
|---|---|---|---:|---:|---:|---|---|---|
| `failover-partial` 22:29:35–22:30:15 | 30% → 503 | shipped | 90.28% | 778 | 1.201 | 5616 / 1607 | 2.01 / 3.18 | pass |
| `failover-partial-rep2` 22:34:13–22:34:53 | 30% → 503 | shipped | 90.15% | 788 | 1.201 | 5605 / 1608 | 2.04 / 3.08 | pass |
| `failover-partial-rep3` 22:34:53–22:35:33 | 30% → 503 | shipped | 90.25% | 780 | 1.200 | 5621 / 1599 | 2.03 / 3.11 | pass |
| `failover-down-fresh-window` 22:36:08–22:36:49 | 100% → 503 | shipped | 99.96% | 3 | 1.000 | 0 / 7998 | 1.99 / 3.03 | pass |
| `failover-down-after-partial` 22:30:15–22:30:55 | 100% → 503 | shipped | 94.19% | 465 | 1.015 | 0 / 7536 | 2.02 / 3.05 | **fail** (success < 99%) |

Ablation: the same tests against a gateway run on the host (`:8082`) with the breaker, then also the retry budget, switched off (`loadtest/ablation/`):

| Run (UTC) | Mock A fault | Breaker | Retry budget | Client success | 502s | Upstream load factor | p50 / p99 (ms) |
|---|---|---|---|---:|---:|---:|---|
| `failover-partial-no-breaker` 22:30:58–22:31:39 | 30% | off | 20% | 90.41% | 767 | 1.200 | 2.47 / 4.86 |
| `failover-down-no-breaker` 22:31:39–22:32:19 | 100% | off | 20% | 20.09% | 6393 | 1.201 | 2.49 / 3.91 |
| `failover-partial-no-breaker-no-retry-budget` 22:32:19–22:32:59 | 30% | off | off | 100.00% | 0 | 1.307 | 2.62 / 4.01 |
| `failover-down-no-breaker-no-retry-budget` 22:32:59–22:33:39 | 100% | off | off | 100.00% | 0 | 2.000 | 2.64 / 6.38 |

(The ablation gateway runs outside Docker, so its latencies are not comparable with the rows above.)

**What this shows.**

- **The retry budget caps amplification at 1.20×.** With 30% of primary requests failing, every failure would need a retry (1.31× without the budget). Wherever the retry budget was the limit (the five runs where the breaker stayed closed), upstream load stayed at 1.200–1.201×, including with the primary fully down and no breaker, where it would otherwise be 2.00×.
- **That cap costs client success when the fallback is healthy.** The budget counts a move to a *different* target as a retry. With 30% primary errors, ~10% of client requests got 502 (778–788 per 8,000) although mock-b was healthy; with the primary fully down and no breaker, 80% got 502.
- **The breaker is what makes a hard-down primary cheap.** Starting from a fresh breaker window, it opened within the first requests, after which traffic skipped mock A (7 attempts on A in 40 s, only half-open probes after that): 99.96% success at 1.000×. The 3 failures were the first requests, made while the retry budget was empty after the earlier runs.
- **The breaker is slow to open when the failure starts mid-window** (`failover-down-after-partial`, the one failing run). That run started right after a 30%-error run, so the breaker's 30 s window already held ~2,000 outcomes at ~30% failures. Mock A went fully down at 22:30:15.7 and the breaker opened at 22:30:18.67: 2.9 s and ~580 requests later (585 attempts on mock A). With the retry budget limiting retries to 20%, 465 of those requests got 502 (59, 160, 160 and 107 per second in the gateway access log), and none after it opened. See "Issues found".
- Failover added no visible latency: p99 stayed at 3.03–3.18 ms in every in-Docker run.

### 2b. Failover after the breaker and retry-budget changes (v2)

`./loadtest/run.sh host`, 2026-12-05T23:06:14Z → 23:10:59Z. Issues 1 and 2 below were fixed in commits `788e7c1` (sliding-window breaker with a consecutive-failures trip) and `5568f3a` (the first move to a different target is not charged to the retry budget). The compose images still run the old code, so these runs use a build of this branch on the host before it was rebased onto the Postgres store work (commit `053d4e2`, now `6dff985`) (`:8082`) against the compose stack's mocks and Redis, with the breaker and retry settings `deploy/gateway.yaml` had then (`min_requests: 5`, not shared) plus the new `consecutive_failures: 20` default (`loadtest/host/shipped.yaml`). Host latencies are not comparable with the in-Docker rows (the ablation runs above show the same ~0.5 ms difference at p50).

Before (compose gateway, tumbling window) and after (host build, sliding window), same load and faults:

| Case | Run (UTC) | Client success | 502s | Upstream load factor | Mock A attempts | Breaker opened | Thresholds |
|---|---|---:|---:|---:|---:|---|---|
| 30% errors, before | `failover-partial` 22:29:35–22:30:15 | 90.28% | 778 | 1.201 | 8001 | never | pass |
| 30% errors, after | `failover-partial-v2` 23:06:14–23:06:54 | 100.00% | 0 | 1.298 | 8001 | never | pass |
| down after 30% run, before | `failover-down-after-partial` 22:30:15–22:30:55 | 94.19% | 465 | 1.015 | 585 | after 2.9 s | **fail** |
| down after 30% run, after | `failover-down-after-partial-v2` 23:06:54–23:07:34 | 100.00% | 0 | 1.003 | 22 | after 0.1 s | pass |
| down, fresh window, before | `failover-down-fresh-window` 22:36:08–22:36:49 | 99.96% | 3 | 1.000 | 7 | first requests | pass |
| down, fresh window, after | `failover-down-fresh-window-v2` 23:08:11–23:08:51 | 100.00% | 0 | 1.001 | 7 | after 20 ms | pass |

- **A mid-window outage is now caught in 20 requests.** In `down-after-partial-v2` the breaker opened 0.1 s after mock A went down (23:06:54.70Z), on the 20th consecutive failure, although the window still held ~40 s of 30%-error history. Mock A then saw only half-open probes (22 attempts in all, against 585 before). Every failure in that gap failed over to mock-b for free, so no request got a 502.
- **No false trip at a steady 30% error rate.** The breaker stayed closed through 8,001 requests at 30% errors (no state change in the host gateway's log).
- **Failover costs more upstream load, by design.** Each primary failure now gets one try on mock-b, so the load factor is 1.30× at 30% errors (the 1.31× of the no-budget ablation) instead of 1.20×, in exchange for 0 instead of ~780 failed requests. Same-target retries and third attempts are still charged, so with every target failing the cap stays near 1 + `budget_ratio` (unit test `TestRetryBudgetChargesAttemptsBeyondTheSecond`).

**Routing strategies and hedging with a slow primary** (`VARIANT=slow`: mock A answers every request after 200 ms without errors; mock-b is instant):

| Run (UTC) | Route config | Served by A / B | Upstream load factor | Hedges | p50 / p95 / p99 (ms) | Thresholds |
|---|---|---|---:|---:|---|---|
| `failover-slow-priority-v2` 23:08:51–23:09:39 | `priority` (default) | 7998 / 0 | 1.000 | 0 | 202.58 / 205.77 / 214.41 | fail (2 dropped iterations) |
| `failover-slow-least-latency-v2` 23:09:39–23:10:19 | `strategy: least_latency` | 2 / 7999 | 1.000 | 0 | 2.37 / 3.05 / 3.89 | pass |
| `failover-slow-hedge-v2` 23:10:19–23:10:59 | `hedge_after: 50ms` | 6394 / 1607 | 1.201 | 1607 | 202.75 / 205.00 / 205.96 | pass |

- **`least_latency` routes around a slow target.** After its first request measured mock A at ~200 ms, mock-b served everything; mock A got one more request when its average went stale after 30 s (max latency 207.52 ms). The priority baseline's only failed threshold was 2 iterations k6 dropped while it started VUs for the 200 ms responses.
- **Hedging is capped by the retry budget.** 1,607 requests (20.1%, the `budget_ratio`) hedged to mock-b after 50 ms and every hedge won; the other 80% had no retry token and waited for mock A, so p50–p99 did not move. Hedging suits occasional stragglers, where the hedged fraction covers the slow tail; a target that is slow on every request is a job for `least_latency`. The losing attempt is cancelled and only the winner is billed, but the upstream may still have done (and charged for) the cancelled work.

## 3. Distributed rate limits and budgets across replicas

`loadtest/ratelimit.js`, three runs, Redis state reset before each (`ratelimit-1` 22:33:39–22:33:40, `ratelimit-2` 22:33:40–22:33:40, `ratelimit-3` 22:33:40–22:33:41; all thresholds passed). Each run fires two concurrent bursts, one request per VU, odd VUs to gateway 8080 and even VUs to gateway 8081, both sharing one Redis.

| Run | RPM burst: requests | Team RPM | 200 | 429 | Other | Admitted on replica 1 / 2 | Burst spread |
|---|---:|---:|---:|---:|---:|---|---:|
| 1 | 200 | 25 | 25 | 175 | 0 | 13 / 12 | 0–27 ms |
| 2 | 200 | 25 | 25 | 175 | 0 | 12 / 13 | 0–32 ms |
| 3 | 200 | 25 | 25 | 175 | 0 | 14 / 11 | 0–8 ms |

| Run | Budget burst: requests | Budget (micro-USD) | Hold per request | 200 | 402 | Other | Admitted cost (client) | Redis `spent` / `reserved` after |
|---|---:|---:|---:|---:|---:|---:|---:|---|
| 1 | 200 | 10,000 | 321 | 32 | 168 | 0 | 9,696 | 9,696 / 0 |
| 2 | 200 | 10,000 | 321 | 32 | 168 | 0 | 9,696 | 9,696 / 0 |
| 3 | 200 | 10,000 | 321 | 32 | 168 | 0 | 9,696 | 9,696 / 0 |

**What this shows.** The token bucket is atomic across replicas: with 200 simultaneous requests split over two gateways, exactly 25 (the RPM) were admitted in every run, divided between the replicas differently each time, and all 175 others got 429. A token refills every 2.4 s, and every burst started within 32 ms, so no refill could have inflated the count. Budgets never overspent: each request held its worst case (321 micro-dollars), 32 were admitted (more than ⌊10000/321⌋ = 31, because holds released by early finishers made room for one more), and the real cost, 9,696, stayed under 10,000. The client-side cost matched Redis exactly, and `reserved` returned to 0, so no hold leaked.

## Issues found

Found with the 2026-12-05 compose images. Issues 1 and 2 are fixed and re-measured in [section 2b](#2b-failover-after-the-breaker-and-retry-budget-changes-v2); issue 3 remains.

1. **Fixed in `788e7c1`: breaker detection depended on where in its window a failure started.** `Breaker.Record` (`internal/router/breaker.go`) counts outcomes in a tumbling 30 s window and trips on the cumulative failure share. A target that hard-fails late in a busy window needs enough failures to pull the whole window's share to 50%: 2.9 s and ~580 requests at 200 req/s here, during which the 20% retry budget turns ~80% of requests into 502s (`failover-down-after-partial`). The opposite also happens: right after a window resets (or the breaker closes), `min_requests: 5` judges the target on a handful of outcomes. In two short trial runs before the recorded ones (gateway 1 log, 22:09:01Z and 22:10:13Z–22:10:43Z), a 30% error rate opened the breaker within the first few requests, and a failed half-open probe kept it open; a quick simulation of the trip rule gives ~32% odds per window of tripping at 30% errors. A sliding window or a decaying failure rate, plus a larger `min_requests`, would make detection independent of window position. The fix is a sliding window of 10 buckets plus a trip on 20 consecutive failures; for the small-sample risk right after the breaker closes, `deploy/gateway.yaml` now sets `min_requests: 20` (a simulated ~7% chance of a false trip at 30% errors, against ~33% at 5). The v2 runs in section 2b used 5.
2. **Fixed in `5568f3a`: the retry budget treated failover to a different target as a retry.** With a healthy fallback, the budget made 10% of requests fail at 30% primary errors and 80% fail with the primary down when the breaker was not open (ablation). The breaker hides this once it opens, but not in the gap described in issue 1. Exempting the first move to a different target, or budgeting only same-target retries, would keep the amplification cap without failing requests the fallback could serve.
3. **The retry budget only refills with traffic.** After the 30% runs drained it, it stayed empty through 35 s of idle time, so the first failures of the next run had no retry tokens (the 3 failed requests in `failover-down-fresh-window`). Minor.

No errors, leaks or saturation were seen below 4,000 req/s: none of the 226,670 gateway-1 log lines Docker kept for the overhead window (22:13–22:29Z) was a warning or error, `gateway_redis_errors_total` stayed at zero on both replicas, every budget hold was settled (`reserved` 0 for every team after ~1.2 million requests), and after the runs gateway 1 was back to 21 goroutines and a 21 MB heap with 0 in-flight requests.

## Caveats

- One laptop runs everything: k6, both gateways, both mocks, Redis, Prometheus, Grafana and Jaeger. They compete for the same 10 cores, and other work on the laptop at the time (including builds by other tools) adds noise. Each configuration ran once (the 30% failover case three times); differences under ~1 ms are within noise.
- Docker Desktop networking (a port forward from macOS into the VM) is on both the direct and the gateway path; the gateway path has one more hop inside Docker. On Linux, or in production networking, absolute numbers will differ.
- The mock answers instantly with a fixed 20-token response. Real providers take hundreds of milliseconds to seconds, which hides overhead of this size; these numbers isolate the gateway's own cost and are not end-to-end LLM latency.
- Overhead is a difference of percentiles from two separate stages, not a per-request measurement.
- Every request is traced and exported to Jaeger, and access-logged; that cost is included.
- Breakers and the retry budget are per replica and in memory (sharing breaker trips over Redis, `circuit_breaker.shared`, was off); failover runs used only gateway 1.
- Numbers are relative: use them to compare the gateway with and without a hop, or one configuration with another, not as a throughput promise.

## Candidate resume bullets

- Load-tested a Go LLM gateway with k6: at 100–3,000 req/s against a zero-latency mock upstream, the full request path (auth, two Redis Lua admission calls, budget settlement, tracing) added at most 1.0 ms at p50 and 7.6 ms at p99 over calling the upstream directly, across 396,006 gateway requests with zero errors.
- Verified distributed rate limiting across two gateway replicas sharing Redis: 200 concurrent requests against a 25 RPM limit admitted exactly 25 in 3 of 3 runs, and a $0.01 monthly budget under 200 concurrent requests never overspent ($0.009696 admitted, every hold settled).
- Measured failover with fault injection: the retry budget held upstream amplification at 1.20× under a 30% primary error rate (1.31× without it; 2.00× with the primary down and no breaker or budget), the circuit breaker kept 99.96% success with the primary fully down, and the tests exposed a breaker-window flaw that let a mid-window outage cause 465 failed requests over 2.9 s.
- Fixed the flaws the load tests found: a sliding-window circuit breaker with a consecutive-failures trip cut detection of a mid-window outage from 2.9 s to 0.1 s (20 requests), and exempting the first failover from the retry budget took a 30% primary error rate from 90.3% to 100% client success, at 1.30× upstream load.
