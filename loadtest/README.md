# Load tests

[k6](https://k6.io) scripts that measure the gateway against the compose stack. Results from one laptop are in [docs/BENCHMARKS.md](../docs/BENCHMARKS.md).

All traffic goes to the two mock providers. The load-test keys may only use the `bench` route (`mock/mock-large` → `mock-b/mock-large`), so nothing here can reach Ollama or a cloud provider.

## Prerequisites

- The compose stack: `make up` (or `docker compose -f deploy/docker-compose.yml up --build -d`). The load tests use:

  | Service | Host port | Role |
  |---|---|---|
  | `gateway` | 8080 | gateway replica 1 |
  | `gateway-2` | 8081 | gateway replica 2, same config and Redis |
  | `mock` | 9000 | primary mock (`/admin/faults`) |
  | `mock-b` | 9001 | fallback mock |
  | `redis` | 6380 | shared limits and budgets |

- k6 v2 (`k6 version`). Only k6 core modules are used, no extensions.
- Go, only for `run.sh ablation` (builds the gateway to run it on the host). On macOS, if linking fails: `export SDKROOT=/Library/Developer/CommandLineTools/SDKs/MacOSX26.5.sdk`.

Dev keys and teams (in `deploy/gateway.yaml`, stored as sha256 hashes):

| Key | Team | Limits | Used by |
|---|---|---|---|
| `gw-dev-loadtest` | `loadtest` | 1,000,000 RPM, no TPM, no budget | overhead, failover |
| `gw-dev-limited` | `limited` | 25 RPM | ratelimit (rpm) |
| `gw-dev-budget` | `budget` | $0.01 monthly budget | ratelimit (budget) |

## Running

```bash
./loadtest/run.sh                    # overhead, failover, ratelimit (about 15 minutes)
./loadtest/run.sh overhead           # or one or more of: overhead failover ablation ratelimit
```

`run.sh` writes to `loadtest/results/` (override with `RESULTS_DIR`): a text report `<test>.txt` from each script, k6's `--summary-export` JSON `<test>.k6-summary.json`, and `runs.log` with the UTC start and end of every run and its exit code. A threshold failure makes k6 exit non-zero; `run.sh` carries on with the other tests and exits 1 at the end.

Each script also runs on its own with `k6 run`, as shown below. Scripts that change mock faults restore the previous faults in `teardown`.

## The tests

### `overhead.js`: gateway latency overhead

```bash
k6 run loadtest/overhead.js                                   # RATES=100,500,1000,2000,3000 STAGE=30s
RATES=4000,5000 STAGE=20s LABEL=saturation k6 run loadtest/overhead.js
```

Sends the same request (`max_tokens: 20`, one short message) straight to the mock's OpenAI-compatible endpoint (`:9000`, model `mock-large`) and through gateway 1's `bench` route, at fixed arrival rates (`constant-arrival-rate`), non-streaming and streaming. Stages run one after another after a 10s warm-up: for each rate, direct then gateway, non-streaming then streaming. Both mocks are set to zero latency (`latency_ms`, `ttft_ms` and `tokens_per_sec` 0) for the run.

Reports per stage: achieved requests/s, error rate, dropped iterations, p50/p95/p99/max latency (full response; for streams, also time to first byte), and **overhead = gateway − direct** per percentile.

Thresholds per stage: error rate < 1%, checks > 99% (status 200, complete body, served by the mock), at least 99% of the target requests sent, dropped iterations < 1%, gateway p99 < 50 ms (`P99_LIMIT_MS`).

### `failover.js`: failover under load

```bash
VARIANT=partial k6 run loadtest/failover.js    # mock A: 30% of requests -> 503
VARIANT=down    k6 run loadtest/failover.js    # mock A: every request -> 503
```

200 req/s (`RATE`) for 40s (`DURATION`) through gateway 1's `bench` route while mock A fails. Setup first sends healthy requests until mock A's circuit is closed, so runs can follow each other. `run.sh` also waits 35s before `down`, so it starts in a fresh breaker window: right after `partial`, the breaker takes seconds to notice a hard-down primary (see Issues found in [docs/BENCHMARKS.md](../docs/BENCHMARKS.md)).

Reports client success rate, who served (mock A or mock-b), 502/503 counts, attempts per request from `X-Gateway-Attempts`, upstream attempts per target from the gateway's own `gateway_upstream_attempts_total`, the **upstream load factor** (upstream attempts / client requests) and latency.

Thresholds: `partial` success ≥ 85% and ≤ 1.25 attempts per request; `down` success ≥ 99% and ≤ 1.05 attempts per request; no status other than 200/502/503; p99 < 100 ms. Override with `MIN_SUCCESS`, `MIN_ATTEMPTS`, `MAX_ATTEMPTS`.

#### Ablation: breaker and retry budget switched off

```bash
./loadtest/run.sh ablation
```

The circuit breaker usually opens before the retry budget matters. To measure each mechanism alone, `run.sh ablation` builds the gateway, runs it on the host on `:8082` with a config from `loadtest/ablation/`, and repeats both failover variants against it (`GW1=http://localhost:8082 LABEL=...`):

- `no-breaker.yaml`: breaker can never trip; the retry budget is as shipped (20% of traffic, burst 10).
- `no-breaker-no-retry-budget.yaml`: breaker and retry budget both effectively off.

### `ratelimit.js`: distributed limits across replicas

```bash
./loadtest/run.sh ratelimit                      # 3 runs (RUNS), state reset before each
N=200 R=25 BUDGET_N=200 k6 run loadtest/ratelimit.js
```

Two bursts at once, each request fired by its own VU, odd VUs to gateway 8080 and even VUs to 8081:

- **rpm**: `N` requests for `gw-dev-limited` (team RPM `R` = 25). Asserts exactly `R` get 200 and `N − R` get 429, and that the burst started within half a refill interval (a token refills every 60/R s).
- **budget**: `BUDGET_N` requests for `gw-dev-budget` ($0.01 = 10,000 micro-dollars; each request holds 321 micro-dollars). Asserts the cost of the admitted requests, priced from the `usage` they returned, is ≤ the budget, that at least ⌊10000/321⌋ = 31 were admitted, and that the rest got 402. `run.sh` then prints the Redis budget hash: `reserved` must be back to 0 and `spent` must equal the client-side cost.

Both need fresh state: a full bucket and an unused month. `run.sh` deletes `rl:{limited}:*` and `budget:{budget}:*` in Redis before each run. Without it, wait 60s between runs for the bucket, and delete the budget key by hand:

```bash
docker compose -f deploy/docker-compose.yml exec redis redis-cli --scan --pattern 'budget:{budget}:*'
docker compose -f deploy/docker-compose.yml exec redis redis-cli DEL 'budget:{budget}:2026-12'
```

## Watching a run

Grafana (http://localhost:3000/d/llm-gateway) and Prometheus scrape both replicas; Jaeger (http://localhost:16686) has a trace per request. Use the UTC windows in `results/runs.log`.
