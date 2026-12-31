# Forward OpenAI Responses WebSocket Messages payload-opaquely

**Status:** accepted; [ADR-0021](0021-protocol-specific-shim-contracts.md)
supersedes the generic Message transforms, not the WebSocket transport.

The WebSocket forwarder accepts `GET /openai/v1/responses` and dials Copilot's
`ws:/responses` independently of HTTP/SSE. Like the [SSE engine](0002-frame-aware-payload-opaque-sse-engine.md),
it handles framing without interpreting application payloads.

The original hook-free transport gained generic directional transforms in
[ADR-0010](0010-bidirectional-websocket-message-transform-seam.md), merged here.
ADR-0021 keeps one registry but gives Responses WebSocket its own binding.
Only eligible `response.create` Text Messages allow a client-side
[Model override](0020-request-only-model-overrides.md). Server Text and Binary
Messages allow only [usage observation](0018-store-per-surface-native-usage.md).
Without a participant, that direction bypasses decoding.

## Considered options

- **Keep WebSocket forwarding out of scope**: rejected — GitHub Copilot exposes
  the Responses WebSocket transport, and leaving it unreachable prevents
  WebSocket-capable clients from using that mode through copilotd.
- **Parse typed WebSocket messages**: rejected — typed decoding and re-encoding
  could drop unknown fields or reject new event types, violating the
  payload-opaque forwarding policy.
- **Keep the transport hook-free** (the original stance): rejected — a parity gap
  a shim closes on the HTTP/SSE path then cannot be closed on the WebSocket
  transport, splitting one shim concept across transports. The original example
  was the now-retired [item-ID policy](0011-responses-item-id-stabilization-policy.md).
- **A WebSocket-specific transform mechanism**: rejected — a second, parallel
  registry and chain would fork the unified shim concept and duplicate the
  fold/ordering logic, and a shim could not share logic and state across HTTP,
  SSE, and WebSocket.
- **One registry, separate pumps** (chosen): the original directional hooks
  allowed replacement or drop. ADR-0021 keeps the ordering and narrows each
  direction to its required capability.

## Consequences

- The WebSocket pumps remain independent of SSE. Each forwarded Message keeps
  its kind and position. Shims cannot drop, hold, split or coalesce Messages.
- The directional hooks are [infallible](0014-infallible-post-commit-shim-hooks.md):
  uncertainty leaves the Message unchanged. The pump contains a Shim panic,
  closes both sockets with 1011 and classifies the session as an error.
- The seam introduces no shim-facing logger or metrics emitter; hook timing is
  observed by the framework under
  [ADR-0016](0016-observe-shim-hook-overruns-without-controlling-execution.md).
- The provider-shaped OpenAI catalog remains keyed to the exact HTTP
  `/responses` Route. Models advertising only `ws:/responses` stay intentionally
  excluded, and no WebSocket-specific catalog Route constant is introduced.

See `docs/design/2026-07-19-openai-responses-websocket-forwarding-design.md` and
`docs/design/2026-07-22-websocket-shim-message-transform-design.md`.
