# copilotd

copilotd is a single-binary proxy that serves Anthropic Messages, OpenAI Responses,
and OpenAI Chat Completions off a GitHub Copilot subscription. This glossary fixes the
vocabulary — above all the credential-like things, whose confusion is the
project's chief hazard.

## Language

### Credentials

**API key**:
The inbound secret an operator invents and clients present to copilotd (as
`Authorization: Bearer` or `x-api-key`). Gates copilotd's forwarded and Catalog
Endpoints; never sent upstream.
_Avoid_: managed token, token (unqualified)

**GitHub OAuth token**:
The long-lived GitHub user-to-server token obtained via login (or injected).
Durable — no timed expiry; dies only on revocation. Stored raw in the owner-only
GitHub OAuth token file; the sole input to the exchange.
_Avoid_: credential, oauth, gho token

**GitHub OAuth token file**:
The owner-only durable file that stores the raw GitHub OAuth token. Login writes
it atomically; serve reads it as a token source.
_Avoid_: token file, credential file

**Copilot token**:
The short-lived (~25 min) bearer token the exchange mints from the GitHub OAuth
token. Held in memory only, re-minted continuously, and sent as `Authorization:
Bearer` on every authenticated upstream Copilot call.
_Avoid_: access token, session token, token (unqualified)

### Identity lifecycle

**Exchange**:
The call to `GET api.github.com/copilot_internal/v2/token` that trades a GitHub
OAuth token for a Copilot token (plus its `expires_at` / `refresh_in`).
_Avoid_: auth, token swap

**Mint**:
To produce a Copilot token via a successful exchange.

**Startup mint**:
The single mint at boot — asynchronous, retried a bounded number of times on
transient failure — that warms the Copilot token cache and surfaces a bad
credential early. Its outcome never gates readiness or later requests.

**On-demand mint**:
Minting a Copilot token inside a request's path when the cached one is missing or
stale (within a safety margin of expiry). The only ongoing mint trigger — there
is no scheduled refresh.
_Avoid_: refresh, scheduled refresh, background refresh

**Resolve**:
Reading the GitHub OAuth token from its source (inline value, then GitHub OAuth
token file) at startup. A local read, not a network call.

**Login**:
The `copilotd login` device flow that obtains a GitHub OAuth token and writes it
to the GitHub OAuth token file. Obtains the OAuth token only; performs no
exchange.

### Surfaces & forwarding

**Surface**:
One of the three inbound API dialects copilotd serves — the Anthropic surface
(`/anthropic/...`), the OpenAI surface (`/openai/...`), and the GitHub Copilot
surface (initially `/models`). Each Endpoint uses its native upstream Surface
and Route by default. Explicit model IDs can use Chat Completions as the
upstream Route for HTTP Responses as specified in [ADR-0021](docs/adr/0021-chat-backed-http-responses.md).
The `Surface` type lives in `internal/endpoint`; error rendering (`apierror`)
and the other consumers depend on it, not the reverse.
_Avoid_: provider, endpoint (unqualified)

**Route**:
The registered upstream path a Surface exposes — `/v1/messages`,
`/v1/messages/count_tokens`, `/responses`, `/chat/completions`, or `/models`. Unique within a Surface,
not assumed globally unique (a later Surface may reuse a path).
Modeled as the single `endpoint.Route` type, shared by HTTP forwarding, catalog
required-route membership, and shim dispatch; the earlier separate `shim.Route`
and `catalog.Route` types are removed.
_Avoid_: endpoint (unqualified), path (as a Route synonym)

**Endpoint**:
How copilotd serves one operation — an inbound binding paired with an upstream
(outbound) dependency, modeled as a typed served *contract* (one of: HTTP
forward, WebSocket forward, raw passthrough, or Catalog). A route with an
inbound side but no outbound dependency (`/healthz`, `/readyz`) is not an
Endpoint. An Endpoint owns its Surface, so Surface-level facts (such as the HTTP
error dialect) are governed through it; a fact sits directly on the
Endpoint only when it can differ between two endpoints of the same Surface (for
example, whether it may stream and what ends that stream). Lives in `internal/endpoint`; rendering,
handlers, authentication, clients, and logging are kept out. Replaces the
earlier `(Surface, Route)`-pair sense.
_Avoid_: "valid Endpoint identities", "valid (Surface, Route) pair"

**`/models` Endpoint note**:
`/models` is one upstream path serving three Endpoints: the raw passthrough plus
both catalogs' outbound source — the same upstream dependency, but three
different served contracts.

**Catalog**:
A provider-shaped model list served on a Surface's `/models` — Copilot's raw
`/models` fetched once, filtered to the models that Surface can forward, and
re-rendered in the real provider's `GET /v1/models` schema. Carries the provider's
*schema* with Copilot's *values*, not value-level provider parity. Distinct from
the GitHub Copilot Surface's raw `/models` passthrough, which reshapes nothing.
This is the **provider-shaped** catalog; the **Codex catalog** is the client-shaped
counterpart.
The Anthropic catalog can optionally replace dots with hyphens in model IDs where
Copilot reports `vendor:"Anthropic"` and the ID begins `claude-`. This is an
opt-in **Alteration** disabled by default; all other model IDs stay verbatim, and
it changes only the provider-shaped catalog, not inference forwarding.
_Avoid_: model list (unqualified); models endpoint (that is the raw passthrough)

**Forwarder**:
The dumb core that moves a request to Copilot and the response back with minimal
re-interpretation (raw passthrough) — deserializing nothing beyond a shallow peek.
The approved WebSocket transport retains `wsforward.Proxy` as its exported Go
identifier; outside code references, call it the **WebSocket forwarder**.
_Avoid_: proxy (unqualified), router

**Upstream call**:
The single authenticated request copilotd makes to GitHub Copilot on behalf of
one inbound request — credential, base URL join, header policy, request-id
correlation, bounded reading of the response, and failure classification,
centrally governed across every transport and Endpoint. Lives in
`internal/upstream`, which also builds the clients used for authenticated
calls, the WebSocket handshake client included. The call refuses redirects: it
returns Copilot's first response, a 3xx included. Reading a bounded response
body is part of the call; **interpreting** it is not — pumping, upgrading,
decoding, and copying stay with the caller.
_Avoid_: outbound request (unqualified), fetch.

**Impersonation**:
Presenting the request to Copilot as the VS Code Copilot client via a header set,
so upstream client checks pass. The two version-bearing headers (`Editor-Version`;
`Editor-Plugin-Version` / `User-Agent`) are **discovered at runtime** and kept
current, with a static **fallback** when discovery has not succeeded;
`Copilot-Integration-Id` and `X-GitHub-Api-Version` are fixed.

**Discovery**:
Fetching the current VS Code and Copilot Chat versions at runtime from their
public Microsoft release endpoints, to keep the impersonated version headers
current. Best-effort: the static fallback covers failure, and
`--impersonation-refresh-interval=0` disables it (air-gapped / locked-egress).
_Avoid_: refresh — discovery is impersonation's own word for this fetch.
(*Refresh* is governed, not forbidden: avoided for the token **mint**, but the
sanctioned term for a **cached value**'s re-fetch cadence, e.g.
`--impersonation-refresh-interval`.)

**Shim**:
A composable inference layer that closes one specific parity gap, applies an
explicit operator-selected Model override, or observes forwarded inference data
without changing it. A shim spans transports
through one registry: it may hook the inbound request, the response Prelude, the
buffered body, the SSE stream, and — opt-in and bidirectional — individual
WebSocket **Messages** in each direction. The
post-commit stream and message hooks are infallible; the WebSocket hooks hold nothing
and never split, so one message maps to at most one message, or is dropped.
_Avoid_: middleware as the *name* of the mechanism — call it a shim (nested via the
onion); "middleware" stays reserved for the `http.Handler` request pipeline. Also
plugin, filter.

**Shim registration**:
The ordered registry entry that names and constructs a Shim. A shipped
registration's non-empty, unique name is its stable operator-facing identity;
the per-request or per-session object it constructs is a shim instance.
_Avoid_: using shim instance for the registry entry

**Usage meter**:
The opt-in read-only Shim that records Surface-native token counts and narrowly
approved completion evidence from observed successful inference completions.
_Avoid_: billing meter, usage tracker

**Usage report**:
A calendar aggregation of persisted Turns by Surface and Reported model, retaining
the native counts and their reporting coverage and optionally valuing priceable
Turns as Estimated cost. It describes observed history, not billing, complete
consumption, or per-process attribution.
_Avoid_: billing report, request totals (for Turn counts)

**Estimated cost**:
A USD valuation of fully priceable persisted Turns using the daemon's current
accepted original-provider rates and the valuation policies implemented by that
daemon. It is not a Copilot bill, invoice, or proof of complete consumption.
_Avoid_: billed cost, charge, spend

**Pricing coverage**:
The partition of stored Turns between fully priceable Turns and explicit reasons
that valuation excluded the rest. It describes stored evidence, not billing or
consumption completeness.
_Avoid_: billing coverage, cost completeness

**Pricing model**:
The original-provider/model pair selected to value a Reported model. It is
independent of Surface, Requested model, forwarding targets, and Catalog metadata.
_Avoid_: billed model, resolved model, provider model

**Derived Fast rates**:
Estimated Fast rates for a context band under the approved OpenAI service-tier
valuation policy. They preserve the selected Pricing model's category-specific
Fast premium across context bands and need not be published provider rates.
_Avoid_: official Fast-long prices, universal Fast multiplier

**Reported service tier**:
The nullable processing-tier label reported by a completed OpenAI response,
preserved as Turn evidence independently of native token counts. It is not
reconstructed from request intent, model names, or configuration.
_Avoid_: requested tier, inferred tier

**Model override**:
An explicit operator-selected substitution of a client-supplied inference model
ID with an upstream model ID, independent of Catalog advertisement and leaving
upstream response identity unchanged.
_Avoid_: model alias (ambiguous with Codex catalog aliases), Route

**Requested model**:
The explicit model string in the upstream-bound HTTP inference request after
request-side Shims, not necessarily the original client selection or proof of
upstream receipt or acceptance.
_Avoid_: client model, resolved model, effective model

**Reported model**:
The model identity reported by the upstream inference completion, independent of
the Requested model; neither identity is a Catalog display name or metadata source.
_Avoid_: actual model, normalized model

**Turn**:
One qualifying successful inference completion observed by the Usage meter,
including its Surface-native usage and any explicitly scoped optional completion
evidence; one WebSocket session can contain multiple Turns.
_Avoid_: request, session

**Decline by passthrough**:
The required outcome when a post-commit shim cannot confidently interpret an SSE
frame or WebSocket Message: return that input unchanged and continue the stream or
session. This is distinct from an intentional drop or an SSE hold. The Responses item-id
stabilizer is the canonical example — malformed or unrecognized payloads stay
byte-verbatim rather than faulting the transport. The Model override applies the
same outcome to inference requests it cannot interpret, even though its HTTP
request hook could reject.
_Avoid_: fail open, ignore the error

**Prelude**:
The response envelope — status line plus headers — treated as a unit distinct from
the body. Its shim transform runs once per response, before the body, on both the
buffered and streaming paths.

**Message**:
One reassembled WebSocket transport message — whole, not a wire frame — carrying a
kind (Text or Binary) and payload bytes. It is the unit a WebSocket shim transform
observes and may rewrite or drop. Distinct from an SSE **frame** (an event record on
the streaming HTTP path) and from the Anthropic **Messages API** (an inbound
Surface). Present only on the OpenAI Responses WebSocket path.
_Avoid_: frame (that is the SSE unit); packet.

**Client / server message**:
The two directions a WebSocket shim transform may hook — a **client message** travels
client → upstream (a `response.create`-style request), a **server message** travels
upstream → client (a typed Responses event). "Server" here names OpenAI's
server-events direction (the upstream), matching the OpenAI protocol vocabulary; it
does not make "server" a general synonym for the upstream, where copilotd is itself
the server to its clients.
_Avoid_: "server" as a general term for the upstream; "frame" for a message.

### Codex catalog & auto-review

**Codex catalog**:
The client-shaped model list served on the OpenAI Surface's `/models` when a
request carries Codex's `?client_version=` and the feature is enabled — Codex's own
`ModelInfo` entries decoded from the Codex `models.json` cached value's current
bytes and re-emitted field-for-field with only the governed alias-slug,
reviewer, and live-limit mutations applied. The vendored snapshot is the
embedded floor and accept contract; a newer accepted release may supply the
current bytes. Explicitly configured Chat-backed models can also appear in
the picker with Codex's generic model settings and the model-specific values
from Copilot. See [ADR-0021](docs/adr/0021-chat-backed-http-responses.md).
_Avoid_: model list (unqualified).

**Codex catalog alias**:
A real, live Copilot Responses model ID that is absent from the accepted
official Codex catalog and is emitted with a complete cloned official
`ModelInfo`. It is the slug Codex selects and sends unchanged to inference;
it is not itself an inference name rewrite, though an enabled Model override
rule may name it like any other requested model.
_Avoid_: inference alias, model rewrite.

**Metadata source**:
The exact slug of an entry in the current accepted official Codex catalog whose
complete `ModelInfo` supplies a Codex catalog alias's behavioral metadata. It is
not an inference target and need not itself be live Copilot-forwardable.
_Avoid_: target model, alias destination.

**Reviewer model**:
The real, forwardable model copilotd routes Codex's guardian auto-review to via
`auto_review_model_override`, taking precedence over Codex's provider default.
Provider defaults can vary by Codex release; dated audited behavior and source
evidence are recorded in
[`PROVENANCE.md`](internal/catalog/codexdata/PROVENANCE.md). The explicit
override keeps routing controllable across client versions and Copilot lineups.
Chosen per **Main model** — a
per-main-model override map over a global default — so different main models can
route to different reviewers.
A configured reviewer is injected only when its served slug is emitted from the
resolved exact-and-aliased membership, ensuring Codex can resolve the reviewer's
complete `ModelInfo`. Otherwise, or when no reviewer is configured, the entry
keeps its official `auto_review_model_override` unchanged.
_Avoid_: auto-reviewer, guardian model.

**Main model**:
The model a Codex turn runs on — the primary model of the session the client is
conversing with (it can change between turns). Codex reads this model's
`auto_review_model_override` to pick the **Reviewer model**; copilotd's override map
is keyed by main-model slug. At any instant there is exactly one (Main, Reviewer)
pair — the reviewer does not itself get a reviewer.
_Avoid_: active model, primary model, turn model.

**Command-auth provider**:
The Codex `[model_providers.NAME.auth]` configuration whose `command` prints
copilotd's API key to stdout — the only condition (`has_command_auth()`) under
which Codex fetches a self-hosted proxy's model catalog.
_Avoid_: auth provider (unqualified).

**Vendored snapshot**:
The pinned copy of Codex's bundled [`models.json`](internal/catalog/codexdata/models.json)
embedded in copilotd, carried with Apache-2.0 `LICENSE`/`NOTICE`. Its current
release and artifact identities live in [`release.json`](internal/catalog/codexdata/release.json),
and its audit evidence and contract provenance live in
[`PROVENANCE.md`](internal/catalog/codexdata/PROVENANCE.md). It is the cached
value's guaranteed-parseable embedded floor and defines the complete-entry
accept contract for newer Codex release bytes; it is not necessarily the live
source after a successful refresh.
_Avoid_: snapshot (unqualified) where ambiguous.

### Streaming

**Terminal event**:
The event that legitimately ends an SSE stream — Anthropic `message_stop`; OpenAI Responses
`response.completed` / `response.failed` / `response.incomplete` (an upstream
`error` event also ends these named-event streams). The Chat Completions terminal
event is identified by its single data field with value `[DONE]`, not by name.
copilotd detects the terminal event to distinguish a clean end from truncation.
_Avoid_: end event, stop event, final event

**copilotd-originated signal**:
Any response copilotd itself produces rather than forwards from Copilot — the
auth/readiness/limit errors and the synthesized stream terminals. The **Fabrication**
kind of divergence: information copilotd puts on the wire with no upstream basis.
Enumerated in the divergence ledger and identified off-band (request-id, logs), never
by a field on the wire. It is the only divergence that *fabricates* on the wire — not
the only divergence: an **Alteration** may rewrite upstream data without fabricating.
_Avoid_: proxy error, internal error

**Synthesized terminal**:
A native-shaped error copilotd originates when an upstream stream on a Route
whose contract includes SSE semantics dies without a terminal event, so a client's SSE parser
never hangs; a raw passthrough Route does not acquire SSE semantics from a
`Content-Type` value alone. It is a copilotd-originated signal, never conflated
with a forwarded upstream terminal.
_Avoid_: fake terminal, injected error (unqualified)

**Responses item-id stabilizer**:
A shim-owned, opt-in transform that pins one genuine upstream `id` per `output_index`
and rewrites later id-bearing events to it, on both OpenAI `/responses` transports
(SSE and WebSocket), so `id`-keyed clients stop corrupting on Copilot's per-event id
churn. An **Alteration**, **not** a copilotd-originated signal: no id is minted, so
the wire still carries only upstream-basis values. Registered as
`responses-item-id-stabilizer` and enabled by
`--shim-responses-item-id-stabilizer-enabled` /
`ShimResponsesItemIDStabilizerEnabled`; opt-in and off by default. A governed entry
in the divergence ledger.
_Avoid_: id rewriting (unqualified); id minting (nothing is minted).

### Divergence

**Divergence ledger**:
The complete accounting of every way copilotd's wire output — a response to a
client or a request sent to Copilot — departs from pure verbatim forwarding. Three kinds — **Fabrication**, **Alteration**, and
**Omission** — each identified off-band (request-id, logs), never by a field on the wire. The
enumeration lives in `docs/divergence-ledger.md`, one entry per divergence pointing at
its authoritative source; this glossary defines only the kinds.
_Avoid_: cataloguing individual divergences here — that is the ledger doc's job.

**Fabrication**:
A divergence that puts information on the wire with **no upstream basis** — the
copilotd-originated signals (auth/readiness/limit errors, synthesized stream
terminals). The bright line the shim policy invariant forbids crossing: "must not
fabricate information without an upstream basis."

**Alteration**:
A divergence that rewrites an **upstream-basis** value to another upstream-basis
value, **fabricating nothing** — e.g. the Responses item-id stabilizer pinning one
genuine upstream id per `output_index`. A request-side Alteration instead replaces
a client-supplied value in the request sent to Copilot with an explicit
operator-configured one, as the **Model override** does. Opt-in and off by default; enumerated by the
divergence ledger and exposed through a config flag. Transport-owned Alterations
are additionally enumerated by the shim registry.

**Omission**:
A divergence that drops or coalesces **Copilot-forwarded content**, fabricating
nothing: the wire carries less of Copilot's content than Copilot sent, never
content Copilot did not send, and its framing describes only what is actually
sent. The shim seam also permits it (`emit=false`, coalesce-via-state).

### Caching

**Cached value**:
An in-memory value served from an embedded **fallback** and refreshed best-effort
from upstream on a static TTL, holding last-good on failure; never persisted. The
impersonation version facts and the Codex `models.json` current bytes are cached
values.
_Avoid_: cache (unqualified), which is also used loosely for the Copilot token.

**Refresh ladder**:
The version → hash → validate short-circuit a cached value runs on each attempt: an
unchanged **version** skips the download; a content **hash** equal to the served
value skips validate/swap (equal to the embedded floor drops back to serving it); a
failed **validate** (the accept-gate) rejects the fetch and holds last-good.

**Cache registry**:
The process-wide aggregate that primes, launches, and observes all cached values.
_Avoid_: cache (unqualified).

### Logging

**Component**:
The copilotd Go package that owns a log record's emission, represented by its
repository-relative import path — for example, `cmd/copilotd`,
`internal/server`, or `internal/sse`. A record keeps its owner's Component when
it reports work done for another package or includes facts originating in other
packages; Component does not name the caller, beneficiary, or fact origin.
Unadapted records emitted inside external dependencies have no Component and
are not attributed to the integrating copilotd package. Component is record
metadata only and never a filtering axis.
_Avoid_: package name alone (`main`, `server`); full module import path

**Hook overrun**:
A post-commit Shim hook invocation that remains in flight after its configured
warning threshold. It reports elapsed time, not a conclusion that the invocation
will never return, and it never interrupts or bounds execution.
_Avoid_: wedged hook, slow hook, hook timeout

### Runtime state

**Ready / Not-ready**:
copilotd is *ready* when the local prerequisites required to attempt traffic are
resolved, chiefly valid configuration and a present GitHub OAuth token. Copilot
token mint outcomes and cached-token expiry do not change readiness. The real
serve lifecycle fails before binding when a local prerequisite is missing, so a
bound production server normally remains ready. Surfaced at `/readyz`.
_Avoid_: healthy (that is liveness, `/healthz`)

**Request-scoped mint failure**:
A Copilot token exchange failure affects only the request whose on-demand mint
failed. That request receives a Surface-shaped `503`; a later authenticated
request performs a new on-demand mint and may recover without a restart.
_Avoid_: degraded, not-ready (those imply a service-wide admission state)
