# llm-gateway

A self-hosted gateway that every LLM request in an organization runs through.

Clients talk to one **OpenAI-compatible** endpoint. The gateway authenticates the caller with a virtual API key, enforces **per-team rate limits and budgets**, routes the request to a provider (**OpenAI, Anthropic, or a local Ollama model**), **fails over** when a provider is slow or down, and records **metrics and traces** for every request.

> Status: early development. See the roadmap below.

## Why

Once more than one team ships LLM features, the same problems appear everywhere:

- One team's batch job eats the shared provider rate limit and everyone else gets 429s.
- Nobody knows which team spent what until the invoice arrives.
- A provider has an outage and every feature that depends on it goes down with it.
- Latency, token throughput and error rates live in five different dashboards, or none.

A gateway solves these once, in infrastructure, instead of in every service.

## Planned features

- OpenAI-compatible `/v1/chat/completions`, streaming and non-streaming
- Provider adapters: OpenAI, Anthropic (with request/stream translation), Ollama
- Virtual API keys grouped into teams
- Distributed RPM / TPM limits (Redis token bucket, atomic Lua)
- Monthly USD budgets with reserve-then-settle accounting
- Fallback chains with retries, jittered backoff, retry budgets and circuit breakers
- Prometheus metrics, OpenTelemetry traces, Grafana dashboards
- A fault-injecting mock provider for repeatable failover and load tests

## Tech

Go · Redis · Prometheus · OpenTelemetry · Grafana · Jaeger · Docker Compose
