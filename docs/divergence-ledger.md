# Divergence ledger

[Raw forwarding](adr/0023-forward-without-translation.md) is the baseline.
Record each intentional departure here. Attribute local signals by request ID
and logs, never by adding a payload field.

## Fabrication — local output without an upstream basis

- [Local errors](../internal/apierror/apierror.go) use the client's dialect.
- [Synthesized terminals](adr/0003-synthesized-stream-terminals-off-band-origin.md)
  signal premature SSE failure. Chat may already have received an upstream
  error chunk: only its completion marker ends the stream.
- [Idle comments](../CONFIGURATION.md#--stream-keepalive-interval) keep SSE
  connections active without inventing provider events.

## Alteration — explicit, opt-in substitutions

- [Claude Catalog IDs](adr/0004-provider-shaped-catalogs-report-copilot-values.md):
  hyphenated spelling, Catalog only.
- [Codex entries](adr/0005-codex-catalog-reemits-pinned-modelinfo.md): alias
  slug, reviewer override and live context limits, independently enabled.
- [Model override](adr/0020-request-only-model-overrides.md): the outbound
  HTTP request or client Text `response.create` Message's model value only.
  No response restoration. The [retired item-ID stabilizer](https://github.com/ningw42/copilotd/pull/322)
  is not an exception: SSE and WebSocket item IDs pass through even when they
  change within a Turn.

## Omission — upstream content not relayed

- [Chat](../internal/sse/pump.go) closes after flushing `[DONE]`, discarding
  anything later rather than waiting for EOF.
- [WebSocket handshake rejections](../internal/wsforward/rejection.go) omit
  bodies whose completeness cannot be proven. The library retains only a
  prefix and discards read errors; even a complete chunked body lacks proof.
