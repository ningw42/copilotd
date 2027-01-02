# Forward Responses WebSocket Messages, not SSE events

A session can contain multiple Turns. Forward Messages in both directions,
preserving their kind, boundaries and order without re-encoding payloads. Keep
this Transport independent of HTTP streaming.

Forward Messages one for one under
[protocol-specific Shim bindings](0021-protocol-specific-shim-contracts.md).
Only a client Text `response.create` permits a model substitution. Server
Text and Binary Messages allow usage observation only. Neither direction
may hold, drop, split or coalesce Messages.

Account for sessions from admission through shutdown, including handshakes in
progress. HTTP shutdown does not drain hijacked sockets; bound the drain and
individual writes, not the lifetime of a healthy session.
