package apierror

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/ningw42/copilotd/internal/endpoint"
)

// TestWriteShapesAndStatus asserts every (Surface, kind) pair emits the right
// HTTP status, Content-Type, and JSON body shape from the single mapping table.
func TestWriteShapesAndStatus(t *testing.T) {
	tests := []struct {
		kind       Kind
		wantStatus int
		anthropic  string // Anthropic error.type
		openai     string // OpenAI error.type
		openaiCode string // OpenAI error.code ("" ⇒ expect JSON null)
		googleCode string // Google error.code
	}{
		{Unauthorized, 401, "authentication_error", "invalid_request_error", "invalid_api_key", "authentication"},
		{NotReady, 503, "api_error", "api_error", "", "service_unavailable"},
		{BackgroundUnsupported, 400, "invalid_request_error", "invalid_request_error", "", "invalid_request"},
		{NotAWebSocketUpgrade, 426, "invalid_request_error", "invalid_request_error", "", "invalid_request"},
		{PayloadTooLarge, 413, "invalid_request_error", "invalid_request_error", "", "invalid_request"},
		{BadGateway, 502, "api_error", "api_error", "", "api_error"},
		{GatewayTimeout, 504, "api_error", "api_error", "", "deadline_exceeded"},
		{ShimError, 500, "api_error", "api_error", "", "api_error"},
		{InvalidRequest, 400, "invalid_request_error", "invalid_request_error", "", "invalid_request"},
	}

	for _, tc := range tests {
		t.Run("google/"+kindName(tc.kind), func(t *testing.T) {
			rec := httptest.NewRecorder()
			Write(rec, endpoint.Google, tc.kind, "boom")
			want := `{"error":{"code":"` + tc.googleCode + `","message":"boom"}}`
			if rec.Code != tc.wantStatus || rec.Header().Get("Content-Type") != "application/json" || rec.Body.String() != want {
				t.Errorf("got %d %v %s, want %d JSON %s", rec.Code, rec.Header(), rec.Body.String(), tc.wantStatus, want)
			}
		})

		t.Run("anthropic", func(t *testing.T) {
			rec := httptest.NewRecorder()
			Write(rec, endpoint.Anthropic, tc.kind, "boom")
			if rec.Code != tc.wantStatus {
				t.Errorf("kind %d: status = %d, want %d", tc.kind, rec.Code, tc.wantStatus)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("kind %d: Content-Type = %q, want application/json", tc.kind, ct)
			}
			var got struct {
				Type  string `json:"type"`
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("kind %d: body not JSON: %v (%s)", tc.kind, err, rec.Body.String())
			}
			if got.Type != "error" {
				t.Errorf("kind %d: top type = %q, want error", tc.kind, got.Type)
			}
			if got.Error.Type != tc.anthropic {
				t.Errorf("kind %d: error.type = %q, want %q", tc.kind, got.Error.Type, tc.anthropic)
			}
			if got.Error.Message != "boom" {
				t.Errorf("kind %d: error.message = %q, want boom", tc.kind, got.Error.Message)
			}
		})

		t.Run("openai", func(t *testing.T) {
			rec := httptest.NewRecorder()
			Write(rec, endpoint.OpenAI, tc.kind, "boom")
			if rec.Code != tc.wantStatus {
				t.Errorf("kind %d: status = %d, want %d", tc.kind, rec.Code, tc.wantStatus)
			}
			// Decode into a raw map so a null code/param is observable.
			var raw map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
				t.Fatalf("kind %d: body not JSON: %v (%s)", tc.kind, err, rec.Body.String())
			}
			errObj := struct {
				Message string  `json:"message"`
				Type    string  `json:"type"`
				Code    *string `json:"code"`
				Param   *string `json:"param"`
			}{}
			if err := json.Unmarshal(raw["error"], &errObj); err != nil {
				t.Fatalf("kind %d: error object not JSON: %v", tc.kind, err)
			}
			if errObj.Type != tc.openai {
				t.Errorf("kind %d: error.type = %q, want %q", tc.kind, errObj.Type, tc.openai)
			}
			if errObj.Message != "boom" {
				t.Errorf("kind %d: error.message = %q, want boom", tc.kind, errObj.Message)
			}
			if errObj.Param != nil {
				t.Errorf("kind %d: error.param = %v, want null", tc.kind, *errObj.Param)
			}
			switch {
			case tc.openaiCode == "" && errObj.Code != nil:
				t.Errorf("kind %d: error.code = %q, want null", tc.kind, *errObj.Code)
			case tc.openaiCode != "" && (errObj.Code == nil || *errObj.Code != tc.openaiCode):
				t.Errorf("kind %d: error.code = %v, want %q", tc.kind, errObj.Code, tc.openaiCode)
			}
		})
	}
}

func TestWriteRejectsUnknownSurface(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("Write silently rendered an unknown Surface")
		}
	}()
	Write(httptest.NewRecorder(), endpoint.Surface(99), Unauthorized, "boom")
}

func TestGitHubCopilotWriteMatchesAnthropicForEveryKind(t *testing.T) {
	for kind := range table {
		t.Run(kindName(kind), func(t *testing.T) {
			anthropic := httptest.NewRecorder()
			Write(anthropic, endpoint.Anthropic, kind, "same message")
			githubCopilot := httptest.NewRecorder()
			Write(githubCopilot, endpoint.GitHubCopilot, kind, "same message")

			if githubCopilot.Code != anthropic.Code {
				t.Errorf("status = %d, want Anthropic status %d", githubCopilot.Code, anthropic.Code)
			}
			if !reflect.DeepEqual(githubCopilot.Header(), anthropic.Header()) {
				t.Errorf("headers = %v, want Anthropic headers %v", githubCopilot.Header(), anthropic.Header())
			}
			if !bytes.Equal(githubCopilot.Body.Bytes(), anthropic.Body.Bytes()) {
				t.Errorf("body = %s, want Anthropic body %s", githubCopilot.Body.Bytes(), anthropic.Body.Bytes())
			}
		})
	}
}

func kindName(kind Kind) string {
	return map[Kind]string{
		Unauthorized:          "Unauthorized",
		NotReady:              "NotReady",
		BackgroundUnsupported: "BackgroundUnsupported",
		NotAWebSocketUpgrade:  "NotAWebSocketUpgrade",
		PayloadTooLarge:       "PayloadTooLarge",
		BadGateway:            "BadGateway",
		GatewayTimeout:        "GatewayTimeout",
		ShimError:             "ShimError",
		InvalidRequest:        "InvalidRequest",
	}[kind]
}

func TestRejectCarriesKindAndMessageAsAnError(t *testing.T) {
	err := Reject(InvalidRequest, "unsupported option")
	if err.Kind != InvalidRequest {
		t.Errorf("Kind = %v, want InvalidRequest", err.Kind)
	}
	if err.Msg != "unsupported option" || err.Error() != "unsupported option" {
		t.Errorf("message = %q / %q, want unsupported option", err.Msg, err.Error())
	}
}

func TestWriteStreamErrorInteractions(t *testing.T) {
	for _, tc := range []struct {
		reason        StreamReason
		code, message string
	}{
		{StreamEnded, "api_error", "upstream stream ended before a terminal event"},
		{StreamFailed, "api_error", "upstream stream failed"},
		{StreamStalled, "gateway_timeout", "upstream stream stalled"},
		{StreamShimFailed, "api_error", "shim failed"},
	} {
		rec := httptest.NewRecorder()
		if err := WriteStreamError(rec, endpoint.GoogleInteractions(), tc.reason); err != nil {
			t.Fatal(err)
		}
		want := "event: error\ndata: " + `{"event_type":"error","error":{"code":"` + tc.code + `","message":"copilotd: ` + tc.message + `"}}` + "\n\n"
		if !rec.Flushed || rec.Body.String() != want {
			t.Errorf("reason %d: flushed=%t body=%q, want flushed %q", tc.reason, rec.Flushed, rec.Body, want)
		}
	}
}

func TestWriteStreamErrorRejectsNonStreamingEndpoint(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("WriteStreamError silently rendered a non-streaming Endpoint")
		}
	}()
	WriteStreamError(httptest.NewRecorder(), endpoint.AnthropicCountTokens(), StreamFailed)
}

func TestWriteStreamErrorAnthropicEnded(t *testing.T) {
	rec := httptest.NewRecorder()

	WriteStreamError(rec, endpoint.AnthropicMessages(), StreamEnded)

	const want = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"copilotd: upstream stream ended before a terminal event\"}}\n\n"
	if got := rec.Body.String(); got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	if !rec.Flushed {
		t.Error("stream error was not flushed")
	}
}

func TestWriteStreamErrorAnthropicFailed(t *testing.T) {
	rec := httptest.NewRecorder()

	WriteStreamError(rec, endpoint.AnthropicMessages(), StreamFailed)

	const want = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"copilotd: upstream stream failed\"}}\n\n"
	if got := rec.Body.String(); got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	if !rec.Flushed {
		t.Error("stream error was not flushed")
	}
}

func TestWriteStreamErrorAnthropicStalled(t *testing.T) {
	rec := httptest.NewRecorder()

	if err := WriteStreamError(rec, endpoint.AnthropicMessages(), StreamStalled); err != nil {
		t.Fatalf("WriteStreamError() error = %v", err)
	}

	const want = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"copilotd: upstream stream stalled\"}}\n\n"
	if got := rec.Body.String(); got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	if !rec.Flushed {
		t.Error("stream error was not flushed")
	}
}

func TestWriteStreamErrorShimFailureUsesNativeShape(t *testing.T) {
	tests := []struct {
		name string
		ep   endpoint.HTTPForward
		want string
	}{
		{
			name: "Anthropic",
			ep:   endpoint.AnthropicMessages(),
			want: "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"copilotd: shim failed\"}}\n\n",
		},
		{
			name: "Chat Completions",
			ep:   endpoint.OpenAIChatCompletions(),
			want: "data: {\"error\":{\"message\":\"copilotd: shim failed\",\"type\":\"api_error\",\"code\":null,\"param\":null}}\n\n",
		},
		{
			name: "Responses",
			ep:   endpoint.OpenAIResponsesHTTP(),
			want: "event: error\ndata: {\"type\":\"error\",\"code\":null,\"message\":\"copilotd: shim failed\",\"param\":null}\n\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			if err := WriteStreamError(rec, tc.ep, StreamShimFailed); err != nil {
				t.Fatalf("WriteStreamError: %v", err)
			}
			if got := rec.Body.String(); got != tc.want {
				t.Errorf("body = %q, want %q", got, tc.want)
			}
			if !rec.Flushed {
				t.Error("stream shim error was not flushed")
			}
		})
	}
}

func TestWriteStreamErrorResponsesUsesBareNativeShape(t *testing.T) {
	tests := []struct {
		name   string
		reason StreamReason
		want   string
	}{
		{
			name:   "ended",
			reason: StreamEnded,
			want:   "event: error\ndata: {\"type\":\"error\",\"code\":null,\"message\":\"copilotd: upstream stream ended before a terminal event\",\"param\":null}\n\n",
		},
		{
			name:   "stalled",
			reason: StreamStalled,
			want:   "event: error\ndata: {\"type\":\"error\",\"code\":null,\"message\":\"copilotd: upstream stream stalled\",\"param\":null}\n\n",
		},
		{
			name:   "failed",
			reason: StreamFailed,
			want:   "event: error\ndata: {\"type\":\"error\",\"code\":null,\"message\":\"copilotd: upstream stream failed\",\"param\":null}\n\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			if err := WriteStreamError(rec, endpoint.OpenAIResponsesHTTP(), tc.reason); err != nil {
				t.Fatalf("WriteStreamError() error = %v", err)
			}
			if got := rec.Body.String(); got != tc.want {
				t.Errorf("body = %q, want %q", got, tc.want)
			}
			if !rec.Flushed {
				t.Error("stream error was not flushed")
			}
		})
	}
}
