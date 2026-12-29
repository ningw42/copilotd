# Guarantee a stream terminal; mark copilotd's own signals off-band

**Status:** accepted

Once a Route whose contract includes SSE semantics commits a streamed `200
text/event-stream` response, its HTTP status is locked, so a mid-stream upstream
failure can only be signalled in-band. If the upstream stream truncates, stalls,
or fails before its terminal event, copilotd synthesizes a native-shaped error.
For Messages and Responses this is a named `error` event. For Chat it is an
unnamed `data:` frame with the nested Chat error envelope. The Forwarder then
closes the stream without sending `[DONE]`. It does not inspect Chat chunks
for errors: an upstream in-band error is forwarded verbatim, so if EOF follows
without `[DONE]`, the client sees that upstream error first and the synthesized
truncation error second. Every such copilotd-originated signal
keeps the provider's native wire shape and is identified **off-band** — a
`copilotd:` message prefix, copilotd's resolved `X-Request-Id` response header,
and structured logs/metrics — never by a nonstandard field on the wire. An
upstream `X-Request-Id` is suppressed on the downstream response so it cannot
compete with that authoritative correlation ID.

The Route contract selects this guarantee; a `Content-Type` value alone does
not. A raw passthrough Route such as `(GitHubCopilot, /models)` treats response
content as opaque and never enters SSE processing, even if Copilot reports
`text/event-stream`. A post-commit failure on that Route therefore terminates
the raw body without synthesizing a terminal. This preserves the support
Route's no-interpretation contract rather than making transport metadata choose
application semantics.

## Considered options

- **Nonstandard wire marker** (e.g. `"copilotd_origin": true` on the error object):
  rejected — it risks a strict-parse client rejecting the response and breaks the
  "looks first-party" promise.
- **Off-band marking** (chosen): native shape on the wire; origin is authoritative
  via the request-id and logs.

## Consequences

- Clients see only native-shaped errors; copilotd's resolved request-id is the
  authoritative origin channel for operators and the sole downstream
  `X-Request-Id` value.
- Only Routes whose contracts include SSE semantics synthesize terminals; raw
  passthrough Routes terminate post-commit failures without interpreting the
  body.
- The [divergence ledger](../divergence-ledger.md) lists every copilotd-originated
  signal. `internal/apierror` renders all local HTTP errors and Synthesized
  terminals. `internal/sse` writes idle keepalive comments, not provider events;
  the access log identifies them off-band with a nonzero `keepalives` count.
- The policy binds future shims too: no parity feature may add a wire marker to
  distinguish copilotd's output from Copilot's.

See `docs/design/2026-07-15-phase-2-sse-streaming-engine-design.md` §7.

## Addendum: Google Interactions

Only `2xx text/event-stream` responses enter the Interactions pump. A named
`interaction.completed` is a Terminal event regardless of `interaction.status`
(including `requires_action`, `incomplete` or `failed`), as is `error`. Stop idle
comments but drain to EOF under the upstream idle bound: an optional `event: done`
/ `data: [DONE]` trailer passes through. Unlike Chat, `[DONE]` alone does not
complete the stream; EOF after it alone still signals truncation.

Before a Terminal event, a stall produces `gateway_timeout`; truncation,
upstream read failure or a Shim panic produces `api_error`. The Synthesized
terminal is a named `error` with mandatory JSON `event_type` for clients that
dispatch on the payload:

```text
event: error
data: {"event_type":"error","error":{"code":"api_error","message":"copilotd: upstream stream failed"}}

```

Origin remains off-band. No second terminal follows an upstream Terminal event.
