# Bind Shims to protocol-specific capabilities

**Accepted** ([Phase 1](https://github.com/ningw42/copilotd/issues/323) implemented; Chat Completions usage metering accepted, implementation pending).

[PR #322](https://github.com/ningw42/copilotd/pull/322) retired the item-ID
stabilizer ([historical ADR-0011](https://github.com/ningw42/copilotd/blob/bae9f7b90fbe33efcd8266a4633e5607e7f2ee9b/docs/adr/0011-responses-item-id-stabilization-policy.md))
but kept the generic transport hooks. No feature still needed to rewrite
responses, yet a read-only observer could replace one. Make that impossible
in the protocol contract instead of relying on author discipline.

## Authoring boundary

Each [Endpoint](0007-served-endpoints-as-typed-contracts.md) binding has its
own protocol-defined, named Go hook type. Even identical hook sets are not
aliases: a new capability must not silently extend another binding.

| Binding | Model substitution | Requested model | Completed usage |
| --- | --- | --- | --- |
| Messages HTTP | Request | After substitution | Buffered, SSE |
| Count Tokens HTTP | Request | — | — |
| Responses HTTP | Request | After substitution | Buffered, SSE |
| Responses WebSocket | Client Text `response.create` | — | Server Text or Binary Message |
| Chat Completions HTTP | Request | After substitution *(pending)* | Buffered, SSE (read-only, *pending*) |
| Interactions HTTP | Request without top-level `agent` | — | — |

Pass decoded model strings and owned, protocol-specific completion evidence,
not payloads or transport handles. Shims cannot reject HTTP requests, change
response status or headers, or replace responses. They cannot make arbitrary
edits, hold, drop, split, coalesce or finalize streams.
Extend and test only the relevant contract and adapter before binding a new
capability.

## Execution and ownership

- The [composition root](../../internal/shimregistry/registry.go) pairs each
  name and opt-in control with its factories once, in order: `nop` (none),
  `model-override`, `usage-meter` (requires a sink). The framework selects
  factories at mount, not by provider, scope predicate or hook discovery.
  Endpoint declarations stay facts-only. Catalogs, raw passthrough and local
  handlers never construct a Chain.
- Each feature keeps its bindings, policy and state together: one substitution
  lookup, one Turn recorder implementation. Neither needs codecs, Forwarders,
  upstream calls or retries. Instantiate participating factories once per
  request or established session. WebSocket directions may run concurrently.
- Protocol adapters own eligibility, decoding, protocol state and byte edits.
  They neither import features nor decide policy. Skip decoding for absent
  hooks. Otherwise **share decoders, not decoded data**: each invocation reads
  the current bytes afresh. Repeated scans avoid stale evidence and shared
  mutable state. Each multi-frame streaming observer (Messages, Chat
  Completions) keeps its own stream accumulator. Chat Completions SSE
  observation never mutates requests to inject `stream_options.include_usage`;
  streams without upstream usage decline by passthrough.
- Apply rewrites in registration order before observing the upstream-bound
  HTTP model. Observe completions in reverse order before downstream writes.
  Only an active buffered observer needs bounded inference response buffering,
  and only for identity encoding.
- **Infallibility and panic containment**: An unrecognized event or Message is
  not a transport failure. HTTP could render a rejection before commit, but
  neither feature needs that power; request checks remain with the Forwarder.
  After commit, HTTP cannot replace the response, and failing a WebSocket would
  destroy unrelated Turns. Make every hook infallible and decline uncertain
  input by passthrough. A hook panic is a bug. Before HTTP commit, ordinary
  server recovery applies. After commit, contain hook panics at the pump
  without exposing panic details. Before a written SSE terminal, attempt a
  native failure and record `shim_error` if delivery succeeds; client
  cancellation or a failed write takes precedence. After a written terminal,
  warn and count the suppressed panic without synthesizing another terminal. On
  WebSocket, close both peers with `1011` and record an error unless shutdown
  already won.
- [SSE framing](0002-frame-aware-payload-opaque-sse-engine.md),
  [terminal handling](0003-synthesized-stream-terminals-off-band-origin.md) and
  [per-registration monitoring](0016-observe-shim-hook-overruns-without-controlling-execution.md)
  remain transport and framework obligations.
