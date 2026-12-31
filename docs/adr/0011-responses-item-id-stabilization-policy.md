# Stabilize churning OpenAI Responses item ids, opt-in and off by default

**Status:** retired by [#321](https://github.com/ningw42/copilotd/issues/321).

copilotd now forwards Responses item IDs as Copilot sends them on SSE and
WebSocket, even when they differ between events or in the terminal snapshot.
The opt-in rewrite introduced for [#103](https://github.com/ningw42/copilotd/issues/103)
and its [operator toggle](../../CONFIGURATION.md#serve) are gone. That removal preserved
the generic hooks and SSE frame interface. [ADR-0021](0021-protocol-specific-shim-contracts.md)
revisits them separately.

The v0.11.0 checks in #321 used an empty enabled Shim chain and covered all
33 advertised model/transport pairs across 17 Catalog entries. Text and
function-call requests produced 66 streams and 109 items. None of 1,731
comparisons with the initial item ID found a mismatch. The same checker
found five IDs for one message in the [July 2026 SSE capture](https://github.com/ningw42/copilotd/blob/eb90b0e46fd93f038245373184186b29027ac5b6/internal/shim/testdata/responses_item_id_churn.sse).
The maintainer independently confirmed the lack of churn on another machine.
That evidence no longer justifies a rewrite; it does not guarantee future ID
stability.

## Original decision (historical)

The following records the policy and upstream behavior at the time of adoption.

copilotd will, **opt-in and off by default**, stabilize the per-item `id` that GitHub
Copilot churns on the OpenAI Responses stream: it pins one genuine upstream id per
`output_index` and rewrites the later id-bearing events on that index to it, across
**both** the SSE and WebSocket `/responses` transports, touching only item-id fields.
When the toggle is off (the default) both transports stay byte-for-byte verbatim.
The shim is registered as `responses-item-id-stabilizer`; the operator toggle is
`--shim-responses-item-id-stabilizer-enabled`, represented in configuration as
`ShimResponsesItemIDStabilizerEnabled`.

This is a **divergence from verbatim forwarding** — but of the **Alteration** kind,
not **Fabrication** (`CONTEXT.md`; `docs/divergence-ledger.md`): only a genuine
first-seen upstream id is ever reused, so nothing is minted and the wire keeps only
upstream-basis values. It therefore honors the shim policy invariant "must not
fabricate information without an upstream basis," and, like every divergence, it is
identified off-band, never by a field on the wire.

[ADR-0006](0006-openai-responses-websocket-transport.md) accepted the
cross-transport transform **seam**; this ADR accepts the
**divergence-from-verbatim policy** that seam now carries — the seam's anticipated
first consumer.

## Why

Copilot emits a different opaque `id` on every event for the same streamed item,
while the OpenAI Responses contract treats an item's `id` as fixed for its whole
lifecycle. The churn is invisible to position-keyed clients (OpenAI `codex`) and
**fatal** to id-keyed clients (the Vercel AI SDK `@ai-sdk/openai`, e.g. via opencode),
which throw on the first GPT-5 message. Making the id stable is the client-agnostic
fix, and the only stable per-item anchor upstream is `output_index`.

## Considered options

- **Do nothing (stay byte-verbatim):** rejected — leaves spec-strict, id-keyed
  clients broken against a Copilot-side contract violation copilotd is positioned to
  absorb.
- **Fabricate a synthetic stable id:** rejected — crosses the Fabrication line and
  breaks the never-fabricate-without-upstream-basis invariant; needless, since a
  genuine upstream id per `output_index` already exists to pin.
- **On by default:** rejected — the divergence must be a governed, per-deployment
  choice; transparent verbatim forwarding stays the default so position-keyed clients
  and byte-for-byte expectations are untouched.
- **Stabilize opt-in, off by default, reusing a genuine upstream id, on both
  transports** (chosen): closes the parity gap once across SSE and WebSocket, stays
  within the Alteration policy, and preserves the verbatim default.

## Consequences

- A new, governed **Alteration** entry in the divergence ledger — the first
  divergence that is not a copilotd-originated signal. The "copilotd-originated
  signal" glossary entry is amended to stop claiming it is the *only* divergence.
- When enabled, a rewritten event's JSON object-key order may reshuffle (semantically
  neutral); untouched fields — `encrypted_content`, `content`, `summary`,
  `summary_index`, `call_id` — keep their exact bytes.
- The transform never faults a stream or session: any payload it cannot confidently
  rewrite is forwarded verbatim, so enabling it can only stabilize ids, never error.
- Scoped to the OpenAI `/responses` endpoint, so enabling it leaves every other
  surface on its byte-verbatim fast path.

References ADR-0002 (payload-opaque SSE), ADR-0003 (off-band origin of copilotd's own
signals), and ADR-0006 (WebSocket transport and transform seam).

See the [original design](../design/2026-07-23-responses-item-id-stabilization-design.md).
