# Preserve native usage evidence per Surface

**Superseded by [ADR-0024](0024-account-by-protocol-report-by-model.md).**

The same field can mean different things: OpenAI input includes cache counts;
Anthropic input excludes them. Keep separate native counts, not a unified total.
Missing is not zero. A new count requires a forward migration, documented field
semantics and a report compatibility review. Variable-length iteration data
needs its own schema decision.

Under [ADR-0021](0021-protocol-specific-shim-contracts.md), protocol adapters
interpret buffered and streaming usage. The meter observes owned completion
evidence before delivery, not raw payloads. It submits Turns without waiting
for a write to succeed. Keep the post-override HTTP Requested model distinct
from the Reported model; WebSocket has no Requested model. Only the
completed Response can establish an OpenAI service tier, not a request or
model suffix ([#247](https://github.com/ningw42/copilotd/issues/247)).

On 2026-09-06 Ning Wang accepted the scalar projection and read-only observer,
including [synthetic Anthropic fixtures](../../internal/shim/testdata/usage/README.md)
based on the official contract in lieu of live evidence.
