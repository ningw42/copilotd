// Package apierror renders copilotd-originated signals in the inbound
// Surface's dialect from a single table, so no other package hand-rolls
// an error body. The Forwarder passes upstream (Copilot) error responses
// through verbatim. This package covers only errors copilotd originates: auth
// (401), unavailable credentials/readiness (503), the unsupported
// background-mode and shim rejects (400), body bounding (413), unexpected shim
// failures (500), copilotd-originated 502/504, and native terminal SSE errors
// after a streaming response is committed.
package apierror

import (
	"encoding/json"
	"net/http"

	"github.com/ningw42/copilotd/internal/endpoint"
)

// Error carries a deliberate surface-native pre-commit rejection.
type Error struct {
	Kind Kind
	Msg  string
}

// Error implements error.
func (e *Error) Error() string { return e.Msg }

// Reject constructs a deliberate surface-native pre-commit rejection.
func Reject(kind Kind, msg string) *Error { return &Error{Kind: kind, Msg: msg} }

// StreamReason identifies why copilotd must originate a terminal SSE error
// after the HTTP response has already been committed.
type StreamReason int

const (
	StreamEnded StreamReason = iota
	StreamFailed
	StreamStalled
	StreamShimFailed
)

var streamMessages = map[StreamReason]string{
	StreamEnded:      "copilotd: upstream stream ended before a terminal event",
	StreamFailed:     "copilotd: upstream stream failed",
	StreamStalled:    "copilotd: upstream stream stalled",
	StreamShimFailed: "copilotd: shim failed",
}

// Kind enumerates every copilotd-originated error condition, each mapped by the
// table below to an HTTP status and the per-surface error type.
type Kind int

const (
	Unauthorized          Kind = iota // 401 — missing or invalid API key
	NotReady                          // 503 — identity cannot supply a credential or local prerequisites are absent
	BackgroundUnsupported             // 400 — background:true on a foreground-only Endpoint
	NotAWebSocketUpgrade              // 426 — OpenAI Responses Route called without a WebSocket upgrade
	PayloadTooLarge                   // 413 — inbound body over the cap
	BadGateway                        // 502 — could not reach the upstream
	GatewayTimeout                    // 504 — upstream call exceeded the deadline
	ShimError                         // 500 — unexpected pre-commit shim failure
	InvalidRequest                    // 400 — invalid request or deliberate shim rejection
)

// entry is one row of the mapping: the HTTP status and each surface's error
// type or code. An empty OpenAI error code renders as JSON null.
type entry struct {
	status        int
	anthropicType string
	openaiType    string
	openaiCode    string
	googleCode    string
}

// table is the single source of truth for status and per-Surface type/code.
var table = map[Kind]entry{
	Unauthorized:          {http.StatusUnauthorized, "authentication_error", "invalid_request_error", "invalid_api_key", "authentication"},
	NotReady:              {http.StatusServiceUnavailable, "api_error", "api_error", "", "service_unavailable"},
	BackgroundUnsupported: {http.StatusBadRequest, "invalid_request_error", "invalid_request_error", "", "invalid_request"},
	NotAWebSocketUpgrade:  {http.StatusUpgradeRequired, "invalid_request_error", "invalid_request_error", "", "invalid_request"},
	PayloadTooLarge:       {http.StatusRequestEntityTooLarge, "invalid_request_error", "invalid_request_error", "", "invalid_request"},
	BadGateway:            {http.StatusBadGateway, "api_error", "api_error", "", "api_error"},
	GatewayTimeout:        {http.StatusGatewayTimeout, "api_error", "api_error", "", "deadline_exceeded"},
	ShimError:             {http.StatusInternalServerError, "api_error", "api_error", "", "api_error"},
	InvalidRequest:        {http.StatusBadRequest, "invalid_request_error", "invalid_request_error", "", "invalid_request"},
}

// Write renders kind for surface as the mapped status plus a JSON body, setting
// Content-Type: application/json. msg is the human-readable message.
func Write(w http.ResponseWriter, surface endpoint.Surface, kind Kind, msg string) {
	e := table[kind]
	payload := body(surface, e, msg)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.status)
	_, _ = w.Write(payload)
}

// WriteStreamError writes and flushes one native-shaped terminal SSE error.
func WriteStreamError(w http.ResponseWriter, ep endpoint.HTTPForward, reason StreamReason) error {
	prefix := "event: error\ndata: "
	var payload []byte
	switch ep.SSEMode() {
	case endpoint.ChatCompletionsSSE:
		// Chat clients recognize an unnamed data frame with an error envelope.
		prefix = "data: "
		payload = body(endpoint.OpenAI, entry{openaiType: "api_error"}, streamMessages[reason])
	case endpoint.ResponsesSSE:
		var b openaiStreamError
		b.Type = "error"
		b.Message = streamMessages[reason]
		payload, _ = json.Marshal(b)
	case endpoint.InteractionsSSE:
		var b googleStreamError
		b.EventType = "error"
		b.Error.Code = "api_error"
		if reason == StreamStalled {
			b.Error.Code = "gateway_timeout"
		}
		b.Error.Message = streamMessages[reason]
		payload, _ = json.Marshal(b)
	case endpoint.MessagesSSE:
		payload = body(endpoint.Anthropic, entry{anthropicType: "api_error"}, streamMessages[reason])
	default:
		panic("apierror: unhandled SSEMode")
	}
	if _, err := w.Write(append(append([]byte(prefix), payload...), '\n', '\n')); err != nil {
		return err
	}
	return http.NewResponseController(w).Flush()
}

// openaiStreamError is the Responses API's bare terminal error event. Code and
// Param stay nil so the native nullable fields serialize as JSON null.
type openaiStreamError struct {
	Type    string  `json:"type"`
	Code    *string `json:"code"`
	Message string  `json:"message"`
	Param   *string `json:"param"`
}

func body(surface endpoint.Surface, e entry, msg string) []byte {
	switch surface {
	case endpoint.OpenAI:
		var b openaiError
		b.Error.Message = msg
		b.Error.Type = e.openaiType
		if e.openaiCode != "" {
			code := e.openaiCode
			b.Error.Code = &code
		}
		out, _ := json.Marshal(b)
		return out
	case endpoint.Google:
		var b googleError
		b.Error.Code = e.googleCode
		b.Error.Message = msg
		out, _ := json.Marshal(b)
		return out
	case endpoint.Anthropic, endpoint.GitHubCopilot:
		// GitHub Copilot deliberately reuses the Anthropic envelope.
		var b anthropicError
		b.Type = "error"
		b.Error.Type = e.anthropicType
		b.Error.Message = msg
		out, _ := json.Marshal(b)
		return out
	default:
		panic("apierror: unhandled Surface")
	}
}

type googleStreamError struct {
	EventType string `json:"event_type"`
	googleError
}

type googleError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// anthropicError renders {"type":"error","error":{"type":"…","message":"…"}}.
type anthropicError struct {
	Type  string `json:"type"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// openaiError renders {"error":{"message":"…","type":"…","code":…,"param":null}}.
// Code and Param are pointers so they serialize to null when unset.
type openaiError struct {
	Error struct {
		Message string  `json:"message"`
		Type    string  `json:"type"`
		Code    *string `json:"code"`
		Param   *string `json:"param"`
	} `json:"error"`
}
