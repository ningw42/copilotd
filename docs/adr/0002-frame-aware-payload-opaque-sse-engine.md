# Parse the SSE stream into frames, but stay payload-opaque

**Status:** accepted

copilotd must stream GitHub Copilot's Server-Sent Events to clients while staying
a faithful passthrough. The streaming engine splits the upstream byte stream into
LF- or CRLF-delimited frames and re-emits their original bytes verbatim.
Named-event streams are classified by `event:` or, if absent, by the JSON
`data.type`. Data-only streams need no JSON decoding.

## Considered options

- **Byte-level flushing passthrough** (`io.Copy` + flush): rejected — it cannot
  inject keepalive at event boundaries, cannot detect terminal events to enforce a
  clean stream end, and would force the Shim framework to retrofit framing.
- **Full parse into typed events**: rejected — re-serializing through typed structs
  silently drops unknown fields and breaks on new event types, violating
  the [raw-passthrough principle](../../README.md#design-principles). Both APIs
  warn new event types will appear.
- **Frame-aware, payload-opaque** (chosen): parse frames and identify by the event
  line; forward the payload bytes verbatim. Pays for identification and nothing
  more, and yields terminal detection, keepalive injection, and the Phase 3
  per-event seam for free.

## Consequences

- On named-event streams identification is `event:`-line-first. This is grounded: Anthropic Messages
  normatively guarantees the event name (and that it matches the data `type`);
  OpenAI Responses only shows the event line in examples; the WHATWG SSE standard
  makes it optional. So a minimal `data.type` fallback runs when the line is
  absent, and a **fallback-fired counter** turns a Copilot regression that drops the
  event line into an observable signal rather than a silent misclassification.
- Chat Completions uses the same framer in data-only mode. There is no separate
  handling for bare CR or a leading BOM. Every frame has advisory type `message`;
  there is no `data.type` fallback or counter increment. The terminal event is
  identified by exactly one data field with value `[DONE]`, not by event name
  or choice `finish_reason`. The Forwarder flushes it and closes without waiting for EOF.
- The engine stays payload-opaque: unknown fields and unknown event types pass
  through untouched. Under [ADR-0021](0021-protocol-specific-shim-contracts.md),
  opted-in protocol adapters read event data but cannot rewrite frames.
  The pump retains ownership of [Terminal events](0003-synthesized-stream-terminals-off-band-origin.md).

See `docs/design/2026-07-15-phase-2-sse-streaming-engine-design.md` §§1, 3, 5.

## Addendum: Google Interactions

A nonempty `event:` line still wins. When absent or empty, the Endpoint's SSE
dialect selects exactly one top-level JSON field in the joined data: `event_type`
for Interactions, `type` for Messages and Responses. Trying both could mistake a
payload field for a Terminal event. Each attempt increments the same fallback
counter, even if the field is missing or unusable. The framer never rewrites
those bytes; Chat remains data-only.
