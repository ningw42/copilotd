package shim_test

import (
	"context"
	"slices"
	"testing"

	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/protocol/chatcompletions"
	"github.com/ningw42/copilotd/internal/protocol/counttokens"
	"github.com/ningw42/copilotd/internal/protocol/interactions"
	"github.com/ningw42/copilotd/internal/protocol/messages"
	"github.com/ningw42/copilotd/internal/protocol/responses"
	"github.com/ningw42/copilotd/internal/shim"
	"github.com/ningw42/copilotd/internal/shim/internal/binding"
	"github.com/ningw42/copilotd/internal/shimregistry"
	"github.com/ningw42/copilotd/internal/sse"
	"github.com/ningw42/copilotd/internal/usage"
)

// These assignments check the actual slots without constructing hooks.
// Go rejects overlapping terms in the union, including aliases between
// otherwise identical bindings. Exact shapes pin the closed D1 capabilities.
type distinctHookTypes interface {
	messages.Hooks | counttokens.Hooks | responses.HTTPHooks | responses.WSHooks | chatcompletions.Hooks | interactions.Hooks
}

var (
	_ func(context.Context) messages.Hooks        = shim.Registration{}.Messages
	_ func(context.Context) counttokens.Hooks     = shim.Registration{}.CountTokens
	_ func(context.Context) responses.HTTPHooks   = shim.Registration{}.ResponsesHTTP
	_ func(context.Context) responses.WSHooks     = shim.Registration{}.ResponsesWS
	_ func(context.Context) chatcompletions.Hooks = shim.Registration{}.ChatCompletions
	_ func(context.Context) interactions.Hooks    = shim.Registration{}.Interactions

	_ struct {
		RewriteRequestModel   func(string) (string, bool)
		ObserveRequestedModel func(*string)
		ObserveCompletion     func(messages.Completion)
	} = messages.Hooks{}
	_ struct{ RewriteRequestModel func(string) (string, bool) } = counttokens.Hooks{}
	_ struct{ RewriteRequestModel func(string) (string, bool) } = chatcompletions.Hooks{}
	_ struct{ RewriteRequestModel func(string) (string, bool) } = interactions.Hooks{}
	_ struct {
		RewriteRequestModel   func(string) (string, bool)
		ObserveRequestedModel func(*string)
		ObserveCompletion     func(responses.Completion)
	} = responses.HTTPHooks{}
	_ struct {
		RewriteCreationModel func(string) (string, bool)
		ObserveCompletion    func(responses.Completion)
	} = responses.WSHooks{}
)

func TestBindingSnapshotsOnlyEnabledEndpointFactories(t *testing.T) {
	var httpCalls, wsCalls int
	registry := shim.Registry{
		{Name: "disabled", ResponsesHTTP: func(context.Context) responses.HTTPHooks { panic("disabled factory") }},
		{Name: "empty", Enabled: true,
			ResponsesHTTP: func(context.Context) responses.HTTPHooks { httpCalls++; return responses.HTTPHooks{} },
			ResponsesWS:   func(context.Context) responses.WSHooks { wsCalls++; return responses.WSHooks{} },
		},
	}
	http := registry.BindHTTP(endpoint.OpenAIResponsesHTTP())
	ws := registry.BindWS(endpoint.OpenAIResponsesWS())
	excluded := registry.BindHTTP(endpoint.AnthropicCountTokens())
	clear(registry)
	if httpCalls != 0 || wsCalls != 0 {
		t.Fatal("mount constructed a Shim")
	}
	ctx := t.Context()
	for _, plan := range []shim.Plan{excluded, http, http, ws} {
		chain := plan.NewChain(ctx)
		if chain.HasBufferedTransformer() || chain.StreamAdapter(ctx, nil) != nil || chain.WSClientAdapter(ctx, nil) != nil || chain.WSServerAdapter(ctx, nil) != nil {
			t.Fatal("empty callbacks installed transport hooks")
		}
	}
	if httpCalls != 2 || wsCalls != 1 {
		t.Fatalf("constructed HTTP=%d WS=%d, want 2 and 1", httpCalls, wsCalls)
	}
}

func TestEachHTTPBindingRunsOnlyItsOwnRewrite(t *testing.T) {
	rewrite := func(label string) func(string) (string, bool) {
		return func(model string) (string, bool) { return label + model, true }
	}
	registry := shim.Registry{{Name: "typed", Enabled: true,
		Messages: func(context.Context) messages.Hooks { return messages.Hooks{RewriteRequestModel: rewrite("messages:")} },
		CountTokens: func(context.Context) counttokens.Hooks {
			return counttokens.Hooks{RewriteRequestModel: rewrite("count:")}
		},
		ChatCompletions: func(context.Context) chatcompletions.Hooks {
			return chatcompletions.Hooks{RewriteRequestModel: rewrite("chat:")}
		},
		Interactions: func(context.Context) interactions.Hooks {
			return interactions.Hooks{RewriteRequestModel: rewrite("interactions:")}
		},
		ResponsesHTTP: func(context.Context) responses.HTTPHooks {
			return responses.HTTPHooks{RewriteRequestModel: rewrite("responses:")}
		},
	}}
	ctx := t.Context()
	for _, tc := range []struct {
		ep   endpoint.HTTPForward
		want string
	}{
		{endpoint.AnthropicMessages(), "messages:A"},
		{endpoint.AnthropicCountTokens(), "count:A"},
		{endpoint.OpenAIChatCompletions(), "chat:A"},
		{endpoint.GoogleInteractions(), "interactions:A"},
		{endpoint.OpenAIResponsesHTTP(), "responses:A"},
	} {
		c := registry.BindHTTP(tc.ep).NewChain(ctx)
		if c.HasBufferedTransformer() || c.StreamAdapter(ctx, nil) != nil {
			t.Errorf("%s: rewrite installed response hooks", tc.ep.Upstream())
		}
		_, got, err := c.RunRequest(ctx, "", nil, []byte(`{ "model" : "A" }`))
		if err != nil || string(got) != `{ "model" : "`+tc.want+`" }` {
			t.Errorf("%s: got %s, %v, want model %s", tc.ep.Upstream(), got, err, tc.want)
		}
	}
	const agent = `{"model":"A","agent":null}`
	_, got, err := registry.BindHTTP(endpoint.GoogleInteractions()).NewChain(ctx).RunRequest(ctx, "", nil, []byte(agent))
	if err != nil || string(got) != agent {
		t.Errorf("rewrote agent request: %s %v", got, err)
	}
}

func TestOrderedRequestStepsReadCurrentBytesAndSubmitOnce(t *testing.T) {
	for _, outer := range []bool{true, false} {
		var turns []usage.Turn
		sink := recordFunc(func(turn usage.Turn) { turns = append(turns, turn) })
		registry := shimregistry.Canonical(sink, map[string]string{"A": "B", "AA": "BB", "B": "C"})
		for i := range registry {
			registry[i].Enabled = true
		}
		var seen []string
		probe := shim.Registration{Name: "probe", Enabled: true, ResponsesHTTP: func(context.Context) responses.HTTPHooks {
			return responses.HTTPHooks{
				RewriteRequestModel: func(model string) (string, bool) {
					seen = append(seen, model)
					return model + model, true
				},
				ObserveRequestedModel: func(model *string) { seen = append(seen, *model) },
			}
		}}
		index := 0
		want := []string{"A", "BB"}
		if !outer {
			// A later rewriter must also precede the meter's attribution.
			index = len(registry)
			want = []string{"B", "BB"}
		}
		registry = slices.Insert(registry, index, probe)
		ctx := t.Context()
		c := registry.BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx)
		_, got, err := c.RunRequest(ctx, "", nil, []byte(`{"model":"A"}`))
		if err != nil || string(got) != `{"model":"BB"}` || !slices.Equal(seen, want) {
			t.Errorf("outer=%v: got %s %v, saw %v, want %v", outer, got, err, seen, want)
		}
		const response = `{"id":"r","model":"reported","status":"completed","usage":{"input_tokens":1,"output_tokens":2}}`
		if got, err := c.RunBuffered(ctx, []byte(response)); err != nil || string(got) != response {
			t.Errorf("response = %q %v", got, err)
		}
		if len(turns) != 1 || turns[0].RequestedModel == nil || *turns[0].RequestedModel != "BB" || turns[0].Model != "reported" {
			t.Errorf("outer=%v: Turns = %+v", outer, turns)
		}
	}
}

func TestOrderedCreationRewritesReadCurrentMessageOnce(t *testing.T) {
	const creation = `{"type":"response.create","model":"A"}`
	for _, tc := range []struct {
		name       string
		outer      bool
		seen, want string
	}{
		{"probe first", true, "A", "after-both"},
		{"override first", false, "B", "probe-B"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A second application of the override would also be visible.
			registry := shimregistry.Canonical(nil, map[string]string{
				"A": "B", "B": "twice", "probe-A": "after-both", "after-both": "twice", "probe-B": "twice",
			})
			for i := range registry {
				registry[i].Enabled = registry[i].Name == "model-override"
			}
			var seen []string
			probe := shim.Registration{Name: "probe", Enabled: true, ResponsesWS: func(context.Context) responses.WSHooks {
				return responses.WSHooks{RewriteCreationModel: func(model string) (string, bool) {
					seen = append(seen, model)
					return "probe-" + model, true
				}}
			}}
			if tc.outer {
				registry = append(shim.Registry{probe}, registry...)
			} else {
				registry = append(registry, probe)
			}
			ctx := t.Context()
			client := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx).WSClientAdapter(ctx, nil)
			msg := &shim.Message{Kind: shim.MessageText, Data: []byte(creation)}
			want := `{"type":"response.create","model":"` + tc.want + `"}`
			if !client(ctx, msg) || msg.Kind != shim.MessageText || string(msg.Data) != want || !slices.Equal(seen, []string{tc.seen}) {
				t.Errorf("got %v %q, saw %v, want Text %q and one lookup of %q", msg.Kind, msg.Data, seen, want, tc.seen)
			}
		})
	}
}

type recordFunc func(usage.Turn)

func (f recordFunc) Record(turn usage.Turn) { f(turn) }

func meterRegistryWithProbe(record recordFunc, probe shim.Registration, outer bool) (shim.Registry, []string) {
	registry := enabledUsageMeterRegistry(record)
	if outer {
		return append(shim.Registry{probe}, registry...), []string{"meter", "probe"}
	}
	return append(registry, probe), []string{"probe", "meter"}
}

func TestLegacyMessagesMeterOnlyInstallsPresentObservers(t *testing.T) {
	const request = `{"model":"requested"}`
	const message = `{"id":"m","type":"message","model":"reported","stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":2}}`
	var observed string
	var completions []usage.Transport
	requestOnly := messages.Hooks{ObserveRequestedModel: func(model *string) { observed = *model }}
	completionOnly := messages.Hooks{ObserveCompletion: func(c messages.Completion) { completions = append(completions, c.Transport) }}
	for _, tc := range []struct {
		name           string
		factory        func(context.Context) messages.Hooks
		wantModel      string
		wantCompletion bool
	}{
		{name: "nil factory"},
		{name: "empty hooks", factory: func(context.Context) messages.Hooks { return messages.Hooks{} }},
		{name: "request only", factory: func(context.Context) messages.Hooks { return requestOnly }, wantModel: "requested"},
		{name: "completion only", factory: func(context.Context) messages.Hooks { return completionOnly }, wantCompletion: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observed, completions = "", nil
			ctx := t.Context()
			row := shim.WithLegacyMessagesMeter(shim.Registration{Name: "meter", Enabled: true}, tc.factory)
			chain := shim.Registry{row}.BindHTTP(endpoint.AnthropicMessages()).NewChain(ctx)
			if _, got, err := chain.RunRequest(ctx, "", nil, []byte(request)); err != nil || string(got) != request || observed != tc.wantModel {
				t.Fatalf("request = %q, %v; observed %q", got, err, observed)
			}
			stream := chain.StreamAdapter(ctx, nil)
			if chain.HasBufferedTransformer() != tc.wantCompletion || (stream != nil) != tc.wantCompletion {
				t.Fatalf("buffered and SSE participation must match completion observer = %v", tc.wantCompletion)
			}
			if got, err := chain.RunBuffered(ctx, []byte(message)); err != nil || string(got) != message {
				t.Fatalf("buffered = %q, %v", got, err)
			}
			if stream != nil {
				sendMessageFrame(t, stream, "message_start", `{"type":"message_start","message":`+message+`}`)
				sendMessageFrame(t, stream, "message_stop", `{"type":"message_stop"}`)
				if !slices.Equal(completions, []usage.Transport{usage.TransportBuffered, usage.TransportSSE}) {
					t.Fatalf("completions = %v", completions)
				}
			}
		})
	}
}

func TestMixedMessagesObserversRunOnceInReverseWithOwnedEvidence(t *testing.T) {
	const message = `{"id":"m","type":"message","model":"reported","stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":2,"cache_read_input_tokens":3}}`
	for _, transport := range []usage.Transport{usage.TransportBuffered, usage.TransportSSE} {
		for _, outer := range []bool{true, false} {
			var order []string
			var recorded usage.Turn
			probe := shim.Registration{Name: "probe", Enabled: true, Messages: func(context.Context) messages.Hooks {
				return messages.Hooks{ObserveCompletion: func(c messages.Completion) {
					order = append(order, "probe")
					if c.ResponseID != "m" || c.Transport != transport || c.Usage.CacheReadInputTokens == nil || *c.Usage.CacheReadInputTokens != 3 {
						t.Fatalf("completion = %+v", c)
					}
					*c.Usage.CacheReadInputTokens = 42
				}}
			}}
			registry, want := meterRegistryWithProbe(func(turn usage.Turn) {
				order = append(order, "meter")
				recorded = turn
			}, probe, outer)
			ctx := t.Context()
			chain := registry.BindHTTP(endpoint.AnthropicMessages()).NewChain(ctx)
			if transport == usage.TransportBuffered {
				if got, err := chain.RunBuffered(ctx, []byte(message)); err != nil || string(got) != message {
					t.Fatalf("buffered = %q, %v", got, err)
				}
			} else {
				stream := chain.StreamAdapter(ctx, nil)
				sendMessageFrame(t, stream, "message_start", `{"type":"message_start","message":`+message+`}`)
				sendMessageFrame(t, stream, "message_stop", `{"type":"message_stop"}`)
			}
			native, ok := recorded.Usage.(usage.AnthropicUsage)
			if !slices.Equal(order, want) || recorded.Transport != transport || recorded.ResponseID != "m" || !ok || native.CacheReadInputTokens == nil || *native.CacheReadInputTokens != 3 {
				t.Errorf("%s: order %v, want %v with independent evidence; Turn=%+v", transport, order, want, recorded)
			}
		}
	}
}

func TestResponsesObserversRunOnceInReverseWithOwnedEvidence(t *testing.T) {
	const response = `{"id":"r","model":"reported","status":"completed","service_tier":"default","usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`
	const event = `{"type":"response.completed","response":` + response + `}`
	for _, transport := range []usage.Transport{usage.TransportBuffered, usage.TransportSSE, usage.TransportWebSocket} {
		for _, outer := range []bool{true, false} {
			var order []string
			var recorded usage.Turn
			observe := func(c responses.Completion) {
				order = append(order, "probe")
				if c.ResponseID != "r" || c.Transport != transport || c.ServiceTier == nil || *c.ServiceTier != "default" ||
					c.Usage.TotalTokens == nil || *c.Usage.TotalTokens != 3 {
					t.Fatalf("completion = %+v", c)
				}
				*c.ServiceTier = "changed"
				*c.Usage.TotalTokens = 42
			}
			probe := shim.Registration{Name: "probe", Enabled: true,
				ResponsesHTTP: func(context.Context) responses.HTTPHooks { return responses.HTTPHooks{ObserveCompletion: observe} },
				ResponsesWS:   func(context.Context) responses.WSHooks { return responses.WSHooks{ObserveCompletion: observe} },
			}
			registry, want := meterRegistryWithProbe(func(turn usage.Turn) {
				order = append(order, "meter")
				recorded = turn
			}, probe, outer)
			ctx := t.Context()
			switch transport {
			case usage.TransportBuffered:
				c := registry.BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx)
				if got, err := c.RunBuffered(ctx, []byte(response)); err != nil || string(got) != response {
					t.Fatalf("buffered response = %q, %v", got, err)
				}
			case usage.TransportSSE:
				stream := registry.BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx).StreamAdapter(ctx, nil)
				const raw = "event: response.completed\ndata: " + event + "\n\n"
				if got := stream.Transform(ctx, sse.Frame{Type: "response.completed", Raw: []byte(raw)}); len(got) != 1 || string(got[0].Raw) != raw {
					t.Fatalf("SSE = %q", got)
				}
			case usage.TransportWebSocket:
				server := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx).WSServerAdapter(ctx, nil)
				msg := &shim.Message{Kind: shim.MessageBinary, Data: []byte(event)}
				if !server(ctx, msg) || msg.Kind != shim.MessageBinary || string(msg.Data) != event {
					t.Fatalf("Message = %+v", msg)
				}
			}
			native, ok := recorded.Usage.(usage.OpenAIUsage)
			if !slices.Equal(order, want) || recorded.Transport != transport || recorded.OpenAIServiceTier == nil || *recorded.OpenAIServiceTier != "default" ||
				!ok || native.TotalTokens == nil || *native.TotalTokens != 3 {
				t.Errorf("%s: order %v, want %v with independent evidence; Turn=%+v", transport, order, want, recorded)
			}
		}
	}
}

func sendMessageFrame(t *testing.T, stream sse.FrameTransformer, kind, data string) {
	t.Helper()
	raw := "event: " + kind + "\ndata: " + data + "\n\n"
	if frames := stream.Transform(t.Context(), sse.Frame{Type: kind, Raw: []byte(raw)}); len(frames) != 1 || string(frames[0].Raw) != raw {
		t.Fatalf("frames = %q", frames)
	}
}

func TestMessagesObserversKeepRequestAndStreamStatePerInstance(t *testing.T) {
	var got []string
	registry := shim.Registry{{Name: "messages", Enabled: true, Messages: func(context.Context) messages.Hooks {
		var requested string
		return messages.Hooks{
			ObserveRequestedModel: func(model *string) { requested = *model },
			ObserveCompletion: func(c messages.Completion) {
				if c.Usage.InputTokens != 1 || c.Usage.OutputTokens != 2 || c.Model != "model" {
					t.Errorf("bad evidence: %+v", c)
				}
				got = append(got, requested+":"+string(c.Transport)+":"+c.ResponseID)
			},
		}
	}}}
	plan := registry.BindHTTP(endpoint.AnthropicMessages())
	ctx := t.Context()
	start := func(model string) *shim.Chain {
		c := plan.NewChain(ctx)
		if _, _, err := c.RunRequest(ctx, "", nil, []byte(`{"model":"`+model+`"}`)); err != nil {
			t.Fatal(err)
		}
		if !c.HasBufferedTransformer() {
			t.Fatal("completion observer did not request buffering")
		}
		return c
	}
	const buffered = `{"type":"message","id":"m","model":"model","stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":2}}`
	if body, err := start("one").RunBuffered(ctx, []byte(buffered)); err != nil || string(body) != buffered {
		t.Fatalf("body = %q, %v", body, err)
	}
	a, b := start("two").StreamAdapter(ctx, nil), start("three").StreamAdapter(ctx, nil)
	sendMessageFrame(t, a, "message_start", `{"type":"message_start","message":{"id":"a","model":"model","usage":{"input_tokens":1,"output_tokens":2}}}`)
	sendMessageFrame(t, b, "message_start", `{"type":"message_start","message":{"id":"b","model":"model","usage":{"input_tokens":1,"output_tokens":2}}}`)
	sendMessageFrame(t, b, "message_stop", `{"type":"message_stop"}`)
	sendMessageFrame(t, a, "message_stop", `{"type":"message_stop"}`)
	if want := []string{"one:buffered:m", "three:sse:b", "two:sse:a"}; !slices.Equal(got, want) {
		t.Fatalf("observations = %v, want %v", got, want)
	}
}

func TestReplacingOneSlotDoesNotRunItsBridgeOrDisplaceAnotherBinding(t *testing.T) {
	// Simulate migrating only the HTTP binding of a legacy registration.
	legacyHTTP := func(context.Context) any {
		t.Fatal("constructed a legacy instance despite a typed HTTP factory")
		return nil
	}
	legacyWS := func(context.Context) any {
		return clientMessageTransformFunc(func(_ context.Context, msg *shim.Message) bool {
			msg.Data = []byte(`{"type":"response.create","model":"legacy"}`)
			return true
		})
	}
	row := binding.Bridge(shim.Registration{Name: "probe", Enabled: true}, map[endpoint.HTTPForward]binding.Factory[any]{
		endpoint.OpenAIResponsesHTTP(): legacyHTTP,
	}, legacyWS)
	row.ResponsesHTTP = func(context.Context) responses.HTTPHooks {
		return responses.HTTPHooks{RewriteRequestModel: func(model string) (string, bool) { return "typed", model == "a" }}
	}
	registry := shim.Registry{row}
	ctx := t.Context()
	http := registry.BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx)
	if _, got, err := http.RunRequest(ctx, "", nil, []byte(`{"model":"a"}`)); err != nil || string(got) != `{"model":"typed"}` {
		t.Fatalf("HTTP: got %s, %v", got, err)
	}
	client := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx).WSClientAdapter(ctx, nil)
	msg := &shim.Message{Kind: shim.MessageText, Data: []byte(`{"type":"response.create","model":"a"}`)}
	if client == nil || !client(ctx, msg) || string(msg.Data) != `{"type":"response.create","model":"legacy"}` {
		t.Fatalf("WebSocket: got %s", msg.Data)
	}
}
