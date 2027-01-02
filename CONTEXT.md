# copilotd vocabulary

## Credentials and readiness

**API key**: The operator's inbound secret for clients of copilotd.

**GitHub OAuth token**: The long-lived login credential used for the Exchange.

**Copilot token**: The short-lived credential for authenticated calls to Copilot.
_Avoid_: unqualified “token” for any of these three.

**Exchange**: The GitHub call that trades a GitHub OAuth token for a Copilot
token. To **mint** is to obtain one through a successful Exchange.
_Avoid_: refresh (reserved for cached data).

**Ready**: Locally able to attempt service, independent of upstream availability.
_Avoid_: healthy (liveness).

## Forwarding

**Surface**: The inbound API family whose Endpoints share conventions such
as authentication and HTTP error shapes. It does not identify a model vendor.

**Protocol**: The rules for one operation’s requests, responses, lifecycle and
native usage fields. Responses and Chat Completions are distinct Protocols on
the same OpenAI Surface.

**Transport**: How an inference response is delivered. Buffered HTTP, SSE and
WebSocket are three Transports for the same Responses Protocol.

**Route**: An exact upstream path, not the incoming URL.

**Endpoint**: An inbound operation paired with an upstream dependency. Several
Endpoints can share a Route. Local probes and reports are not Endpoints.

**Forwarder**: The part of copilotd that relays requests and responses. An
**upstream call** is an authenticated request to Copilot, not a public data
refresh.

**Shim**: An opt-in inference feature, distinct from HTTP middleware. A
**registration** names one feature and its supported Endpoint bindings.

**Endpoint binding**: The protocol-specific operations a Shim uses on one
Endpoint. Responses HTTP and WebSocket have separate bindings.

**Chain**: The ordered Shim **instances** for one eligible HTTP request or
established WebSocket session. A Chain can be empty.

**Decline by passthrough**: Leave uncertain input unchanged and continue.

**Message**: One reassembled WebSocket message, distinct from an SSE frame
and the Anthropic Messages API.

**Terminal event**: An SSE event that establishes an end, not necessarily
success. A **synthesized terminal** is a local error replacing a missing end.

## Catalogs and model identity

**Catalog**: A model list rendered for a client, unlike raw Copilot `/models`.
A provider-shaped Catalog uses Copilot values; the **Codex catalog** carries
Codex behavior and instructions.

**Codex catalog alias**: A live Copilot model ID advertised with another Codex
entry's metadata. The **metadata source** is not the inference target.

**Main model**: The model selected for a Codex turn. The **reviewer model**
handles its Guardian review.

**Model override**: An operator-selected substitution in an inference request.
_Avoid_: model alias (Catalog presentation).

**Requested model**: The model in the upstream-bound HTTP request after
substitution, not necessarily the client's original choice. Unknown differs
from an empty string. Unavailable for WebSocket Turns.

**Reported model**: The model named in the upstream completion.

**Model vendor**: The organization Copilot names in a model’s `vendor` field.
This is Catalog metadata, not an observation about a Turn.
_Avoid_: unqualified “provider” for model identity.

**Pricing model**: The original-provider/model pair matched to a Reported
model for valuation. The original provider identifies whose rates to use,
not who served the Turn.

## Usage

**Turn**: One qualifying successful completion observed by the **Usage meter**.
A WebSocket session can contain many Turns.
_Avoid_: request, session.

**Reported service tier**: The tier stated by an upstream completion (Responses
or Chat Completions), not the tier requested.

**Usage report**: An aggregation of persisted Turns by calendar period and
exact Reported model across Protocols and Transports. **Pricing coverage**
accounts for priced and excluded Turns, not completeness of collection.

**Estimated cost**: The current original-provider valuation of priceable Turns.
_Avoid_: spend, billed cost, savings.
