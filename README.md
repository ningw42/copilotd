# copilotd

A single-binary proxy for Anthropic Messages, OpenAI Responses, OpenAI Chat
Completions, and Google Gemini Interactions, backed by one GitHub Copilot
subscription and protected by an operator-managed API key. copilotd does not
translate between API families.

## Quick start

Download a [release](https://github.com/ningw42/copilotd/releases) for Linux
x86-64, macOS arm64, or Windows x86-64/arm64 and put `copilotd` on your `PATH`:

```sh
copilotd login
export COPILOTD_APIKEY='replace-with-a-long-random-secret'
copilotd serve
```

`login` saves a GitHub OAuth token locally via GitHub's device flow. `serve`
listens on `127.0.0.1:8080`. Clients send your API key as
`Authorization: Bearer <KEY>` (or `x-goog-api-key` on Google, `x-api-key`
elsewhere); it is never sent upstream.

See [CONFIGURATION.md](CONFIGURATION.md) for flags, environment variables, TOML
settings, client setup, and opt-in usage reporting (`copilotd usage`).

## API surfaces

| Method | Path | Behavior |
| --- | --- | --- |
| POST | `/anthropic/v1/messages` | Anthropic Messages, JSON or SSE |
| POST | `/anthropic/v1/messages/count_tokens` | Anthropic token counting |
| POST | `/openai/v1/chat/completions` | OpenAI Chat Completions, JSON or SSE; unmetered |
| POST | `/openai/v1/responses` | OpenAI Responses, JSON or SSE |
| GET (WebSocket) | `/openai/v1/responses` | OpenAI Responses over WebSocket |
| POST | `/google/v1/interactions` | Google Gemini Interactions, JSON or SSE; unmetered |
| POST | `/google/v1beta/interactions` | Same, for beta clients |
| POST | `/google/v1beta/interactions:createPerUserQuota` | Same, for Pi |
| GET / HEAD | `/models` | Raw GitHub Copilot model data |
| GET / HEAD | `/anthropic/v1/models` | Provider-shaped Anthropic catalog |
| GET / HEAD | `/openai/v1/models` | Provider-shaped OpenAI catalog, or opt-in [Codex catalog](CONFIGURATION.md#--codex-catalog-enabled) |

Local handlers: `GET /healthz` (liveness), `GET /readyz` (local readiness, not
upstream reachability), and unauthenticated `GET /usage/v1/report` when
[usage metering](CONFIGURATION.md#--shim-usage-meter-enabled) is enabled.

Not supported: embeddings, multi-tenant keys or quotas, multi-account pooling,
`background: true` requests, and Responses/Interactions management operations.
See [client setup](CONFIGURATION.md#client-setup) for per-surface notes.

## Principles

- **Raw passthrough first.** Preserve payloads, unknown fields, and upstream
  errors without cross-family translation ([ADR-0023](docs/adr/0023-forward-without-translation.md)).
- **Opt-in shims without fabrication.** Shims never call Copilot or invent
  upstream data; intentional wire departures belong in the
  [divergence ledger](docs/divergence-ledger.md).
- **Minimal local state.** No external database or companion service. Only the
  local GitHub OAuth token file (unless injected) and, when enabled, a private
  local SQLite usage database persist on disk; Copilot tokens and refreshed
  caches stay in memory.

## Limitations and risks

- **Unofficial integration.** copilotd impersonates the VS Code Copilot client;
  GitHub's terms and abuse controls apply.
- **Upstream drift.** Copilot endpoints, headers, models, and streaming behavior
  can change without notice; no parity with direct provider APIs is guaranteed.
- **Plain HTTP listener.** Terminate TLS and enforce access control at a reverse
  proxy or firewall — especially when usage metering is enabled, which exposes
  `/usage/v1/report` without authentication on the same listener.

## Documentation and development

- [CONFIGURATION.md](CONFIGURATION.md): operator manual, client setup, and usage
  reporting.
- [CONTEXT.md](CONTEXT.md): canonical project terminology.
- [docs/adr/](docs/adr/): architectural decisions and invariants.
- [docs/divergence-ledger.md](docs/divergence-ledger.md): intentional departures
  from verbatim forwarding.
- [AUTOMATION_SETUP.md](AUTOMATION_SETUP.md): release dispatch setup.
- [GitHub Issues](https://github.com/ningw42/copilotd/issues): proposed and
  planned work.

Development uses the Nix shell (Linux x86-64 and macOS arm64):

```sh
nix develop -c go test ./...
nix develop -c go test -race ./... -count=1
nix fmt
nix flake check
```
