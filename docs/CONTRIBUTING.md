# Contributing

## Dev setup

- **Go 1.26+.** The module is `github.com/danleong1/llm-gateway`.
- **Docker** for the compose stack in `deploy/`.
- **Ollama** on the host, not in Docker, so it can use the Mac GPU: `ollama pull llama3.2`. The host gateway reaches it at `localhost:11434`; containers reach it at `host.docker.internal:11434`.
- **Cloud providers (optional):** copy `.env.example` to `.env` and fill in `OPENAI_API_KEY` / `ANTHROPIC_API_KEY`. `.env` is gitignored. Ollama and the mock need no keys.

### macOS race linker

If `go test -race` fails to link with an SDK `.tbd` error, the Command Line Tools linker is older than the default SDK. Point it at a matching SDK:

```bash
export SDKROOT=/Library/Developer/CommandLineTools/SDKs/MacOSX26.5.sdk
```

## Make targets

| Target | Runs |
|---|---|
| `make build` | `go build -o bin/ ./cmd/...` |
| `make test` | `go test -race ./...` |
| `make vet` | `go vet ./...` |
| `make run` | `go run ./cmd/gateway -config config.example.yaml` |
| `make up` | `docker compose -f deploy/docker-compose.yml up --build -d` |
| `make down` | `docker compose -f deploy/docker-compose.yml down` |

## Running the stack

`make up` builds one image with every binary and starts the services below. Both gateway replicas read `deploy/gateway.yaml` and share Redis and Postgres.

| Service | Host port | Notes |
|---|---|---|
| lb | 8000 | nginx over both replicas (`deploy/nginx/gateway-lb.conf`); use this for clients. `/lb/healthz` is nginx's own |
| gateway | 8080 | replica 1, direct: `/v1/chat/completions`, `/v1/models`, `/admin/...`, `/metrics`, `/healthz`, `/readyz` |
| gateway-2 | 8081 | replica 2, direct; same routes |
| mock | 9000 | fault injection at `/admin/faults` |
| mock-b | 9001 | second mock, the fallback of the load-test `bench` route |
| redis | 6380 | container port 6379 |
| postgres | 5433 | container port 5432; user, password and database `gateway`; data in the `pgdata` volume |
| prometheus | 9090 | loads `deploy/prometheus/alerts.yml` |
| grafana | 3000 | dashboard at `/d/llm-gateway`, anonymous admin |
| jaeger | 16686 | UI; the gateway exports OTLP to `jaeger:4318` inside the network |

Local dev keys (hashes in both config files): `gw-dev-search`, `gw-dev-support`.

### Load balancer

`lb` round-robins requests over the two replicas, which hold no state of their own. It is set up for SSE and failover:

- **Streaming:** `proxy_buffering off` (the gateway also sends `X-Accel-Buffering: no` on streams), HTTP/1.1 keepalive to the replicas, and a 180s read timeout, longer than the gateway's `timeouts.total`, so the gateway decides when a stream ends.
- **Passive health checks:** a replica that refuses or times out a connection is taken out for 10s (`max_fails=1 fail_timeout=10s`) and that request goes to the other replica. A request that reached a replica is never resent, and a gateway 502 (every provider failed) is passed to the client, not retried. Replica names are re-resolved every 10s, so a stopped replica drops out and a restarted one comes back.
- **Headers:** `traceparent` and every other request header pass through; the client's `X-Request-Id` is kept (or one is generated), returned, and logged next to the replica's `X-Gateway-Request-Id` and the upstream address.

Load tests and per-replica checks use 8080 and 8081 directly, so a measurement never includes the extra hop by accident. To watch failover, stop a replica (`docker compose -f deploy/docker-compose.yml stop gateway`) while sending traffic to 8000, then `start` it again.

The compose gateway runs with `store: postgres`: teams, keys and the usage ledger are in Postgres, and the teams in `deploy/gateway.yaml` are seeded into it on every start, so the dev and load-test keys keep working. YAML is a first-boot seed in postgres mode: only teams and keys whose IDs are absent are inserted, so admin changes survive restarts, and editing an existing team in the file has no effect (change it with `PATCH /admin/teams/{id}`, or drop the `pgdata` volume to start over). Its admin token is `gw-dev-admin`, set in `deploy/docker-compose.yml`. It is for this local stack only; never reuse it anywhere else.

### Gateway on the host

`make run` uses `config.example.yaml`, which points at the stack's Redis (`localhost:6380`), the mock (`localhost:9000`) and Ollama (`localhost:11434`). It binds 8080, so stop the compose gateway first:

```bash
docker compose -f deploy/docker-compose.yml stop gateway
make run
```

Tracing is off on the host unless `OTEL_EXPORTER_OTLP_ENDPOINT` is set; compose does not publish Jaeger's OTLP port.

`config.example.yaml` uses `store: config` (teams from the file, no ledger, no `/admin`). To run the host gateway against the stack's Postgres, set `store: postgres` in a copy of it and:

```bash
export DATABASE_URL='postgres://gateway:gateway@localhost:5433/gateway?sslmode=disable'
export GATEWAY_ADMIN_TOKEN=gw-dev-admin
go run ./cmd/gateway -config my-config.yaml
```

### Failover demo

```bash
./scripts/failover-demo.sh
```

Against the running stack, it makes the mock fail every request on the `demo` route (`mock/mock-large`, then `ollama/llama3.2`), shows attempts dropping from 2 to 1 once the mock's breaker opens, heals the mock, waits out `open_duration`, and shows half-open probes closing the breaker. `GW`, `MOCK` and `KEY` override the defaults.

Mock faults can also be set by hand:

```bash
curl -X POST localhost:9000/admin/faults -d '{"error_rate":1,"error_status":503}'
curl localhost:9000/admin/faults
```

Fields: `error_rate`, `error_status`, `latency_ms`, `ttft_ms`, `tokens_per_sec`, `fail_after_tokens`.

### Virtual keys

```bash
go run ./cmd/gwctl genkey        # prints a key for the client and a sha256: hash for config
go run ./cmd/gwctl hash <key>    # hash an existing key
```

Only the hash goes in config.

### Teams, keys and usage (admin API)

With `store: postgres` and `GATEWAY_ADMIN_TOKEN` set, `/admin` manages teams and keys without a restart and reports usage from the ledger. Routes and errors: [admin README](../internal/admin/README.md). `gwctl` is its client; `-url` defaults to `$GATEWAY_URL` or `http://localhost:8080`, `-token` to `$GATEWAY_ADMIN_TOKEN`:

```bash
export GATEWAY_ADMIN_TOKEN=gw-dev-admin
go run ./cmd/gwctl team create ml -name "ML" -rpm 60 -budget-usd 25 -soft-limit-pct 80
go run ./cmd/gwctl team list
go run ./cmd/gwctl key create ml -name laptop -models local   # prints the key once
go run ./cmd/gwctl usage ml -group-by day                     # this month; -from/-to take YYYY-MM-DD
go run ./cmd/gwctl key revoke key_...                         # 401 within postgres.key_cache_ttl
```

Inspect the database directly with `docker compose -f deploy/docker-compose.yml exec postgres psql -U gateway`.

### Tests that need Postgres

`internal/store`, `internal/admin`, `internal/usage`, `internal/gateway` and `cmd/gwctl` start one `postgres:19-alpine` container per test binary with testcontainers-go (`internal/store/storetest`) and give each test a fresh database. They skip when Docker is not running.

## Adding a provider adapter

Every adapter implements `providers.Provider` (`internal/providers/providers.go`):

```go
type Provider interface {
	Name() string
	Chat(ctx context.Context, req *Request) (*Response, error)
	Stream(ctx context.Context, req *Request) (Stream, error)
}
```

1. If the upstream speaks the OpenAI chat API, use `type: openai` in config; `openaicompat` already handles it.
2. Otherwise add `internal/providers/<name>/`, modelled on `internal/providers/anthropic`:
   - Translate `req.Body` (`*openai.Request`) to the upstream format, using `req.Model` as the upstream model name.
   - `Chat` returns a body already in OpenAI `chat.completion` shape and its `*openai.Usage`.
   - `Stream` returns a `providers.Stream` whose `Next` yields OpenAI `chat.completion.chunk` data, sets `Text` for usage estimates, sets `Usage` and `UsageOnly` on the final usage chunk, and returns `io.EOF` only on a clean end.
   - Classify every failure as `*providers.Error`: `providers.FromResponse` for non-2xx, `providers.FromTransport` for network errors, `Retryable: true` for a stream that ends early.
   - Parse SSE with `providers.NewSSEReader`.
3. Register the type in the `switch pc.Type` in `gateway.New` and in `Config.validate` in `internal/config/config.go`.
4. Test against an `httptest` server that speaks the upstream's real wire format, as `anthropic_test.go` and `openaicompat_test.go` do. Never call the real API.

## Before you commit

See [CLAUDE.md](../CLAUDE.md#pre-submit-checklist) and [COMMITTING.md](../COMMITTING.md).
