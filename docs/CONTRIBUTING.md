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

`make up` builds one image with every binary and starts the services below. The compose gateway reads `deploy/gateway.yaml`.

| Service | Host port | Notes |
|---|---|---|
| gateway | 8080 | `/v1/chat/completions`, `/v1/models`, `/metrics`, `/healthz`, `/readyz` |
| mock | 9000 | fault injection at `/admin/faults` |
| redis | 6380 | container port 6379 |
| prometheus | 9090 | loads `deploy/prometheus/alerts.yml` |
| grafana | 3000 | dashboard at `/d/llm-gateway`, anonymous admin |
| jaeger | 16686 | UI; the gateway exports OTLP to `jaeger:4318` inside the network |

Local dev keys (hashes in both config files): `gw-dev-search`, `gw-dev-support`.

### Gateway on the host

`make run` uses `config.example.yaml`, which points at the stack's Redis (`localhost:6380`), the mock (`localhost:9000`) and Ollama (`localhost:11434`). It binds 8080, so stop the compose gateway first:

```bash
docker compose -f deploy/docker-compose.yml stop gateway
make run
```

Tracing is off on the host unless `OTEL_EXPORTER_OTLP_ENDPOINT` is set; compose does not publish Jaeger's OTLP port.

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
