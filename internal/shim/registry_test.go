package shim_test

import (
	"testing"

	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/shim"
	"github.com/ningw42/copilotd/internal/shimregistry"
	"github.com/ningw42/copilotd/internal/sse"
	"github.com/ningw42/copilotd/internal/usage"
)

func TestCanonicalRegistryNamesAreNonEmptyAndUnique(t *testing.T) {
	seen := make(map[string]struct{})
	for i, registration := range shimregistry.Canonical(nil, nil) {
		if registration.Name == "" {
			t.Errorf("shimregistry.Canonical()[%d] has an empty name", i)
		}
		if _, duplicate := seen[registration.Name]; duplicate {
			t.Errorf("shimregistry.Canonical()[%d] repeats name %q", i, registration.Name)
		}
		seen[registration.Name] = struct{}{}
	}
}

func TestCanonicalRegistryShipsDisabledNop(t *testing.T) {
	registry := shimregistry.Canonical(nil, nil)
	if len(registry) < 1 || registry[0].Name != "nop" || registry[0].Enabled {
		t.Fatalf("shimregistry.Canonical()[0] = %+v, want disabled nop first", registry)
	}
	registry[0].Enabled = true
	ctx := t.Context()
	for _, plan := range []shim.Plan{registry.BindHTTP(endpoint.AnthropicMessages()), registry.BindWS(endpoint.OpenAIResponsesWS())} {
		c := plan.NewChain(ctx)
		if c.HasBufferedTransformer() || c.StreamAdapter(ctx, nil) != nil || c.WSClientAdapter(ctx, nil) != nil || c.WSServerAdapter(ctx, nil) != nil {
			t.Fatal("nop installed a transport hook")
		}
	}
}

func TestCanonicalRegistryKeepsUsageMeterExactLastWithOpenAIStreamingHooksActive(t *testing.T) {
	withoutSink := shimregistry.Canonical(nil, nil)
	if len(withoutSink) == 0 || withoutSink[len(withoutSink)-1].Name != "usage-meter" || withoutSink[len(withoutSink)-1].Enabled {
		t.Fatalf("shimregistry.Canonical(nil, nil) = %+v, want disabled usage-meter last", withoutSink)
	}
	sink := recordFunc(func(usage.Turn) {})
	withSink := shimregistry.Canonical(sink, nil)
	registration := withSink[len(withSink)-1]
	if registration.Name != "usage-meter" || registration.Enabled {
		t.Fatalf("usage registration = %+v", registration)
	}
	ctx := t.Context()
	for hasSink, registry := range map[bool]shim.Registry{false: withoutSink, true: withSink} {
		registry[len(registry)-1].Enabled = true
		for _, ep := range []endpoint.HTTPForward{endpoint.AnthropicMessages(), endpoint.OpenAIResponsesHTTP(), endpoint.AnthropicCountTokens(), endpoint.OpenAIChatCompletions(), endpoint.GoogleInteractions()} {
			chain := registry.BindHTTP(ep).NewChain(ctx)
			want := hasSink && (ep == endpoint.AnthropicMessages() || ep == endpoint.OpenAIResponsesHTTP())
			if chain.HasBufferedTransformer() != want || (chain.StreamAdapter(ctx, nil) != nil) != want || chain.WSServerAdapter(ctx, nil) != nil || chain.WSClientAdapter(ctx, nil) != nil {
				t.Errorf("%s: want buffered and SSE only = %v", ep.Upstream(), want)
			}
		}
		chain := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx)
		if chain.HasBufferedTransformer() || chain.StreamAdapter(ctx, nil) != nil || chain.WSClientAdapter(ctx, nil) != nil || (chain.WSServerAdapter(ctx, nil) != nil) != hasSink {
			t.Errorf("WebSocket: want server hook only = %v", hasSink)
		}
	}
}

func enabledUsageMeterRegistry(sink usage.Sink) shim.Registry {
	registry := shimregistry.Canonical(sink, nil)
	for i := range registry {
		registry[i].Enabled = registry[i].Name == "usage-meter"
	}
	return registry
}

func TestUsageMeterBindsMessagesOnlyThroughObserverSlot(t *testing.T) {
	registry := enabledUsageMeterRegistry(&memoryUsageSink{})
	registration := &registry[len(registry)-1]
	ctx := t.Context()
	if registration.Messages == nil {
		t.Fatal("Usage meter has no typed Messages factory")
	}
	hooks := registration.Messages(ctx)
	if hooks.RewriteRequestModel != nil || hooks.ObserveRequestedModel == nil || hooks.ObserveCompletion == nil {
		t.Error("Messages meter must observe only Requested model and completed usage")
	}

	registration.Messages = nil
	chain := registry.BindHTTP(endpoint.AnthropicMessages()).NewChain(ctx)
	if chain.HasBufferedTransformer() || chain.StreamAdapter(ctx, nil) != nil {
		t.Error("Messages observations still active without typed factory")
	}
}

func TestUsageMeterBindsResponsesOnlyThroughObserverSlots(t *testing.T) {
	registry := enabledUsageMeterRegistry(&memoryUsageSink{})
	registration := &registry[len(registry)-1]
	ctx := t.Context()
	if registration.ResponsesHTTP == nil {
		t.Fatal("Usage meter has no typed Responses HTTP factory")
	}
	http := registration.ResponsesHTTP(ctx)
	if http.RewriteRequestModel != nil || http.ObserveRequestedModel == nil || http.ObserveCompletion == nil {
		t.Error("Responses HTTP meter must observe only Requested model and completed usage")
	}
	if registration.ResponsesWS == nil {
		t.Fatal("Usage meter has no typed Responses WebSocket factory")
	}
	ws := registration.ResponsesWS(ctx)
	if ws.RewriteCreationModel != nil || ws.ObserveCompletion == nil {
		t.Error("Responses WebSocket meter must observe only completed usage")
	}

	// Removing the two slots must not uncover a second, legacy meter.
	registration.ResponsesHTTP = nil
	registration.ResponsesWS = nil
	request := registry.BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx)
	session := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx)
	if request.HasBufferedTransformer() || request.StreamAdapter(ctx, nil) != nil || session.WSServerAdapter(ctx, nil) != nil {
		t.Error("Responses observations still active without typed factories")
	}
}

func TestCanonicalShimsPreserveResponsesItemIDsAndMeterNativeUsage(t *testing.T) {
	// One output index, deliberately different IDs at each point in its lifecycle.
	events := []struct {
		name    string
		kind    shim.MessageKind
		payload string
	}{
		{"response.output_item.added", shim.MessageText, `{"type":"response.output_item.added","output_index":0,"item":{"id":"item-first"}}`},
		{"response.output_text.delta", shim.MessageText, `{"type":"response.output_text.delta","output_index":0,"item_id":"item-delta","delta":"hello"}`},
		{"response.completed", shim.MessageBinary, `{"type":"response.completed","response":{"id":"response-upstream","model":"model-upstream","status":"completed","output":[{"id":"item-final","content":[ 1, 2 ]}],"usage":{"input_tokens":13,"output_tokens":21}}}`},
	}
	for _, transport := range []usage.Transport{usage.TransportSSE, usage.TransportWebSocket} {
		t.Run(string(transport), func(t *testing.T) {
			ctx := t.Context()
			var turns []usage.Turn
			sink := recordFunc(func(turn usage.Turn) { turns = append(turns, turn) })
			registry := shimregistry.Canonical(sink, nil)
			for i := range registry {
				registry[i].Enabled = true
			}
			switch transport {
			case usage.TransportSSE:
				stream := registry.BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx).StreamAdapter(ctx, nil)
				for _, event := range events {
					raw := "event: " + event.name + "\ndata: " + event.payload + "\n\n"
					got := stream.Transform(ctx, sse.Frame{Type: event.name, Raw: []byte(raw)})
					if len(got) != 1 || got[0].Type != event.name || string(got[0].Raw) != raw {
						t.Fatalf("%s: got %q, want one verbatim frame %q", event.name, got, raw)
					}
				}
			case usage.TransportWebSocket:
				server := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx).WSServerAdapter(ctx, nil)
				for _, event := range events {
					msg := &shim.Message{Kind: event.kind, Data: []byte(event.payload)}
					if emit := server(ctx, msg); !emit || msg.Kind != event.kind || string(msg.Data) != event.payload {
						t.Fatalf("%s: emit=%t kind=%v data=%q, want %v %q", event.name, emit, msg.Kind, msg.Data, event.kind, event.payload)
					}
				}
			}

			if len(turns) != 1 {
				t.Fatalf("recorded Turns = %+v, want one completion", turns)
			}
			turn := turns[0]
			native := turn.Usage.(usage.OpenAIUsage)
			if turn.ResponseID != "response-upstream" || turn.Model != "model-upstream" ||
				turn.Transport != transport || native.InputTokens != 13 || native.OutputTokens != 21 {
				t.Errorf("upstream-basis Turn = %+v usage=%+v", turn, native)
			}
		})
	}
}
