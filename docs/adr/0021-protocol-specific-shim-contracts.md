# Bind Shims to protocol-specific capabilities

**Status:** accepted; implementation pending in [#323](https://github.com/ningw42/copilotd/issues/323).

[Retiring the item-ID stabilizer](0011-responses-item-id-stabilization-policy.md)
left no feature that needs to rewrite responses. Replace generic transport
hooks with three capabilities: substitute a request model, observe the HTTP
Requested model, or observe completed usage. Observers cannot change delivery.

## Registration

Keep one ordered registry with one name and toggle per feature. Each registration
has optional typed factories for Messages, Count Tokens, Responses HTTP,
Responses WebSocket, Chat Completions and Interactions. An absent factory means
no participation. Each binding requires its own protocol-defined, named Go
hook type as the factory result. Never alias hook sets, even when identical:
adding a capability to one binding must not grant it to another.

Select factories once per mounted [Endpoint](0007-served-endpoints-as-typed-contracts.md),
without scope predicates, provider inference or runtime hook discovery.
Instantiate once per HTTP request or established WebSocket session. Run request
and client Message hooks in registration order, response and server Message
observers in reverse order.

## Ownership

- **Each feature** keeps its policy, state and bindings together. It depends on
  protocol contracts, never on wire codecs or Forwarders.
- **Protocol adapters** own eligibility, decoding, protocol state and byte edits.
  They neither import features nor decide policy. For example, Interactions checks
  for an agent; Model override chooses the replacement. The Messages adapter
  accumulates streaming counts; the Usage meter submits the Turn.
- **The framework** owns dispatch, instance lifetime, ordering and monitoring.
  Both WebSocket directions may run concurrently.

**Share decoders, not decoded data.** Each adapter invocation decodes the
current bytes afresh. Model override applies first, so the Usage meter reads the
substituted model. Repeated scans avoid stale evidence and cache invalidation.
Private state may persist across events.

When a feature needs a new capability, extend and test the relevant contract
and adapter first. Do not expose raw payloads, generic rejection, Prelude edits,
response mutation, hold, drop, fan-out or finalization. Preserve
[decline by passthrough and panic containment](0014-infallible-post-commit-shim-hooks.md)
and [per-registration monitoring](0016-observe-shim-hook-overruns-without-controlling-execution.md).
