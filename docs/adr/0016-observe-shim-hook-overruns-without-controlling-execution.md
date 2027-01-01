# Observe slow Shim hooks without controlling them

Post-commit hooks must be prompt and non-blocking. Warn while an individual
registration is still running, then report its return or panic if it ends.
Timing only completed calls would miss the hook that never returns. Count
crossings independently of log filtering.

Timing belongs to the framework. Cancellation or running hooks in disposable
goroutines could change delivery or leave work accessing live transport state.
A stuck handler may therefore never produce a terminal summary.

[ADR-0021](0021-protocol-specific-shim-contracts.md) retired the
`stream_finalize` role. Time each participating registration including adapter
work, even when no semantic callback fires. Never time pre-commit hooks.
Keep `event_transform`, `client_message_transform` and
`server_message_transform` as stable log labels, not permissions to rewrite.
Selecting factories at mount does not construct a Chain. Report `hook_overruns`
only when a request or session constructed a Chain, including zero when no
hook ran or monitoring was disabled.
