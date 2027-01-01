package shim_test

import (
	"bytes"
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
	"github.com/ningw42/copilotd/internal/sse"
	"github.com/ningw42/copilotd/internal/usage"
)

// Go rejects overlapping union terms. Even Count Tokens and Chat must
// have different result types, so their factories cannot be interchanged.
type distinctHookTypes interface {
	messages.Hooks | counttokens.Hooks | responses.HTTPHooks | responses.WSHooks | chatcompletions.Hooks | interactions.Hooks
}

// HTTP execution cannot reject a request, access its envelope or return
// a replacement response to the Forwarder, even on a stream.
var (
	_ func(*shim.Chain, []byte) []byte                                    = (*shim.Chain).RunRequest
	_ func(*shim.Chain, []byte)                                           = (*shim.Chain).ObserveBuffered
	_ func(*shim.Chain, context.Context, *shim.Monitor) sse.FrameObserver = (*shim.Chain).StreamAdapter
	_ func(sse.Frame)                                                     = sse.FrameObserver(nil)
)

// Pin the whole authoring surface, not just the presence of the required
// fields. A raw fallback slot or Requested model observation on WebSocket
// must break compilation, even if no canonical feature uses it.
var (
	_ struct {
		Name            string
		Enabled         bool
		Messages        func(context.Context) messages.Hooks
		CountTokens     func(context.Context) counttokens.Hooks
		ResponsesHTTP   func(context.Context) responses.HTTPHooks
		ResponsesWS     func(context.Context) responses.WSHooks
		ChatCompletions func(context.Context) chatcompletions.Hooks
		Interactions    func(context.Context) interactions.Hooks
	} = shim.Registration{}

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

	_ struct {
		ResponseID string
		Model      string
		Transport  usage.Transport
		Usage      usage.MessagesUsage
	} = messages.Completion{}
	_ struct {
		ResponseID  string
		Model       string
		Transport   usage.Transport
		Usage       usage.ResponsesUsage
		ServiceTier *string
	} = responses.Completion{}
)

func observeBufferedUnchanged(t *testing.T, chain *shim.Chain, body []byte) {
	t.Helper()
	input := bytes.Clone(body)
	chain.ObserveBuffered(input)
	if !bytes.Equal(input, body) {
		t.Fatalf("buffered observation changed %q to %q", body, input)
	}
	clear(input)
}

func assertNoTransportHooks(t *testing.T, chain *shim.Chain) {
	t.Helper()
	ctx := t.Context()
	if chain.HasBufferedObserver() || chain.StreamAdapter(ctx, nil) != nil || chain.WSClientAdapter(ctx, nil) != nil || chain.WSServerAdapter(ctx, nil) != nil {
		t.Fatal("unexpected buffered, SSE or WebSocket hook")
	}
}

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
		assertNoTransportHooks(t, plan.NewChain(ctx))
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
		if c.HasBufferedObserver() || c.StreamAdapter(ctx, nil) != nil {
			t.Errorf("%s: rewrite installed response hooks", tc.ep.Upstream())
		}
		got := c.RunRequest([]byte(`{ "model" : "A" }`))
		if string(got) != `{ "model" : "`+tc.want+`" }` {
			t.Errorf("%s: got %s, want model %s", tc.ep.Upstream(), got, tc.want)
		}
	}
	const agent = `{"model":"A","agent":null}`
	got := registry.BindHTTP(endpoint.GoogleInteractions()).NewChain(ctx).RunRequest([]byte(agent))
	if string(got) != agent {
		t.Errorf("rewrote agent request: %s", got)
	}
}

// The served daemon has just one rewriter. Exercise ordering of multiple
// Interactions lookups at the Chain boundary, not via extra daemon features.
func TestInteractionsRewriteInRegistrationOrder(t *testing.T) {
	rewrite := func(name string) shim.Registration {
		return shim.Registration{Name: name, Enabled: true, Interactions: func(context.Context) interactions.Hooks {
			return interactions.Hooks{RewriteRequestModel: func(model string) (string, bool) { return model + "-" + name, true }}
		}}
	}
	registry := shim.Registry{rewrite("outer"), rewrite("inner")}
	chain := registry.BindHTTP(endpoint.GoogleInteractions()).NewChain(t.Context())
	if got := chain.RunRequest([]byte(`{"model":"base"}`)); string(got) != `{"model":"base-outer-inner"}` {
		t.Fatalf("upstream request = %s, want both rewrites in order", got)
	}
}

func TestOrderedRequestStepsReadCurrentBytesAndSubmitOnce(t *testing.T) {
	for _, outer := range []bool{true, false} {
		var turns []usage.Turn
		sink := recordFunc(func(turn usage.Turn) { turns = append(turns, turn) })
		registry := allShimsEnabled(map[string]string{"A": "B", "AA": "BB", "B": "C"}, sink)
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
		got := c.RunRequest([]byte(`{"model":"A"}`))
		if string(got) != `{"model":"BB"}` || !slices.Equal(seen, want) {
			t.Errorf("outer=%v: got %s, saw %v, want %v", outer, got, seen, want)
		}
		const response = `{"id":"r","model":"reported","status":"completed","usage":{"input_tokens":1,"output_tokens":2}}`
		observeBufferedUnchanged(t, c, []byte(response))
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
			registry := enabledModelOverrideRegistry(map[string]string{
				"A": "B", "B": "twice", "probe-A": "after-both", "after-both": "twice", "probe-B": "twice",
			})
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
			got := client.RewriteCreationModel(shim.MessageText, []byte(creation))
			want := `{"type":"response.create","model":"` + tc.want + `"}`
			if string(got) != want || !slices.Equal(seen, []string{tc.seen}) {
				t.Errorf("got %q, saw %v, want %q and one lookup of %q", got, seen, want, tc.seen)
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

func TestMessagesBindingOnlyInstallsPresentObservers(t *testing.T) {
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
			row := shim.Registration{Name: "probe", Enabled: true, Messages: tc.factory}
			chain := shim.Registry{row}.BindHTTP(endpoint.AnthropicMessages()).NewChain(ctx)
			if got := chain.RunRequest([]byte(request)); string(got) != request || observed != tc.wantModel {
				t.Fatalf("request = %q; observed %q", got, observed)
			}
			stream := chain.StreamAdapter(ctx, nil)
			if chain.HasBufferedObserver() != tc.wantCompletion || (stream != nil) != tc.wantCompletion {
				t.Fatalf("buffered and SSE participation must match completion observer = %v", tc.wantCompletion)
			}
			observeBufferedUnchanged(t, chain, []byte(message))
			if stream != nil {
				stream(shim.SSEEvent(t, "message_start", `{"type":"message_start","message":`+message+`}`))
				stream(shim.SSEEvent(t, "message_stop", `{"type":"message_stop"}`))
				if !slices.Equal(completions, []usage.Transport{usage.TransportBuffered, usage.TransportSSE}) {
					t.Fatalf("completions = %v", completions)
				}
			}
		})
	}
}

func TestMessagesObserversRunOnceInReverseWithOwnedEvidence(t *testing.T) {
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
				observeBufferedUnchanged(t, chain, []byte(message))
			} else {
				stream := chain.StreamAdapter(ctx, nil)
				stream(shim.SSEEvent(t, "message_start", `{"type":"message_start","message":`+message+`}`))
				stream(shim.SSEEvent(t, "message_stop", `{"type":"message_stop"}`))
			}
			native, ok := recorded.Usage.(usage.MessagesUsage)
			if !slices.Equal(order, want) || recorded.Transport != transport || recorded.CompletionID != "m" || !ok || native.CacheReadInputTokens == nil || *native.CacheReadInputTokens != 3 {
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
				observeBufferedUnchanged(t, c, []byte(response))
			case usage.TransportSSE:
				stream := registry.BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx).StreamAdapter(ctx, nil)
				stream(shim.SSEEvent(t, "response.completed", event))
			case usage.TransportWebSocket:
				server := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx).WSServerAdapter(ctx, nil)
				observeWSMessage(t, server, []byte(event))
			}
			native, ok := recorded.Usage.(usage.ResponsesUsage)
			if !slices.Equal(order, want) || recorded.Transport != transport || recorded.Evidence.ServiceTier == nil || *recorded.Evidence.ServiceTier != "default" ||
				!ok || native.TotalTokens == nil || *native.TotalTokens != 3 {
				t.Errorf("%s: order %v, want %v with independent evidence; Turn=%+v", transport, order, want, recorded)
			}
		}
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
		c.RunRequest([]byte(`{"model":"` + model + `"}`))
		if !c.HasBufferedObserver() {
			t.Fatal("completion observer did not request buffering")
		}
		return c
	}
	const buffered = `{"type":"message","id":"m","model":"model","stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":2}}`
	observeBufferedUnchanged(t, start("one"), []byte(buffered))
	a, b := start("two").StreamAdapter(ctx, nil), start("three").StreamAdapter(ctx, nil)
	a(shim.SSEEvent(t, "message_start", `{"type":"message_start","message":{"id":"a","model":"model","usage":{"input_tokens":1,"output_tokens":2}}}`))
	b(shim.SSEEvent(t, "message_start", `{"type":"message_start","message":{"id":"b","model":"model","usage":{"input_tokens":1,"output_tokens":2}}}`))
	b(shim.SSEEvent(t, "message_stop", `{"type":"message_stop"}`))
	a(shim.SSEEvent(t, "message_stop", `{"type":"message_stop"}`))
	if want := []string{"one:buffered:m", "three:sse:b", "two:sse:a"}; !slices.Equal(got, want) {
		t.Fatalf("observations = %v, want %v", got, want)
	}
}

func TestResponsesHTTPAndWebSocketUseIndependentFactories(t *testing.T) {
	row := shim.Registration{Name: "probe", Enabled: true}
	row.ResponsesWS = func(context.Context) responses.WSHooks {
		return responses.WSHooks{RewriteCreationModel: func(model string) (string, bool) { return "ws", model == "a" }}
	}
	row.ResponsesHTTP = func(context.Context) responses.HTTPHooks {
		return responses.HTTPHooks{RewriteRequestModel: func(model string) (string, bool) { return "typed", model == "a" }}
	}
	registry := shim.Registry{row}
	ctx := t.Context()
	http := registry.BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx)
	if got := http.RunRequest([]byte(`{"model":"a"}`)); string(got) != `{"model":"typed"}` {
		t.Fatalf("HTTP: got %s", got)
	}
	client := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx).WSClientAdapter(ctx, nil)
	got := client.RewriteCreationModel(shim.MessageText, []byte(`{"type":"response.create","model":"a"}`))
	if string(got) != `{"type":"response.create","model":"ws"}` {
		t.Fatalf("WebSocket: got %s", got)
	}
}
