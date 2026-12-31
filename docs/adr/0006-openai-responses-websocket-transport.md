# Forward Responses WebSocket messages, not SSE events

A connection can carry multiple turns in both directions. Keep the transport
independent of HTTP streaming and preserve each message's kind, boundaries and
order without re-encoding its payload. The OpenAI Catalog requires HTTP
`/responses` support; WebSocket support alone does not qualify a model.

Account for sessions from admission through shutdown, including handshakes in
progress. HTTP shutdown does not drain hijacked sockets; bound the drain and
individual writes, not the lifetime of a healthy session.
