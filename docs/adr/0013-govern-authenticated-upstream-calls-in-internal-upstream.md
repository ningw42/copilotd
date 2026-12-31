# Give authenticated Copilot calls one policy owner

All Endpoints use the operator's Copilot subscription. Require the inbound
API key even on loopback, which does not isolate local users. Never forward it.
Centralize authenticated clients, headers, correlation and pre-commit failures
in `internal/upstream`: independent HTTP, Catalog and WebSocket implementations
had drifted on cancellation and error handling.

Return the first upstream answer. Following redirects can both replace it and
send the Copilot token to another host. Leave stream processing, interpretation
and socket ownership to the transport; WebSocket shutdown needs the raw
connection.
