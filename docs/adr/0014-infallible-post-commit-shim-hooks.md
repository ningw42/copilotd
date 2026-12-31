# Make post-commit shim hooks infallible

**Status:** accepted; [ADR-0021](0021-protocol-specific-shim-contracts.md)
supersedes the hook signatures and pre-commit rejection policy.

Post-commit Shim hooks are infallible. If a Shim cannot interpret an SSE frame
or WebSocket Message, it must decline by passthrough. Under ADR-0021, Shims
cannot hold or drop input or reject HTTP requests. The Forwarder still owns
HTTP checks and failures.

## Why

Once an HTTP stream is committed, a returned error cannot change its status or
replace its body. Once a WebSocket session is established, treating one
unrecognized message as fatal destroys the whole multi-turn session. The only
responses available after commit are therefore disproportionate: corrupt a stream
that has already started or tear down a live session. Neither is sound for the
ordinary case where a parity shim does not understand a payload.

Passthrough is always available and defensible for a parity proxy: forwarding what
Copilot sent is copilotd's baseline behavior. Making that discipline part of the
hook signatures lets the compiler prevent routine post-commit error propagation
rather than relying on review.

## Original trade-off

The original contract rejected fallible post-commit hooks but kept pre-commit
errors because HTTP could still render them. That distinction explains when a
rejection is possible, not which features need one. Neither Model override nor
the Usage meter needs rejection authority.

## Consequences

- A panic remains a programmer bug and is contained at the transport pump. Before
  an SSE terminal, it renders the existing shim-failure terminal and
  `shim_error` outcome. After a terminal, no further bytes are emitted; the clean
  wire outcome and suppressed-shim-error counter preserve no-double-up while a
  metadata-only warning reports the bug. WebSocket panics close both peers with
  1011 and classify the session terminal as `error`.
- The panic paths reuse the existing bounded metric outcomes and warn-level access
  or session logging. They do not expose payloads, panic values, or stacks on the
  client-visible surface.
- The no-op registry continues to select the byte-verbatim fast paths. A Shim
  that cannot interpret a malformed or unrecognized payload passes it through
  unchanged on either transport.
- Promptness remains an authoring obligation. The SSE pump owns terminal
  position; observers cannot emit frames. The
  [WebSocket transport](0006-openai-responses-websocket-transport.md) preserves
  one-for-one forwarding in both directions.

See `docs/design/2026-07-16-phase-3-middleware-framework-design.md` and
`docs/design/2026-07-22-websocket-shim-message-transform-design.md`.
