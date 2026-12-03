# Opt in individual models to Chat-backed HTTP Responses

Codex CLI sends Responses requests. Copilot advertises some selectable models
solely on Chat Completions. A model override changes the ID and a Catalog
changes discovery. Neither can translate streamed tool calls and their results.

An operator can now select exact model IDs with `responses-chat-models`.
For those IDs the HTTP Responses handler translates the full request, calls
Copilot's Chat Completions Route once, and translates the reply. The Forwarder
selects the alternate Route after request Shims run. It makes no Catalog lookup
or speculative retry. All authenticated calls use the Caller from ADR-0013.
This is an exception to ADR-0007's fixed upstream Route for HTTP Responses.
The WebSocket handshake has no request model on which to make this selection.

The adapter owns per-request output IDs, tool names, argument assembly, and
the conversion of the Chat terminal to a Responses terminal. The SSE engine
from ADR-0002 still owns flushing, keepalives, cancellation and idle deadlines.
Upstream truncation or a malformed stream produces a Responses error. A Chat
finish reason alone cannot complete a stream.

Clients replay full conversation history. The daemon keeps no response-ID
store. Chat reasoning tokens and encrypted Responses reasoning items have
provider-specific formats. The adapter omits both from cross-protocol replay
so the resulting transcript can be used after switching models. Chat-backed
turns report available upstream counts to the client and
use Chat's unmetered policy, preserving ADR-0018's native-evidence contract.
Provider-shaped Catalogs continue to describe native upstream capability. The
Codex picker validates in-session model switches against its catalog. Its opt-in
representation adds live, picker-enabled Chat models selected by this setting.
Native entries and metadata aliases take precedence. Extra entries use Codex's
generic local-model instructions and tool settings, the live Copilot ID, name,
modalities, reasoning efforts and limits, and the lowest picker priority. Medium
effort is selected when offered, otherwise the first supported effort is used.
The empty default preserves native forwarding and discovery throughout.
