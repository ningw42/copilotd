# Allow explicit request-only Model overrides

Operators can select an upstream model once for multiple clients, even when
the requested ID is valid. This opt-in exception needs no compatibility
failure. It may shadow a live ID; the operator owns metadata mismatches.

[ADR-0021](0021-protocol-specific-shim-contracts.md) replaces generic request
hooks, not the substitution policy. Protocol adapters check eligibility;
all six bindings share one exact lookup. Any top-level `agent` excludes an
Interactions request. Only Text `response.create` Messages qualify on WebSocket.

Substitute only the unambiguous model value, once, before HTTP usage
attribution. Decline uncertain input by passthrough:
this is not enforcement. Copilot decides availability; there is no retry or
fallback. Never change Catalogs or restore the requested name in responses:
that would hide completion evidence across multiple transports.
See [configuration](../../CONFIGURATION.md#--model-overrides).
