# Bind Shims to protocol-specific capabilities

**Accepted; implementation pending in [#323](https://github.com/ningw42/copilotd/issues/323).**

[Removing the item-ID stabilizer](https://github.com/ningw42/copilotd/issues/321)
left no need for response mutation. Replace generic hooks with three
capabilities: substitute a request model, observe the HTTP Requested model,
or observe completed usage. Observers cannot change delivery. Features get
no raw payload access, rejection, Prelude edits, response rewriting, hold,
drop, fan-out or finalization.

- **Features** own policy and state, not codecs or Forwarders. They cannot
  call Copilot or drive retries.
- **Protocol adapters** own eligibility, decoding, protocol state and byte
  edits. They neither import features nor decide policy. Skip decoding when
  no hook participates in that direction. Otherwise decode the current bytes
  on each invocation: Model override runs before the Usage meter, so reusing
  decoded data could misattribute a Turn.
- **The framework** owns one ordered registry with one name and toggle per
  feature. Select optional factories at mount, not by runtime discovery or
  scope predicates. Bind Messages, Count Tokens, Responses HTTP, Responses
  WebSocket, Chat and Interactions separately. Each binding must define its
  own Go hook type for factory results, never a type alias. Extending one
  binding must not silently grant capabilities to another.

Instantiate per HTTP request or WebSocket session. Run request and client
hooks in order, response and server observers in reverse. WebSocket directions
may run concurrently. Preserve [passthrough and panic containment](0014-infallible-post-commit-shim-hooks.md)
and [per-registration monitoring](0016-observe-shim-hook-overruns-without-controlling-execution.md),
including adapter decoding. Extend and test the relevant contract and adapter
before adding a capability.
