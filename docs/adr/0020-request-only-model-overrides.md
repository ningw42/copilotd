# Admit explicit request-only model overrides

**Status:** accepted and implemented in
[#297](https://github.com/ningw42/copilotd/issues/297) as the `model-override`
Shim; operator documentation is in
[CONFIGURATION.md](../../CONFIGURATION.md#--model-overrides).

copilotd admits an opt-in Model override Shim that substitutes an explicitly
configured model ID in outbound inference requests across its supported
inference Surfaces and transports. An operator may deliberately choose a
different upstream model without demonstrating a client compatibility failure.
The motivating deployment selects `gpt-5.6-sol` consistently across gateways
while routing Copilot requests to `gpt-5.6-sol-fast`.

The override is authoritative even when its source ID is itself a live upstream
model. Shadowing that original selection is an accepted operator-controlled
limitation, not a catalog collision to repair. There is no target-availability
lookup, upstream call from the Shim, fallback, retry, or cross-Surface protocol
translation. Copilot remains authoritative for target acceptance.

This is a request-only Alteration. It leaves Catalog membership, metadata,
limits, and reviewer fields unchanged; configuring a rule neither advertises
its source ID nor hides its target. It does not restore the source ID in
responses or alter Reported model, Reported service tier, native usage, or
Estimated-cost policy. Existing HTTP Requested-model observation remains
post-request-Shim; WebSocket Requested-model attribution remains unavailable.

## Matching and transport contract

One shared map uses a single exact, case-sensitive lookup of the decoded
client-supplied model ID. For `A=B,B=C`, an incoming `A` becomes `B`, not `C`.
Reciprocal rules do not recurse; self-mappings and unmapped IDs are byte-verbatim
no-ops. Rules are not wildcards, patterns, or per-Surface maps, and do not infer
model-family equivalences. An incompatible target is the operator's
responsibility; changing its ID never translates the request protocol.

The Shim replaces only a unique top-level string `model` value in these inputs:

- Anthropic Messages and Count Tokens HTTP request bodies;
- OpenAI Responses and Chat Completions HTTP request bodies, regardless of response streaming;
- Google Interactions HTTP requests without a top-level `agent`, for JSON and SSE;
- OpenAI Responses WebSocket Text Messages with an unambiguous top-level
  `type: "response.create"`.

All payload bytes outside the replaced value remain unchanged. In particular,
nested model fields, prompts, unknown fields, numeric spellings, and whitespace
are not re-encoded. Missing, non-string, duplicate, malformed, or lossily
decodable model evidence declines by passthrough. Malformed JSON, JSON nested
beyond the decoder's RFC 8259 section 9 depth limit, ambiguous WebSocket type
fields, other event types, and Binary Messages also remain
unchanged. No model is inserted when absent; there is no per-turn inheritance
or session state. The same uncertainty policy applies to HTTP and WebSocket:
no new local rejection, drop, retry, or session termination. This convenience
transform is deliberately not a policy-enforcement boundary.

Count Tokens does carry a top-level `model`, as shown by the official Anthropic
SDK's [MessageCountTokensParams and countTokens implementation](https://github.com/anthropics/anthropic-sdk-typescript/blob/main/src/resources/messages/messages.ts).
This corrects the contrary historical seed-shim note. Existing
[WebSocket protocol research](../research/2026-07-19-responses-websocket-mode.md)
records `response.create` as text JSON with the same top-level request fields
as HTTP Responses. These sources establish payload shape, not live target
availability or cross-Surface model compatibility.

## Configuration and integration

The stable Shim registration is `model-override`, controlled by
`shim-model-override-enabled` (default `false`) and a separate `model-overrides`
map (default empty):

```toml
shim-model-override-enabled = true
model-overrides = "gpt-5.6-sol=gpt-5.6-sol-fast"
```

Use the existing string-map configuration conventions: comma-separated
`source=target` entries, trimmed configuration whitespace, nonempty source and
target, and duplicate source IDs rejected at startup. The implementation also
rejects IDs that are not valid UTF-8, so a target is sent exactly as configured
rather than with replacement characters. Empty entries follow the existing
parser convention. Self-mappings are accepted no-ops. Configuration
follows flags > environment > TOML > default, replacing rather than merging
maps across layers. Invalid configuration fails before binding, even when the
Shim is disabled. A disabled Shim or an empty map changes no traffic.

Under [ADR-0021](0021-protocol-specific-shim-contracts.md), each protocol adapter
checks eligibility and replaces only the model value. The Model override owns
one lookup across all six bindings. It runs before the Usage meter, which reads
the resulting HTTP Requested model. The override has no response hooks.

The request-only Alteration is recorded in the
[divergence ledger](../divergence-ledger.md). No output claims that the configured target was accepted or that
a particular service tier was delivered.

## Trade-off and prior rejection

Client-only configuration would preserve entirely verbatim forwarding, but
would repeat the deployment choice in every agent selection and task route.
Coupling the override to catalog resolution would add availability, limits, and
metadata policy unrelated to the requested outbound substitution. We instead
accept an explicit, off-by-default request transform with unchanged catalogs
and responses; operators own any resulting mismatch between advertised
metadata and their chosen target.

This decision narrows the rejection in #188: generic request-and-response model
name normalization remains out of scope, but request-only operator overrides
no longer require a demonstrated compatibility failure. Existing Codex catalog
Metadata-source aliases keep their current meaning and do not themselves
rewrite inference requests.

## Addendum: Google Interactions

[Issue #315](https://github.com/ningw42/copilotd/issues/315) admits Google
Interactions to the shared map for both buffered JSON and streaming SSE on
all three POST paths: `/google/v1/interactions`, `/google/v1beta/interactions`,
and `/google/v1beta/interactions:createPerUserQuota`. This is an explicit
choice for this Endpoint, not a default for future Endpoints.

Google accepts an agent instead of a model. The Shim declines by passthrough
on **any** top-level `agent`, even alongside `model` or if null, repeated,
wrongly typed, or spelled with JSON escapes. Copilot decides validity. Nested
members and the distinct name `Agent` do not count. This guard is Google-only.

Only the `model` value changes. Stateless replay bytes, including signed
`thought` steps, function calls and results, stay verbatim. That does not
guarantee another model will accept the replay. Operators must check Gemini
rules against both Chat Completions and Google Interactions on upgrade and
plan model cutovers around active conversations. Interactions remains unmetered.
