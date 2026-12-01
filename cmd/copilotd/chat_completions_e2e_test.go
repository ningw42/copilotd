package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/config"
	"github.com/ningw42/copilotd/internal/usage/report"
)

const chatPath = "/openai/v1/chat/completions"

func serveChatFixture(t *testing.T, cfg config.ServeConfig, handler http.HandlerFunc) string {
	t.Helper()
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)
	exchange := newGitHubExchangeStub(t, "fixture-copilot-token", upstream.URL)
	return startServedLifecycle(t, discardLogger(t), serveInput{Config: cfg, Edges: exchangeServeEdges(exchange.server)})
}

func chatAuth(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req.Header.Set("Content-Type", "application/json")
}

// The fixture withholds the rest of the response until the client reads the
// first tool-call fragment. After [DONE] it keeps the connection open: the
// Forwarder must finish without waiting for EOF or an idle timer.
func TestChatCompletionsStreamsThroughDone(t *testing.T) {
	const first = "id: 42\r\ndata: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"read","arguments":"{\""}}]}}]}` + "\r\n\r\n"
	const rest = "data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"path\":\"README.md\"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n" +
		"data: " + `{"choices":[], "usage":{"total_tokens":17}, "extra":1.00}` + "\n\n" + "data:[DONE]\r\n\r\n"
	next := make(chan struct{})
	cfg := lifecycleConfig("fixture-oauth")
	cfg.StreamIdleTimeout, cfg.StreamKeepaliveInterval = 0, 0
	base := serveChatFixture(t, cfg, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, first)
		w.(http.Flusher).Flush()
		select {
		case <-next:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, rest)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+chatPath, strings.NewReader(`{"model":"gemini-fixture","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	chatAuth(req)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got := make([]byte, len(first))
	if _, err := io.ReadFull(resp.Body, got); err != nil || string(got) != first {
		t.Fatalf("first fragment = %q, %v; want %q", got, err, first)
	}
	close(next)
	if tail, err := io.ReadAll(resp.Body); err != nil || string(tail) != rest {
		t.Fatalf("stream after first fragment = %q, %v; want %q followed by EOF", tail, err, rest)
	}
}

func TestChatCompletionsLaterBOMIsContent(t *testing.T) {
	const wire = "data: {}\r\n\r\n\ufeffdata: [DONE]\n\ndata: [DONE]\n\n"
	base := serveChatFixture(t, lifecycleConfig("fixture-oauth"), func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, wire+": after terminal\n\n")
	})
	_, got := doPhase4Request(t, nil, http.MethodPost, base+chatPath, strings.NewReader(`{"stream":true}`), chatAuth)
	if string(got) != wire {
		t.Errorf("got %q, want %q", got, wire)
	}
}

func TestChatCompletionsInterrupted(t *testing.T) {
	// Neither a choice's finish_reason, a literal [DONE] in its content, nor
	// even an unknown Responses-like type substitutes for the Chat terminal event.
	const frame = "data: " + `{"choices":[{"delta":{"content":"[DONE]"},"finish_reason":"stop"}],"type":"response.completed"}` + "\n\n" +
		"data: [DONE]\ndata\n\n" // a second, empty data field adds a newline
	for _, tc := range []struct {
		name, frames, partial, message string
		stall                          bool
	}{
		{"truncated frame", frame, "data: [DONE]", "copilotd: upstream stream ended before a terminal event", false},
		{"stalled", frame, "data: [DONE]", "copilotd: upstream stream stalled", true},
		{"upstream error then EOF", "data: " + `{"error":{"message":"upstream overloaded"}}` + "\n\n", "", "copilotd: upstream stream ended before a terminal event", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := lifecycleConfig("fixture-oauth")
			if tc.stall {
				cfg.StreamIdleTimeout = 100 * time.Millisecond
			}
			base := serveChatFixture(t, cfg, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.frames+tc.partial)
				w.(http.Flusher).Flush()
				if tc.stall {
					<-r.Context().Done()
				}
			})
			client := &http.Client{Timeout: 3 * time.Second}
			resp, got := doPhase4Request(t, client, http.MethodPost, base+chatPath, strings.NewReader(`{"stream":true}`), chatAuth)
			// The incomplete suffix is never a dispatched frame. All complete frames,
			// including an upstream error, precede the synthesized terminal.
			want := tc.frames + "data: " + `{"error":{"message":"` + tc.message + `","type":"api_error","code":null,"param":null}}` + "\n\n"
			if resp.StatusCode != 200 || string(got) != want {
				t.Errorf("interrupted response = %d %q, want 200 %q", resp.StatusCode, got, want)
			}
		})
	}
}

// Include unknown fields that would qualify for the Responses shims. Chat
// must not inherit those shims just because it shares their OpenAI Surface.
func TestChatCompletionsShimScope(t *testing.T) {
	const request = `{ "model":"alias", "messages":[], "unknown":{"model":"alias","n":1.00} }`
	const upstream = `{ "model":"gemini-fixture", "messages":[], "unknown":{"model":"alias","n":1.00} }`
	const completion = `{"id":"chat-1","model":"gemini-fixture","choices":[],"status":"completed","usage":{"prompt_tokens":8,"completion_tokens":2,"input_tokens":8,"output_tokens":2}}`
	const stream = "data: " + `{"choices":[],"output_index":0,"item_id":"first"}` + "\n\ndata: " + `{"choices":[],"output_index":0,"item_id":"second","usage":{"total_tokens":10}}` + "\n\ndata: [DONE]\n\n"
	const control = `{"id":"resp-1","model":"meter-control","status":"completed","usage":{"input_tokens":8,"output_tokens":2}}`
	cfg := meteredLifecycleConfig(t, "fixture-oauth")
	cfg.ShimResponsesItemIDStabilizerEnabled = true
	cfg.ShimModelOverrideEnabled = true
	cfg.ModelOverrides = map[string]string{"alias": "gemini-fixture"}
	base := serveChatFixture(t, cfg, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/responses" {
			_, _ = io.WriteString(w, control)
			return
		}
		got, err := io.ReadAll(r.Body)
		if r.URL.Query().Has("stream") {
			if err != nil || string(got) != `{"stream":true,"model":"gemini-fixture"}` {
				t.Errorf("upstream streaming request = %q, %v", got, err)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, stream)
			return
		}
		if err != nil || string(got) != upstream {
			t.Errorf("upstream buffered request = %q, %v; want %q", got, err, upstream)
		}
		_, _ = io.WriteString(w, completion)
	})
	for _, tc := range []struct{ path, body, want string }{
		{chatPath, request, completion},
		{chatPath + "?stream", `{"stream":true,"model":"alias"}`, stream},
		{"/openai/v1/responses", `{"model":"meter-control"}`, control},
	} {
		resp, got := doUsagePOST(t, t.Context(), base, tc.path, "", tc.body)
		if resp.StatusCode != 200 || string(got) != tc.want {
			t.Fatalf("%s: %d %q, want 200 %q", tc.path, resp.StatusCode, got, tc.want)
		}
	}
	// Once the later Responses Turn is visible, the writer has drained any
	// earlier Chat observations. Only the control should be in the report.
	got := waitForUsageReport(t, base, report.Query{Surface: "openai", Timezone: "UTC"}, func(r report.Report) bool {
		if r.OpenAI != nil {
			for _, m := range r.OpenAI.Models {
				if m.Model == "meter-control" {
					return true
				}
			}
		}
		return false
	})
	if got.OpenAI.Total.Turns != 1 {
		t.Fatalf("OpenAI report includes Chat: %+v", got.OpenAI.Models)
	}
}

// Check the public gates, not just that the happy path reaches Copilot.
func TestChatCompletionsAdmission(t *testing.T) {
	cfg := lifecycleConfig("fixture-oauth")
	cfg.MaxRequestBytes = 2
	base := serveChatFixture(t, cfg, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected upstream request for rejected Chat POST")
	})
	for _, tc := range []struct {
		name, body string
		auth       func(*http.Request)
		status     int
	}{
		{"missing key", "{}", nil, http.StatusUnauthorized},
		{"body over cap", "{ }", chatAuth, http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, _ := doPhase4Request(t, nil, http.MethodPost, base+chatPath, strings.NewReader(tc.body), tc.auth)
			if resp.StatusCode != tc.status {
				t.Fatalf("got %d, want %d", resp.StatusCode, tc.status)
			}
		})
	}
}

func TestChatCompletionsHTTPForward(t *testing.T) {
	const request = `{ "model":"gemini-fixture", "background":true, "messages":[], "unknown":1.00 }`
	for _, tc := range []struct {
		name               string
		status             int
		contentType, reply string
	}{
		{"completion", 200, "application/json", `{ "choices":[], "vendor":1.00 }`},
		{"upstream error", 429, "application/json", `{ "error":{"vendor":"rate_limited"} }`},
		{"upstream error labeled SSE", 503, "text/event-stream", "upstream unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := serveChatFixture(t, lifecycleConfig("fixture-oauth"), func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.RequestURI() != "/chat/completions?preview=1" {
					t.Errorf("upstream request = %s %s", r.Method, r.URL)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer fixture-copilot-token" || r.Header.Get("X-Api-Key") != "" {
					t.Error("upstream did not receive only the Copilot token")
				}
				if got, err := io.ReadAll(r.Body); err != nil || string(got) != request {
					t.Errorf("upstream body = %q, %v; want %q", got, err, request)
				}
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.reply)
			})
			resp, body := doPhase4Request(t, nil, http.MethodPost, base+chatPath+"?preview=1", strings.NewReader(request), func(r *http.Request) { chatAuth(r); r.Header.Set("X-Api-Key", testAPIKey) })
			if resp.StatusCode != tc.status || string(body) != tc.reply || resp.Header.Get("Content-Type") != tc.contentType {
				t.Fatalf("got %d %q %q, want %d %q %q", resp.StatusCode, resp.Header.Get("Content-Type"), body, tc.status, tc.contentType, tc.reply)
			}
		})
	}
}
