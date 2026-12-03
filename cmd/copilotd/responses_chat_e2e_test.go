package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/sse"
)

func TestResponsesChatRoutingIsOptInAndExact(t *testing.T) {
	const neon = "gemini-4-neon"
	for _, tc := range []struct{ name, allow, path, body, upstream string }{
		{"disabled", "", "/openai/v1/responses", `{ "model":"gemini-4-neon", "unknown":1.00 }`, "/responses"},
		{"other model", neon, "/openai/v1/responses", `{ "model":"gpt-5.4", "unknown":1.00 }`, "/responses"},
		{"case sensitive", neon, "/openai/v1/responses", `{ "Model":"gemini-4-neon" }`, "/responses"},
		{"ambiguous model", neon, "/openai/v1/responses", `{"model":"other","model":"gemini-4-neon"}`, "/responses"},
		{"malformed", neon, "/openai/v1/responses", `{"model":"gemini-4-neon"`, "/responses"},
		{"direct Chat", neon, "/openai/v1/chat/completions", `{ "model":"gemini-4-neon", "messages":[], "unknown":1.00 }`, "/chat/completions"},
		{"Anthropic", neon, "/anthropic/v1/messages", `{ "model":"gemini-4-neon", "messages":[], "unknown":1.00 }`, "/v1/messages"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := lifecycleConfig("fixture-oauth")
			cfg.ResponsesChatModels = tc.allow
			const reply = `{ "unknown":1.00 }`
			base := serveChatFixture(t, cfg, func(w http.ResponseWriter, r *http.Request) {
				got, _ := io.ReadAll(r.Body)
				if r.URL.RequestURI() != tc.upstream+"?x=1" || string(got) != tc.body {
					t.Errorf("forwarded %s %s", r.URL, got)
				}
				w.WriteHeader(202)
				_, _ = io.WriteString(w, reply)
			})
			resp, data := doPhase4Request(t, nil, http.MethodPost, base+tc.path+"?x=1", strings.NewReader(tc.body), chatAuth)
			if resp.StatusCode != 202 || string(data) != reply {
				t.Fatalf("got %d %q", resp.StatusCode, data)
			}
		})
	}
}

func TestResponsesChatToolRoundTrip(t *testing.T) {
	cfg := lifecycleConfig("fixture-oauth")
	cfg.ResponsesChatModels = "other, gemini-fixture"
	cfg.ShimModelOverrideEnabled = true
	cfg.ModelOverrides = map[string]string{"alias": "gemini-fixture"}
	first := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	base := serveChatFixture(t, cfg, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" || r.Header.Get("Authorization") != "Bearer fixture-copilot-token" {
			t.Errorf("unexpected upstream route or auth")
		}
		var req struct {
			Model    string
			Messages []struct {
				Role    string
				Content any
				Calls   []struct {
					ID       string
					Function struct {
						Name      string
						Arguments string
					}
				} `json:"tool_calls"`
				CallID string `json:"tool_call_id"`
			}
			Stream bool
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != "gemini-fixture" {
			t.Errorf("bad Chat request: %v", err)
			return
		}
		if !req.Stream {
			if len(req.Messages) != 3 || req.Messages[1].Role != "assistant" || len(req.Messages[1].Calls) != 1 || req.Messages[2].Role != "tool" || req.Messages[2].CallID != "call_read" || req.Messages[2].Content != "orchid" {
				t.Errorf("bad replay: %#v", req.Messages)
			} else if c := req.Messages[1].Calls[0]; c.ID != "call_read" || c.Function.Name != "fs__read" || c.Function.Arguments != `{"path":"file"}` {
				t.Errorf("wrong call: %#v", c)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"model":"gemini-fixture","choices":[{"index":0,"message":{"role":"assistant","content":"orchid"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":2,"total_tokens":14}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+`{"model":"gemini-fixture","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_read","function":{"name":"fs__read","arguments":"{\"path\":"}}]}}]}`+"\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-first:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "data: "+`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"file\"}"}}]},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done() // [DONE] must close the client response immediately.
	})
	const tools = `[{"type":"namespace","name":"fs","tools":[{"type":"function","name":"read","parameters":{"type":"object"}}]}]`
	req, err := http.NewRequestWithContext(ctx, "POST", base+"/openai/v1/responses", strings.NewReader(`{"model":"alias","stream":true,"input":"read","tools":`+tools+"}"))
	if err != nil {
		t.Fatal(err)
	}
	chatAuth(req)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	frames := sse.NewReader(resp.Body, nil)
	var call json.RawMessage
	var args strings.Builder
	for {
		frame, err := frames.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := frame.Data()
		var event struct {
			Delta    string
			Item     json.RawMessage
			Response struct{ Output []json.RawMessage }
		}
		if err := json.Unmarshal(b, &event); err != nil {
			t.Fatal(err)
		}
		switch frame.Type {
		case "response.function_call_arguments.delta":
			if args.Len() == 0 {
				close(first)
			}
			args.WriteString(event.Delta)
		case "response.completed":
			if len(event.Response.Output) != 1 {
				t.Fatalf("bad terminal: %s", b)
			}
			call = event.Response.Output[0]
		case "error":
			t.Fatalf("unexpected stream error: %s", b)
		}
	}
	if args.String() != `{"path":"file"}` || !bytes.Contains(call, []byte(`"namespace":"fs"`)) {
		t.Fatalf("tool = %s, deltas = %q", call, args.String())
	}
	replay := `{"model":"alias","tools":` + tools + `,"input":[{"role":"user","content":"read"},` + string(call) + `,{"type":"function_call_output","call_id":"call_read","output":"orchid"}]}`
	reply, data := doPhase4Request(t, nil, "POST", base+"/openai/v1/responses", strings.NewReader(replay), chatAuth)
	var output struct {
		Status string
		Output []struct{ Content []struct{ Text string } }
		Usage  struct {
			Input int `json:"input_tokens"`
		}
	}
	if json.Unmarshal(data, &output) != nil || reply.StatusCode != 200 || output.Status != "completed" || output.Usage.Input != 12 || len(output.Output) != 1 || len(output.Output[0].Content) != 1 || output.Output[0].Content[0].Text != "orchid" {
		t.Fatalf("bad final response: %s", data)
	}
}

func TestResponsesChatRejectsStatefulInputAndPreservesUpstreamErrors(t *testing.T) {
	cfg := lifecycleConfig("fixture-oauth")
	cfg.ResponsesChatModels = "gemini"
	const rejection = `{ "error":{"code":"upstream_busy"} }`
	base := serveChatFixture(t, cfg, func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		if strings.Contains(string(data), "previous_response_id") {
			t.Error("stateful input reached Copilot")
		}
		w.Header().Set("Retry-After", "3")
		w.WriteHeader(429)
		_, _ = io.WriteString(w, rejection)
	})
	r, _ := doPhase4Request(t, nil, "POST", base+"/openai/v1/responses", strings.NewReader(`{"model":"gemini","input":"a","previous_response_id":"resp_1"}`), chatAuth)
	if r.StatusCode != 400 {
		t.Fatalf("stateful input status %d", r.StatusCode)
	}
	r, b := doPhase4Request(t, nil, "POST", base+"/openai/v1/responses", strings.NewReader(`{"model":"gemini","input":"a"}`), chatAuth)
	if r.StatusCode != 429 || r.Header.Get("Retry-After") != "3" || string(b) != rejection {
		t.Fatalf("upstream error %d %s", r.StatusCode, b)
	}
}

func TestResponsesChatStreamFailsInResponsesDialect(t *testing.T) {
	for _, tc := range []struct {
		name, wire string
		limit      int64
	}{
		{"truncated", "data: " + `{"choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}` + "\n\n", 4096},
		{"oversized unterminated frame", "data: " + strings.Repeat("x", 8192), 128},
		{"malformed", "data: invalid\n\n", 4096},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := lifecycleConfig("fixture-oauth")
			cfg.ResponsesChatModels = "gemini"
			cfg.MaxBufferedResponseBytes = tc.limit
			base := serveChatFixture(t, cfg, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.wire)
			})
			resp, data := doPhase4Request(t, nil, "POST", base+"/openai/v1/responses", strings.NewReader(`{"input":"hi","model":"gemini","stream":true}`), chatAuth)
			if resp.StatusCode != 200 || bytes.Count(data, []byte("event: error\n")) != 1 || bytes.Contains(data, []byte("response.completed")) || bytes.Contains(data, []byte("[DONE]")) {
				t.Fatalf("unexpected stream: %d %q", resp.StatusCode, data)
			}
		})
	}
}
