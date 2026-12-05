# llm-gateway

A self-hosted gateway that every LLM request in an organization runs through.

Clients talk to one **OpenAI-compatible** endpoint. The gateway authenticates the caller with a virtual API key, enforces **per-team rate limits and budgets**, routes the request to a provider (**OpenAI, Anthropic, or a local Ollama model**), **fails over** when a provider is slow or down, and records **metrics and traces** for every request.

## Why

Once more than one team ships LLM features, the same problems show up everywhere:

- One team's batch job uses up the shared provider rate limit, and everyone else gets 429s.
- Nobody knows which team spent what until the invoice arrives.
- A provider has an outage, and every feature that depends on it goes down too.
- Latency, token throughput and error rates are spread across five dashboards, or missing entirely.

A gateway solves these once, in infrastructure, instead of in every service.

## Architecture

```mermaid
flowchart LR
    C[Client / OpenAI SDK] -->|HTTP + SSE| LB[nginx load balancer]
    LB -->|round robin, passive health checks| A

    subgraph GW[Gateway replicas x2, stateless]
      A[Auth: hashed virtual key] --> L[Rate limits: RPM / TPM]
      L --> B[Budget hold]
      B --> R[Router: target chain]
      R --> CB{Circuit breaker per target}
      CB --> P[Provider adapters]
      P --> S[Settle: real usage + cost]
    end

    L <--> RD[(Redis)]
    B <--> RD
    S --> RD
    A <-.->|store: postgres| PG[(Postgres: teams, keys, usage ledger)]
    S -.-> PG
    P --> O[OpenAI]
    P --> AN[Anthropic]
    P --> OL[Ollama]
    P --> M[Mock provider: fault injection]
    GW -->|/metrics| PR[Prometheus] --> GF[Grafana]
    GW -->|OTLP| J[Jaeger] --> GF
```

What happens to each request:

1. **Authenticate.** `Authorization: Bearer gw-...` is SHA-256 hashed and looked up. Config stores only hashes.
2. **Admit.** One Redis Lua script charges every token bucket the request draws from (team and key, requests and tokens), either all of them or none. Token cost is estimated as prompt plus `max_tokens`.
3. **Hold budget.** The worst-case cost is reserved against the team's monthly budget. A request is admitted only if `spent + reserved + estimate ≤ limit`.
4. **Forward.** The request walks the route's target chain. Retryable failures (5xx, 429, timeouts, dropped connections) move to the next target. Targets with an open circuit are skipped.
5. **Settle.** The token estimate and the budget hold are replaced with the usage the provider actually reported.

## Quickstart

Requirements: Go 1.26+, Docker, and [Ollama](https://ollama.com) on the host.

```bash
ollama pull llama3.2
make up          # 2 gateway replicas behind nginx, mock providers, Redis, Postgres, Prometheus, Grafana, Jaeger
```

```bash
curl localhost:8000/v1/chat/completions \
  -H "Authorization: Bearer gw-dev-search" \
  -d '{"model": "local", "messages": [{"role": "user", "content": "Hello!"}]}'
```

Any OpenAI SDK works unmodified:

```python
from openai import OpenAI
client = OpenAI(base_url="http://localhost:8000/v1", api_key="gw-dev-search")
for chunk in client.chat.completions.create(model="local", stream=True,
        messages=[{"role": "user", "content": "Count to five"}]):
    print(chunk.choices[0].delta.content or "", end="")
```

| | |
|---|---|
| Gateway (load balancer over both replicas) | http://localhost:8000 |
| Replicas, direct (load tests, per-replica checks) | http://localhost:8080, http://localhost:8081 |
| Grafana dashboard | http://localhost:3000/d/llm-gateway |
| Jaeger traces | http://localhost:16686 |
| Prometheus | http://localhost:9090 |
| Mock provider faults | http://localhost:9000/admin/faults |

To use the real cloud providers, copy `.env.example` to `.env`, add your keys, and add their targets to a route in `deploy/gateway.yaml`.

## Failover demo

The `demo` route sends traffic to the mock provider first and falls back to Ollama:

```bash
./scripts/failover-demo.sh
```

The script makes the mock fail every request. The first 20 requests show `X-Gateway-Attempts: 2` (the mock failed, Ollama served). Then the mock's circuit breaker opens and requests go straight to Ollama (`attempts: 1`). After the mock recovers and the open period ends, half-open probes close the breaker and traffic returns to the mock. Every step shows up in Grafana and Jaeger.

## Benchmarks

Measured with k6 on one laptop against the compose stack, with a zero-latency mock upstream ([full results and method](docs/BENCHMARKS.md), scripts in [`loadtest/`](loadtest/README.md)):

- **Overhead (final build):** at 100 to 3,000 req/s the gateway adds at most 1.38 ms p50 and 4.80 ms p99 over calling the upstream directly, with 0 failed requests in 396,008. Through the nginx load balancer at 1,000 req/s: 0.02 ms p50 and 0.07 ms p99 (non-streaming). Streaming tops out between 4,000 and 5,000 req/s on the laptop.
- **Distributed limits:** 200 concurrent requests split across two replicas against a 25 RPM key admit exactly 25, in 3 of 3 runs on the first build and 3 of 3 on the final one; a $0.01 budget never overspends (9,696 of 10,000 micro-dollars, every hold settled).
- **Failover:** with 30% primary errors and a healthy fallback, 100% of requests succeed at 1.30x upstream load (90.3% at 1.20x before the first failover stopped counting as a retry); a primary that goes down mid-window is cut off after 20 requests (0.1 s at 200 req/s, against 2.9 s and 465 failed requests with the old tumbling window), with 0 failed requests.
- **Routing:** with a primary that takes 200 ms, `least_latency` serves 99.97% of requests from the fast fallback (p99 3.9 ms against 214 ms).

## Configuration

Everything lives in one YAML file. See [`config.example.yaml`](config.example.yaml) for local runs and [`deploy/gateway.yaml`](deploy/gateway.yaml) for the compose stack.

```yaml
routes:
  smart:
    targets: [anthropic/claude-sonnet-5-5, openai/<model>, ollama/llama3.2]
  fast:
    targets: [openai/<model>, anthropic/claude-haiku-5-5]
    strategy: least_latency   # or priority (default), weighted with weights: [3, 1]

teams:
  - id: search
    rpm: 60
    tpm: 100000
    monthly_budget_usd: 50
    soft_limit_pct: 80
    keys:
      - id: search-prod
        hash: sha256:...      # go run ./cmd/gwctl genkey
        models: [smart]       # optional allowlist
```

### Admin API

With `store: postgres`, teams, keys and a usage ledger live in Postgres, and the YAML file is a first-boot seed: teams and keys whose IDs are not in Postgres yet are inserted on startup, and existing rows (with their admin changes) are left alone. Setting `GATEWAY_ADMIN_TOKEN` enables `/admin` for managing them without a restart; `gwctl` is its client:

```bash
export GATEWAY_ADMIN_TOKEN=gw-dev-admin   # the compose stack's dev-only token
go run ./cmd/gwctl team create ml -rpm 60 -budget-usd 25
go run ./cmd/gwctl key create ml -name laptop    # the key is shown once
go run ./cmd/gwctl usage ml -group-by day
go run ./cmd/gwctl key revoke key_...
```

| Route | |
|---|---|
| `POST`, `GET /admin/teams`; `PATCH /admin/teams/{id}` | create, list, change limits and budget |
| `POST /admin/teams/{id}/keys`; `DELETE /admin/keys/{id}` | create a key, revoke it |
| `GET /admin/teams/{id}/usage?from=&to=&group_by=model\|day` | requests, tokens and cost from the ledger |

A revoked key or changed limit applies on the next request at the replica that handled the call, and within `postgres.key_cache_ttl` (30s by default, at most 60s) on every other replica. Details: [internal/admin](internal/admin/README.md).

## Design decisions

**Atomic multi-bucket rate limiting.** Checking the team and key buckets separately lets two replicas each pass a check and then both spend the last slot. A single Lua script reads, refills and decrements every bucket in one step, and changes nothing if any bucket is short. It uses Redis server time, so clock skew between replicas doesn't matter. Bucket keys share a `{team}` hash tag so the script also works on Redis Cluster.

**Estimate, then reconcile tokens.** Tokens-per-minute must be charged before the response exists. The gateway charges prompt plus `max_tokens` and refunds the difference once the provider reports real usage. An under-estimate puts the bucket into debt, which delays that team's next request.

**Reserve-then-settle budgets.** This works like a card authorization hold. Concurrent requests can't overspend, because each one reserves its worst case: the estimated tokens at the most expensive target in its chain. Money is stored as `int64` micro-dollars, never floats. Every hold also expires: if a replica dies before settling, a sweeper on any replica releases the hold once it is older than the longest a request can run.

**Streaming failover has a deadline: the first byte.** The gateway waits for an upstream's first chunk, bounded by `first_token`, before committing to that target. Until then it can fail over. After that, the response belongs to that target, and a failure can only be reported in-band as an SSE error event.

**Retries are budgeted.** If 30% of requests fail and each is retried twice, an outage multiplies load on the providers that are still healthy. The retry budget caps sustained retries at about 20% of traffic. The first move from a failed target to a different one is free: charging it made load tests fail 10% of requests at 30% primary errors although the fallback was healthy. That free move bounds upstream load at 2x before a breaker opens; retries of the same target and any third attempt are charged. Moving to a different target happens immediately; retrying the same target waits a full-jitter backoff.

**Strategies pick the first target; the chain stays the fallback.** `weighted` splits traffic by weight and `least_latency` starts on the target with the lowest moving average of recent latency (time to first token for streams). Either way the rest of the chain follows in configured order, so failover works the same under every strategy. A target with no recent sample is explored by one request, so a target that was slow once is measured again rather than avoided forever.

**Hedged requests cut tail latency, within the retry budget.** With `hedge_after` set on a route, an attempt that has produced no output (no response, or no first chunk of a stream) by then gets company: the next target starts alongside it, and whichever answers first is used while the other is cancelled. A cancelled loser is not a breaker failure. Hedges are charged to the retry budget, so a slow provider cannot double traffic, and only the winner is billed to the team; a loser may still have cost prompt tokens upstream, which the gateway cannot see and counts as the operator's cost of hedging (`gateway_hedges_total`).

**Circuit breakers per target.** A target whose failure rate crosses a threshold is skipped for `open_duration`. Requests then fail over immediately instead of each waiting for a timeout. Half-open probes decide when to trust the target again. The failure rate is measured over a sliding window of 10 buckets, so it never restarts from a handful of samples at a window boundary; a run of `consecutive_failures` opens the breaker at once, because a rate over 30 seconds takes seconds to notice that a target went from flaky to down. Breakers live in each replica's memory; with `shared: true`, a replica whose breaker opens announces it over Redis pub/sub and the others open theirs for the same time, so one replica's evidence spares every replica its own failures. Only opening is shared, and it is best effort: each replica still trips and recovers on its own.

**The ledger never slows a request.** Each request queues one usage row on a bounded channel, and a background writer inserts batches with `COPY`. If Postgres stalls the queue fills and rows are dropped and counted rather than delaying responses. Redis stays the admission-time copy of budget spend; a periodic reconcile raises it to the ledger's sum after Redis loses data, and never lowers it, since the ledger trails Redis by the rows still queued.

**Fail-open by default.** If Redis is down, requests are served unmetered and the gap is counted in `gateway_redis_errors_total`. Set `failure_mode: fail_closed` if overspending is worse than downtime.

**Low-cardinality metrics.** Labels are only teams, targets and status codes, which are all bounded by config. A client can name a concrete `provider/model` only if a route targets it or the provider lists it under `models`; anything else is a 404, so callers cannot mint new label values or breakers. Exemplars on the latency histograms link a slow bucket in Grafana straight to its trace in Jaeger.

## Observability

- **Metrics:** requests by status, latency, time to first token, upstream attempts by outcome, failovers, hedges, tokens and cost by team and target, rate-limit and budget rejections, budget utilization, orphaned budget holds released, circuit state, Redis errors.
- **Traces:** one span per request, with child spans for admission, every upstream attempt (`gen_ai.*` attributes) and settlement. Incoming `traceparent` headers are honored.
- **Alerts:** multi-window burn-rate alerts for a 99.5% availability SLO, an alert when a circuit stays open, and a near-budget alert.
- **Logs:** one JSON access line per request with IDs, tokens and cost. Prompts and completions are never logged.

## Development

```bash
make test    # go test -race ./...
make run     # run the gateway on the host against `make up`'s Redis
```

Tests never call real providers. Upstreams are `httptest` servers, Redis is `miniredis` and Postgres is a throwaway container (testcontainers-go; those tests skip without Docker), including concurrency tests showing that racing requests can't over-admit rate limits or overcommit budgets.

Contributing: [docs/CONTRIBUTING.md](docs/CONTRIBUTING.md) for setup and workflow, [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for the request flow and code map.

## Roadmap

- [x] OpenAI-compatible proxy with streaming
- [x] Anthropic adapter (text messages, streaming)
- [x] Virtual keys, teams, model allowlists
- [x] Distributed RPM / TPM limits
- [x] Monthly budgets with reserve/settle
- [x] Fallback chains, retry budget, circuit breakers, first-token timeout
- [x] Prometheus, OpenTelemetry, Grafana, SLO alerts
- [x] Load-test results (k6) and gateway overhead benchmarks
- [x] Postgres usage ledger and admin API for teams and keys
- [x] Tool calling through the Anthropic adapter
- [x] Release budget holds orphaned by a crashed replica
- [x] Weighted and latency-aware routing, hedged requests
- [x] Multiple gateway replicas behind a load balancer in compose
