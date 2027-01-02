# Give authenticated Copilot calls one policy owner

All Endpoints use the operator's Copilot subscription. Require the inbound
API key even on loopback, which does not isolate local users, and authenticate
Endpoints before checking local readiness so unauthenticated Endpoint calls
receive `401` rather than acting as readiness oracles. Accept API keys only
through the Surface's supported headers. Preserve each Surface's credential
precedence: on Google, even an empty `Bearer` takes precedence over the
API-key header. Strip all recognized inbound credential headers on every
upstream call, regardless of Surface. Reject the `key` query parameter on the
`/interactions` Route rather than forwarding URL credentials.

Centralize authenticated clients, headers, correlation and pre-commit failures
in `internal/upstream`: independent HTTP, Catalog and WebSocket
implementations had drifted on cancellation and error handling. The
[Exchange](0001-on-demand-copilot-token-minting.md)'s `endpoints.api` owns the
Copilot upstream origin when nonempty; the built-in origin is only a
missing-value fallback, malformed origins fail credential acquisition rather
than falling back, and production exposes no operator base-URL override.

Return the first upstream answer without following redirects: a redirect can
replace Copilot's answer and send the Copilot token to another host. Consumers
decide how to interpret or relay that answer. Leave stream processing and
socket ownership to the Transport; WebSocket shutdown needs the raw connection.
