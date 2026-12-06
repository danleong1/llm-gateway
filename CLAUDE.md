# CLAUDE.md

LLM gateway in Go 1.26 (`github.com/danleong1/llm-gateway`): an OpenAI-compatible proxy that adds virtual API keys grouped into teams, Redis-backed RPM/TPM limits, monthly budgets, fallback routing with retries and circuit breakers, Prometheus metrics and OpenTelemetry traces.

`README.md` is the user-facing overview. A local, uncommitted `SPEC.md` may exist with the full design; treat it as the source of intent when present, and the code as the source of truth for what is built.

## Quick Start

- Prereqs: Go 1.26+, Docker, [Ollama](https://ollama.com) on the host (`ollama pull llama3.2`)
- Full stack: `make up` (two gateway replicas behind nginx on 8000, direct on 8080/8081; mock providers, Redis, Postgres, Prometheus, Grafana, Jaeger)
- Gateway on the host against the stack's Redis: `make run` (uses `config.example.yaml`; stop the compose gateway first, both bind 8080)
- Smoke test: `curl localhost:8080/v1/chat/completions -H "Authorization: Bearer gw-dev-search" -d '{"model":"local","messages":[{"role":"user","content":"hi"}]}'`
- Setup, ports and the failover demo: [docs/CONTRIBUTING.md](docs/CONTRIBUTING.md)

Ollama runs natively on the host (not in Docker) so it can use the Mac GPU. Containers reach it at `host.docker.internal:11434`.

## Common Commands

```bash
make build        # go build -o bin/ ./cmd/...
make test         # go test -race ./...
make vet          # go vet ./...
make run          # go run ./cmd/gateway -config config.example.yaml
make up / down    # docker compose stack in deploy/
go run ./cmd/gwctl genkey       # new virtual key + the hash to put in config
go run ./cmd/gwctl team list    # admin API client (store: postgres, GATEWAY_ADMIN_TOKEN)
./scripts/failover-demo.sh      # failover and breaker recovery against the stack
```

macOS: if `go test -race` fails to link with an SDK `.tbd` error, `export SDKROOT=/Library/Developer/CommandLineTools/SDKs/MacOSX26.5.sdk` (the CLT linker is older than the default SDK).

## Directory Map

```
cmd/gateway                  gateway binary (-config flag)
cmd/mock-provider            OpenAI-compatible fake LLM with runtime fault injection (:9000)
cmd/gwctl                    genkey / hash helpers; team, key and usage commands against /admin
internal/gateway             HTTP front door: auth, admission, forwarding, settlement, observe
internal/ratelimit           Redis token buckets (take.lua, adjust.lua)
internal/budget              monthly reserve-then-settle budgets, reconciled with the ledger
internal/router              circuit breaker, retry budget, backoff
internal/providers           Provider interface, error classification, SSE reader
internal/providers/*         adapters: openaicompat (OpenAI, Ollama, mock), anthropic
internal/store               Postgres: migrations, teams, keys, partitioned usage ledger
internal/admin               /admin API for teams, keys and usage
internal/usage               batched, non-blocking usage-ledger writer
internal/{auth,config,openai,pricing,telemetry}
deploy/                      docker compose, gateway.yaml, nginx load balancer, prometheus, grafana
scripts/failover-demo.sh     scripted failover demo
docs/                        architecture and contributing docs
```

## Domain Docs

Rules for each area live in these docs, not in this file. Read the one for the area you are changing before you write code, and fix it in the same change if the code it names has moved.

- **Request flow and owners:** [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md). Which single function owns each decision.
- **Forwarding and admission:** [internal/gateway/README.md](internal/gateway/README.md).
- **Rate limits:** [internal/ratelimit/README.md](internal/ratelimit/README.md).
- **Budgets:** [internal/budget/README.md](internal/budget/README.md).
- **Postgres store, admin API, usage ledger:** [internal/store/README.md](internal/store/README.md), [internal/admin/README.md](internal/admin/README.md), [internal/usage/README.md](internal/usage/README.md).
- **Breakers, retries, backoff:** [internal/router/README.md](internal/router/README.md).
- **Setup, ports, adding a provider:** [docs/CONTRIBUTING.md](docs/CONTRIBUTING.md).

Each of those packages has a nested `CLAUDE.md` that points at its README.

## Critical Rules

One line each. The docs above hold the details.

1. **Money is `int64` micro-dollars** → Never floats for spend, holds or limits. Convert only at the edges (`monthly_budget_usd` → `Team.MonthlyBudgetMicros` in `config.Parse`, the cost metrics).
2. **Metric labels are bounded by config** → Teams, targets, routes, status codes, fixed enums. Never a key ID, request ID or user.
3. **Never log prompts, completions or keys** → Keys exist only as `sha256:` hashes (`auth.HashKey`). Logging a key ID is fine.
4. **Client errors are OpenAI-shaped** → Write them with `openai.WriteError`. After a stream commits, use the in-band SSE error event (`writeStreamError`).
5. **Rate-limit changes go through the Lua scripts** → One `Limiter.Take` per request charges every bucket, all or none. See [ratelimit README](internal/ratelimit/README.md).
6. **Buckets use Redis server `TIME` only** → Never pass a gateway clock into a rate-limit script.
7. **Every Redis key for a team keeps the `{team}` hash tag** → `rl:{team}:...` and `budget:{team}:...`, so multi-key scripts stay on one Cluster slot.
8. **Budgets are reserve-then-settle** → Every `Monthly.Reserve` is followed by exactly one `Monthly.Settle` on every path. See [budget README](internal/budget/README.md).
9. **Admission is undone if a later step rejects** → `admit` refunds the TPM charge when the budget hold fails; keep that pairing when adding steps.
10. **Streaming failover only before the first chunk is written** → After that the target is committed and errors go in-band. See [gateway README](internal/gateway/README.md).
11. **Every `Breaker.Allow` that returns true gets exactly one `Breaker.Record`** → Including paths that bail out before the call.
12. **Redis-down behaviour follows `redis.failure_mode`** → Admission errors go through `redisDown`; settlement errors are logged and counted, never fail the response.
13. **Tests never call real providers** → `httptest` upstreams, `miniredis`, and a real Postgres from `storetest`; the gateway harnesses are `newHarness` and `newStoreHarness` in `internal/gateway`.
14. **`go test -race ./...` must pass** → `make test`.
15. **A fix's test must fail without the fix** → Revert the fix, watch it go red for the bug's reason, restore it.
16. **Tests pin behaviour** → New behaviour and fixes both get assertions, including edge cases (zero limits, unlimited budgets, empty streams, client disconnects).
17. **One rule, one function** → Find the function that owns a decision (table in [ARCHITECTURE.md](docs/ARCHITECTURE.md#who-owns-each-decision)) and extend it. Never fork a near-copy.
18. **Standard library first** → Add a dependency only when it removes real complexity.
19. **No dead code** → Delete it; git has history.
20. **Comments match their neighbours** → Match the density around you. One line of *why* only where the code would mislead without it.
21. **Names are explicit** → Variables, functions and types say what they hold or do.
22. **3+ return values besides `error` → return a struct** → Callers read fields by name.
23. **Errors carry their kind** → Sentinels (`ErrExceeded`, `ErrExceedsCapacity`, `ErrUnauthorized`) are matched with `errors.Is`; upstream failures are `*providers.Error` with `Retryable` set by the adapter; add context with `fmt.Errorf("...: %w", err)` when the caller cannot tell where an error came from.
24. **Never commit `SPEC.md`, `.env` or real provider keys** → `.env` is gitignored; `SPEC.md` is excluded locally.
25. **Ledger writes never block the response** → `usage.Writer.Record` drops and counts when its queue is full; nothing on the request path waits for Postgres. See [usage README](internal/usage/README.md).

## Architecture (How Requests Flow)

`serveChat` in `internal/gateway/chat.go` runs every chat request:

authenticate → read and parse body → check the key's model allowlist → `resolve` targets → `admit` (`admitRate`, then `holdBudget`) → `forward` → `settle`, with `observe` deferred so metrics, span and access log are recorded on every exit.

Full walk-through, package map and decision owners: [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

## Tests

1. **A fix's test must fail without the fix.** Stash only the fix, run the test, confirm it fails for the reason the bug describes, then restore. Causes of tests that pass either way: the fixture never reaches the buggy branch, the fake upstream returns what the code expected rather than what a real provider sends, or the assertion checks a field the bug never touched.
2. **Fakes stop at the network.** Upstreams are `httptest.Server`s speaking the real wire format; Redis is `miniredis`. Do not stub `Limiter`, `Monthly` or `Provider` inside gateway tests: the harness exists so the Lua scripts and adapters run for real.
3. **Concurrency claims get a concurrency test.** Atomicity is pinned by `TestConcurrentTakersNeverOverAdmit` and `TestConcurrentReservationsNeverOvercommit`. Any change to a script or to how buckets or holds are built keeps those green and adds one if it opens a new race.
4. **Time-dependent logic takes an injected clock.** `Breaker.now` and `Monthly.now` are swapped in tests; `mr.SetTime` sets the time the Lua scripts read with `TIME`.

## Agent Behavior

1. **Push back on bad ideas** → Name the issue, explain the downside, propose an alternative.
2. **Surface assumptions** → State them before non-trivial work. Never silently fill in ambiguity.
3. **Stop when confused** → Conflicting patterns or unclear intent? Stop, name it, ask.
4. **Verify before claiming done** → `make vet` and `make test` pass and you have read the output.
5. **Fix bugs autonomously** → Read the failing test or log, find the cause, fix it.
6. **Re-plan when stuck** → If an approach keeps failing, stop and try a different angle or ask.
7. **Scope discipline** → Touch only what was asked. No adjacent cleanup or unsolicited refactors.

## Conflict Resolution

When rules conflict: **Security > Correctness > Scope > Style**

## When Stuck

1. Find the owner of the decision in [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md#who-owns-each-decision) and read its package README.
2. Look for the closest existing test in that package and mirror it.
3. Check `SPEC.md` (if present) for the intended design.
4. Ask the user.

## Workflow

**Understand → Discover → Execute → Verify → Learn**

1. Read the package README for the area you are changing before coding.
2. Find the existing pattern and the function that owns the decision; match it.
3. Implement, stating assumptions first. Write the test that pins the behaviour.
4. Verify: `gofmt -w` on changed files, `make vet`, `make test`.
5. If a doc named a function that has moved, or a rule turned out wrong, fix the doc in the same change.

## Pre-Submit Checklist

1. `gofmt -w <changed .go files>`
2. `make vet` passes with no output
3. `make test` passes (set `SDKROOT` as above if the race linker fails)
4. Every fix's test was seen red without the fix
5. No new or changed function returns three or more values besides `error`
6. No new metric label that is not bounded by config; no log field carrying prompt, completion or key text
7. Audit added comments: `git diff <base>...HEAD | grep -E '^\+\s*(//|--|#)'` and cut every one a neighbour of the same kind would not have
8. Docs that name changed functions are updated
9. Commit per [COMMITTING.md](COMMITTING.md)

## Commit Format

[Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/): `type(scope): description`, imperative and lowercase with no trailing period, for example `feat(router): add fallback routing with retries and circuit breakers`. PR titles use the same format. Types, scopes and the git workflow: [COMMITTING.md](COMMITTING.md).
