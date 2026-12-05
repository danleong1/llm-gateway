# CLAUDE.md

Guidance for AI coding agents (and humans) working in this repo.

## What this is

An LLM gateway written in Go: an OpenAI-compatible HTTP proxy that adds auth, per-team rate limits and budgets, multi-provider fallback routing, and observability. `README.md` has the user-facing overview. A local, uncommitted `SPEC.md` may exist with the full design; treat it as the source of intent when present.

## Commands

```bash
make build        # go build ./...
make test         # go test -race ./...
make vet          # go vet ./...
make run          # run the gateway locally with config.example.yaml
make up / down    # docker compose stack (gateway, mock, redis, prometheus, grafana, jaeger)
```

Ollama runs natively on the host (not in Docker) so it can use the Mac GPU. Containers reach it at `host.docker.internal:11434`.

## Layout

```
cmd/gateway         the gateway binary
cmd/mock-provider   OpenAI-compatible fake LLM with fault injection (latency, errors)
cmd/gwctl           small CLI helpers (generate and hash API keys)
internal/           all non-binary code; one package per concern
deploy/             docker compose, prometheus, grafana provisioning
```

## Conventions

- Standard library first. Add a dependency only when it removes real complexity.
- Every package with logic has tests. Run `go test -race ./...` before committing.
- Tests never call real providers. Use `httptest` servers or the mock provider, and `miniredis` for Redis.
- Money is `int64` micro-dollars, never floats.
- Prometheus labels must stay low-cardinality: never label by key ID, request ID or user.
- Errors returned to clients are OpenAI-shaped: `{"error": {"type": ..., "message": ...}}`.
- Never log prompts, completions or API keys. Keys are stored only as SHA-256 hashes.
- Small, focused commits with imperative subject lines ("Add Anthropic stream translation").
- Do not commit `SPEC.md`, `.env`, or real provider keys.
