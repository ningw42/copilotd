# Divergence ledger

The complete accounting of **every way copilotd's wire output — a response to a
client or a request sent to Copilot — departs from pure verbatim forwarding.**
copilotd is a transparent proxy; each entry here is
a deliberate, governed exception to that transparency. Every divergence is identified
**off-band** (request-id, logs) and **never by a field on the wire** — a client
cannot tell a diverged response from a genuine first-party one by inspecting the
payload.

The taxonomy (`Fabrication`, `Alteration`, `Omission`) is defined in `CONTEXT.md`;
this doc only enumerates. Each entry **points at its authoritative source** rather
than restating it, so the ledger stays exhaustive by construction: the source is the
single place the divergence is defined, and this row is a pointer to it.

## Fabrication — information on the wire with no upstream basis

| Divergence | Source of truth | What it diverges |
|---|---|---|
| copilotd-originated error signals | `internal/apierror` — the `Kind` enum ("every copilotd-originated error condition"): `Unauthorized`, `NotReady`, `BackgroundUnsupported`, `NotAWebSocketUpgrade`, `PayloadTooLarge`, `BadGateway`, `GatewayTimeout`, `ShimError`, `InvalidRequest` | copilotd returns its own surface-shaped error response instead of forwarding one from Copilot (missing/invalid API key, no credential, oversized body, unreachable/slow upstream, a shim rejection). On Google Interactions, pre-commit signals (including query and background rejections) carry a string `error.code` and `error.message`. Copilot HTTP errors are not remapped. |
| Synthesized stream terminals | [ADR-0003](adr/0003-synthesized-stream-terminals-off-band-origin.md) + the SSE engine | If an upstream SSE stream dies before its terminal event, Messages and Responses receive a named `error` event. Google Interactions receives a named `error` with mandatory JSON `event_type: "error"`, even after a lone `[DONE]`. Chat receives an unnamed `data:` frame with the Chat error envelope, then closes without `[DONE]`. This also follows a verbatim upstream Chat error if EOF arrives without `[DONE]`. |
| Idle SSE keepalive comments | `endpoint.SSEMode.UsesKeepalive` + `sse.Pump` + [configuration](../CONFIGURATION.md#--stream-keepalive-interval) | Google Interactions, OpenAI Responses and Chat Completions receive `:\n\n` during idle gaps before a Terminal event. The access log records the number of injected comments as `keepalives` when nonzero. |

## Alteration — an existing value rewritten to another, fabricating nothing

An Alteration of a response rewrites one upstream-basis value to another. A
request-side Alteration replaces a client-supplied value in the request sent to
Copilot with an explicit operator-configured one.

| Divergence | Source of truth | What it diverges | Toggle |
|---|---|---|---|
| Responses item-id stabilizer | [ADR-0011](adr/0011-responses-item-id-stabilization-policy.md) + [design](design/2026-07-23-responses-item-id-stabilization-design.md); shim `responses-item-id-stabilizer` | Rewrites Copilot's churning per-event item `id` to one genuine upstream id per `output_index`, on both OpenAI `/responses` transports (SSE + WebSocket), so `id`-keyed clients stop corrupting. No id is minted — every value on the wire retains an upstream basis. | `--shim-responses-item-id-stabilizer-enabled` / `ShimResponsesItemIDStabilizerEnabled` — **off by default** |
| Anthropic catalog model-ID normalization | [ADR-0004](adr/0004-provider-shaped-catalogs-report-copilot-values.md) + `internal/catalog` | Rewrites dots to hyphens only for `vendor:"Anthropic"` / `claude-` IDs on `/anthropic/v1/models`, including `first_id` and `last_id`. Other IDs and inference forwarding remain verbatim. | `--anthropic-catalog-model-id-normalization-enabled` / `AnthropicCatalogModelIDNormalizationEnabled` — **off by default** |
| Codex catalog reviewer override | [ADR-0005](adr/0005-codex-catalog-reemits-pinned-modelinfo.md) | Replaces the accepted official entry's `auto_review_model_override` with deployment reviewer routing selected by the served Main-model slug, only when the configured reviewer is in the emitted Codex membership. Otherwise, and whenever no reviewer applies, the official field is re-emitted unchanged. | `--codex-catalog-enabled` plus `--codex-auto-review-model` / `--codex-auto-review-model-overrides` — **off by default** |
| Codex catalog live-limit overlay | [ADR-0005](adr/0005-codex-catalog-reemits-pinned-modelinfo.md) | Replaces accepted official `context_window` and `max_context_window` values, when available, with the served model's live Copilot limits. | `--codex-catalog-enabled` plus `--codex-catalog-override-limits` — **off by default** |
| Explicit Codex catalog alias | [ADR-0005](adr/0005-codex-catalog-reemits-pinned-modelinfo.md) + [design](design/2026-09-01-codex-catalog-model-aliases-design.md) | Clones one complete accepted official Codex entry and replaces its `slug` with a configured real, live Copilot Responses model ID. The alias itself configures no inference rewrite; inference forwards it unchanged unless a Model override rule names it. | `--codex-catalog-enabled` plus `--codex-catalog-model-aliases` — **off by default** |
| Request-only Model override | [ADR-0020](adr/0020-request-only-model-overrides.md) + [configuration](../CONFIGURATION.md#--model-overrides); shim `model-override` | In requests sent to Copilot, replaces the unique top-level string `model` with an operator-configured upstream model ID after one exact lookup. Covers HTTP requests for Anthropic Messages and Count Tokens, OpenAI Chat Completions and Responses, and Google Interactions (JSON and SSE on all three inbound paths; any top-level `agent` passes through unchanged), plus Responses WebSocket `response.create` Text Messages. Every other request byte, every Catalog, and every response stay unchanged; input it cannot interpret passes through verbatim. | `--shim-model-override-enabled` plus `--model-overrides` / `ShimModelOverrideEnabled` + `ModelOverrides` — **off by default** |

## Omission — dropping or coalescing Copilot-forwarded content

| Divergence | Source of truth | What it diverges |
|---|---|---|
| Bytes after Chat completion | [SSE framing](adr/0002-frame-aware-payload-opaque-sse-engine.md) | The Forwarder closes after flushing the upstream `[DONE]` data frame rather than waiting for EOF. Any trailing upstream frames or comments are not forwarded. |
| Unprovable WebSocket handshake-rejection body | [WebSocket forwarding design §4](design/2026-07-19-openai-responses-websocket-forwarding-design.md#4-error-and-close-code-handling) (amended by [#269](https://github.com/ningw42/copilotd/issues/269)) + `internal/wsforward` | When Copilot answers the upstream WebSocket handshake with a final non-101, copilotd relays its status and filtered headers but omits the body, sending `Content-Length: 0`, whenever the body is **not provably complete**: its declared length (`Response.ContentLength`) must equal the at most 1024 bytes coder/websocket retained. The omission covers bodies over 1024 bytes and truncated ones, and deliberately also complete bodies of unknown length (chunked or close-delimited) and bodies the dial transport decompressed. |
