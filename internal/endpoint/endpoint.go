// Package endpoint holds copilotd's served-endpoint contracts as
// dependency-light typed facts. Patterns returns strings in net/http
// ServeMux's "METHOD /path" grammar, the package's sole router concession.
package endpoint

import "net/http"

// Surface identifies the inbound API dialect copilotd speaks on a route.
type Surface int

const (
	Anthropic Surface = iota
	OpenAI
	GitHubCopilot
	Google
)

// String returns the Surface's canonical lowercase name.
func (s Surface) String() string {
	switch s {
	case Anthropic:
		return "anthropic"
	case OpenAI:
		return "openai"
	case GitHubCopilot:
		return "github-copilot"
	case Google:
		return "google"
	default:
		return "unknown"
	}
}

// Route is one exact upstream path. Route values are never normalized.
type Route string

const (
	RouteAnthropicMessages     Route = "/v1/messages"
	RouteAnthropicCountTokens  Route = "/v1/messages/count_tokens"
	RouteOpenAIResponses       Route = "/responses"
	RouteOpenAIChatCompletions Route = "/chat/completions"
	RouteGoogleInteractions    Route = "/interactions"
	RouteModels                Route = "/models"
)

// SSEMode identifies the stream protocol of an HTTP-forward Endpoint.
type SSEMode int

const (
	// NeverSSE marks a JSON-only endpoint. A text/event-stream upstream is
	// buffered rather than pumped.
	NeverSSE SSEMode = iota
	// MessagesSSE uses named events; message_stop or error ends the stream.
	MessagesSSE
	// ResponsesSSE uses named events; response.completed, response.failed, response.incomplete or error ends the stream.
	ResponsesSSE
	// ChatCompletionsSSE uses data-only frames; data: [DONE] ends the stream.
	ChatCompletionsSSE
	// InteractionsSSE uses named events; a trailing [DONE] is optional.
	InteractionsSSE
)

// FallbackField names the top-level JSON field used when a named event lacks a name.
func (m SSEMode) FallbackField() string {
	switch m {
	case MessagesSSE, ResponsesSSE:
		return "type"
	case InteractionsSSE:
		return "event_type"
	default:
		return ""
	}
}

// UsesKeepalive reports whether copilotd should send idle comments in lieu of native pings.
func (m SSEMode) UsesKeepalive() bool {
	return m == ResponsesSSE || m == ChatCompletionsSSE || m == InteractionsSSE
}

// HasOptionalTrailer reports whether frames may follow a Terminal event
// even beyond the next keepalive interval.
func (m SSEMode) HasOptionalTrailer() bool { return m == InteractionsSSE }

// IsTerminalEventName reports whether this dialect identifies a terminal event by this name.
func (m SSEMode) IsTerminalEventName(event string) bool {
	switch m {
	case MessagesSSE:
		return event == "message_stop" || event == "error"
	case ResponsesSSE:
		return event == "response.completed" || event == "response.failed" || event == "response.incomplete" || event == "error"
	case InteractionsSSE:
		return event == "interaction.completed" || event == "error"
	default:
		return false
	}
}

// TerminalData returns the single data field value identifying a data-only terminal event.
func (m SSEMode) TerminalData() string {
	if m == ChatCompletionsSSE {
		return "[DONE]"
	}
	return ""
}

type pattern struct {
	method string
	path   string
}

func getAndHead(path string) []pattern {
	return []pattern{{http.MethodGet, path}, {http.MethodHead, path}}
}

// binding is the inbound half shared by every served contract. Its fields stay
// private so callers can observe patterns and Surface without mutating either.
type binding struct {
	surface  Surface
	patterns []pattern
}

// Surface returns the inbound API dialect owned by the binding.
func (b binding) Surface() Surface { return b.surface }

// Patterns returns the exact "METHOD /path" pairs served by the contract.
func (b binding) Patterns() []string {
	patterns := make([]string, len(b.patterns))
	for i, p := range b.patterns {
		patterns[i] = p.method + " " + p.path
	}
	return patterns
}

// Endpoint is the inbound projection shared by every complete contract kind.
// It deliberately carries no upstream fact and is not accepted by behavior
// factories, which take the opaque concrete kinds below.
type Endpoint interface {
	Surface() Surface
	Patterns() []string
}

type httpForwardFacts struct {
	binding
	upstream          Route
	sse               SSEMode
	rejectsBackground bool
}

type wsForwardFacts struct {
	binding
	upstream Route
}

type passthroughFacts struct {
	binding
	upstream Route
}

type catalogFacts struct {
	binding
	upstream      Route
	requiredRoute Route
}

// Each operation's complete served facts are declared once here. Public
// contract values are opaque handles to these private canonical records.
var (
	anthropicMessages = httpForwardFacts{
		binding:  binding{surface: Anthropic, patterns: []pattern{{http.MethodPost, "/anthropic/v1/messages"}}},
		upstream: RouteAnthropicMessages,
		sse:      MessagesSSE,
	}
	anthropicCountTokens = httpForwardFacts{
		binding:  binding{surface: Anthropic, patterns: []pattern{{http.MethodPost, "/anthropic/v1/messages/count_tokens"}}},
		upstream: RouteAnthropicCountTokens,
		sse:      NeverSSE,
	}
	openAIResponsesHTTP = httpForwardFacts{
		binding:           binding{surface: OpenAI, patterns: []pattern{{http.MethodPost, "/openai/v1/responses"}}},
		upstream:          RouteOpenAIResponses,
		sse:               ResponsesSSE,
		rejectsBackground: true,
	}
	openAIChatCompletions = httpForwardFacts{
		binding:  binding{surface: OpenAI, patterns: []pattern{{http.MethodPost, "/openai/v1/chat/completions"}}},
		upstream: RouteOpenAIChatCompletions,
		sse:      ChatCompletionsSSE,
	}
	googleInteractions = httpForwardFacts{
		binding: binding{surface: Google, patterns: []pattern{
			{http.MethodPost, "/google/v1/interactions"},
			{http.MethodPost, "/google/v1beta/interactions"},
			{http.MethodPost, "/google/v1beta/interactions:createPerUserQuota"},
		}},
		upstream:          RouteGoogleInteractions,
		sse:               InteractionsSSE,
		rejectsBackground: true,
	}
	openAIResponsesWS = wsForwardFacts{
		binding:  binding{surface: OpenAI, patterns: []pattern{{http.MethodGet, "/openai/v1/responses"}}},
		upstream: RouteOpenAIResponses,
	}
	models = passthroughFacts{
		binding:  binding{surface: GitHubCopilot, patterns: getAndHead("/models")},
		upstream: RouteModels,
	}
	anthropicCatalog = catalogFacts{
		binding:       binding{surface: Anthropic, patterns: getAndHead("/anthropic/v1/models")},
		upstream:      RouteModels,
		requiredRoute: RouteAnthropicMessages,
	}
	openAICatalog = catalogFacts{
		binding:       binding{surface: OpenAI, patterns: getAndHead("/openai/v1/models")},
		upstream:      RouteModels,
		requiredRoute: RouteOpenAIResponses,
	}
)

// HTTPForward is an immutable HTTP-forward contract. Its zero value is
// AnthropicMessages; the other canonical values come from parameterless
// accessors in this package.
type HTTPForward struct {
	facts *httpForwardFacts
}

func (h HTTPForward) resolved() *httpForwardFacts {
	if h.facts == nil {
		return &anthropicMessages
	}
	return h.facts
}

// Surface returns the contract's inbound API dialect.
func (h HTTPForward) Surface() Surface { return h.resolved().Surface() }

// Patterns returns the contract's inbound ServeMux patterns.
func (h HTTPForward) Patterns() []string { return h.resolved().Patterns() }

// Upstream returns the exact path forwarded upstream.
func (h HTTPForward) Upstream() Route { return h.resolved().upstream }

// SSEMode returns the Endpoint's streaming protocol (NeverSSE for JSON only).
func (h HTTPForward) SSEMode() SSEMode { return h.resolved().sse }

// AllowsSSE reports whether the given upstream status can start this stream.
// Chat and Interactions HTTP rejections are opaque bodies, even if labeled text/event-stream.
func (h HTTPForward) AllowsSSE(status int) bool {
	switch h.SSEMode() {
	case MessagesSSE, ResponsesSSE:
		return true
	case ChatCompletionsSSE, InteractionsSSE:
		return status >= 200 && status < 300
	default:
		return false
	}
}

// RejectsBackground reports whether the unsupported background mode is checked.
func (h HTTPForward) RejectsBackground() bool { return h.resolved().rejectsBackground }

// AnthropicMessages returns the canonical Anthropic Messages HTTP contract.
func AnthropicMessages() HTTPForward { return HTTPForward{} }

// AnthropicCountTokens returns the canonical Anthropic Count Tokens contract.
func AnthropicCountTokens() HTTPForward { return HTTPForward{facts: &anthropicCountTokens} }

// OpenAIResponsesHTTP returns the canonical OpenAI Responses HTTP contract.
func OpenAIResponsesHTTP() HTTPForward { return HTTPForward{facts: &openAIResponsesHTTP} }

// OpenAIChatCompletions returns the canonical OpenAI Chat Completions HTTP contract.
func OpenAIChatCompletions() HTTPForward { return HTTPForward{facts: &openAIChatCompletions} }

// GoogleInteractions returns the canonical Google Interactions HTTP contract.
func GoogleInteractions() HTTPForward { return HTTPForward{facts: &googleInteractions} }

// WSForward is the immutable OpenAI Responses WebSocket contract. Its zero value
// is canonical; no other WebSocket forward is served.
type WSForward struct {
	facts *wsForwardFacts
}

func (w WSForward) resolved() *wsForwardFacts {
	if w.facts == nil {
		return &openAIResponsesWS
	}
	return w.facts
}

// Surface returns the contract's inbound API dialect.
func (w WSForward) Surface() Surface { return w.resolved().Surface() }

// Patterns returns the contract's inbound ServeMux patterns.
func (w WSForward) Patterns() []string { return w.resolved().Patterns() }

// Upstream returns the exact WebSocket path forwarded upstream.
func (w WSForward) Upstream() Route { return w.resolved().upstream }

// OpenAIResponsesWS returns the canonical OpenAI Responses WebSocket contract.
func OpenAIResponsesWS() WSForward { return WSForward{} }

// Passthrough is the immutable raw Models passthrough contract. Its zero value
// is canonical; no other raw passthrough is served.
type Passthrough struct {
	facts *passthroughFacts
}

func (p Passthrough) resolved() *passthroughFacts {
	if p.facts == nil {
		return &models
	}
	return p.facts
}

// Surface returns the contract's inbound API dialect.
func (p Passthrough) Surface() Surface { return p.resolved().Surface() }

// Patterns returns the contract's inbound ServeMux patterns.
func (p Passthrough) Patterns() []string { return p.resolved().Patterns() }

// Upstream returns the exact path served as a raw passthrough.
func (p Passthrough) Upstream() Route { return p.resolved().upstream }

// Models returns the canonical raw GitHub Copilot model source contract.
func Models() Passthrough { return Passthrough{} }

// Catalog is an immutable provider-shaped model catalog contract. Its zero
// value is AnthropicCatalog; OpenAICatalog is the other canonical value.
type Catalog struct {
	facts *catalogFacts
}

func (c Catalog) resolved() *catalogFacts {
	if c.facts == nil {
		return &anthropicCatalog
	}
	return c.facts
}

// Surface returns the contract's inbound API dialect.
func (c Catalog) Surface() Surface { return c.resolved().Surface() }

// Patterns returns the contract's inbound ServeMux patterns.
func (c Catalog) Patterns() []string { return c.resolved().Patterns() }

// Upstream returns the exact path of the catalog's Copilot model source.
func (c Catalog) Upstream() Route { return c.resolved().upstream }

// RequiredRoute returns the route a model must advertise for catalog inclusion.
func (c Catalog) RequiredRoute() Route { return c.resolved().requiredRoute }

// AnthropicCatalog returns the canonical Anthropic provider-shaped model catalog.
func AnthropicCatalog() Catalog { return Catalog{} }

// OpenAICatalog returns the canonical OpenAI provider-shaped model catalog.
func OpenAICatalog() Catalog { return Catalog{facts: &openAICatalog} }
