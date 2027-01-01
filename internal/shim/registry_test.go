package shim_test

import (
	"testing"

	"github.com/ningw42/copilotd/internal/config"
	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/shim"
	"github.com/ningw42/copilotd/internal/shimregistry"
	"github.com/ningw42/copilotd/internal/usage"
)

var inferenceHTTPEndpoints = []endpoint.HTTPForward{
	endpoint.AnthropicMessages(), endpoint.AnthropicCountTokens(), endpoint.OpenAIResponsesHTTP(),
	endpoint.OpenAIChatCompletions(), endpoint.GoogleInteractions(),
}

func allShimsEnabled(rules map[string]string, sink usage.Sink) shim.Registry {
	return shimregistry.Canonical(config.ServeConfig{
		ShimNopEnabled: true, ShimModelOverrideEnabled: true, ShimUsageMeterEnabled: true,
		ModelOverrides: rules,
	}, sink)
}

func TestCanonicalRegistrationDefaults(t *testing.T) {
	registry := shimregistry.Canonical(config.ServeConfig{}, &memoryUsageSink{})
	if len(registry) != 3 {
		t.Fatalf("got %d registrations, want 3", len(registry))
	}
	for i, name := range []string{"nop", "model-override", "usage-meter"} {
		if row := registry[i]; row.Name != name || row.Enabled {
			t.Fatalf("registration %d = %+v, want disabled %s", i, row, name)
		}
	}
}

// Check the enabled bindings, including absent factories. An empty hook
// result still participates in construction; nop must not even do that.
func TestCanonicalRegistrationMatrix(t *testing.T) {
	registry := allShimsEnabled(nil, &memoryUsageSink{})
	assertNoFactories(t, registry[0])
	ctx := t.Context()
	override, meter := registry[1], registry[2]
	if override.Messages == nil || override.CountTokens == nil || override.ResponsesHTTP == nil ||
		override.ResponsesWS == nil || override.ChatCompletions == nil || override.Interactions == nil {
		t.Fatal("Model override must bind all six Endpoints")
	}
	msg, http, ws := override.Messages(ctx), override.ResponsesHTTP(ctx), override.ResponsesWS(ctx)
	if msg.RewriteRequestModel == nil || http.RewriteRequestModel == nil || ws.RewriteCreationModel == nil ||
		override.CountTokens(ctx).RewriteRequestModel == nil || override.ChatCompletions(ctx).RewriteRequestModel == nil ||
		override.Interactions(ctx).RewriteRequestModel == nil {
		t.Error("Model override must participate even with empty rules")
	}
	if msg.ObserveRequestedModel != nil || msg.ObserveCompletion != nil || http.ObserveRequestedModel != nil ||
		http.ObserveCompletion != nil || ws.ObserveCompletion != nil {
		t.Error("Model override must not install observers")
	}
	if meter.Messages == nil || meter.ResponsesHTTP == nil || meter.ResponsesWS == nil ||
		meter.CountTokens != nil || meter.ChatCompletions != nil || meter.Interactions != nil {
		t.Fatal("Usage meter must bind only Messages and both Responses Endpoints")
	}
	msg, http, ws = meter.Messages(ctx), meter.ResponsesHTTP(ctx), meter.ResponsesWS(ctx)
	if msg.RewriteRequestModel != nil || http.RewriteRequestModel != nil || ws.RewriteCreationModel != nil ||
		msg.ObserveRequestedModel == nil || msg.ObserveCompletion == nil || http.ObserveRequestedModel == nil ||
		http.ObserveCompletion == nil || ws.ObserveCompletion == nil {
		t.Error("Usage meter must observe HTTP Requested models and completed usage only")
	}
}

func assertNoFactories(t *testing.T, r shim.Registration) {
	t.Helper()
	if r.Messages != nil || r.CountTokens != nil || r.ResponsesHTTP != nil || r.ResponsesWS != nil ||
		r.ChatCompletions != nil || r.Interactions != nil {
		t.Errorf("%s unexpectedly installs a factory", r.Name)
	}
}

func enabledUsageMeterRegistry(sink usage.Sink) shim.Registry {
	return shimregistry.Canonical(config.ServeConfig{ShimUsageMeterEnabled: true}, sink)
}

func TestCanonicalObserverParticipation(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name string
		sink usage.Sink
	}{
		{"no sink", nil},
		{"with sink", &memoryUsageSink{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := shimregistry.Canonical(config.ServeConfig{ShimNopEnabled: true, ShimUsageMeterEnabled: true}, tc.sink)
			assertNoFactories(t, registry[0])
			if tc.sink == nil {
				assertNoFactories(t, registry[2])
			}
			for _, ep := range inferenceHTTPEndpoints {
				chain := registry.BindHTTP(ep).NewChain(ctx)
				want := tc.sink != nil && (ep == endpoint.AnthropicMessages() || ep == endpoint.OpenAIResponsesHTTP())
				if chain.HasBufferedObserver() != want || (chain.StreamAdapter(ctx, nil) != nil) != want || chain.WSServerAdapter(ctx, nil) != nil || chain.WSClientAdapter(ctx, nil) != nil {
					t.Errorf("%s: want buffered and SSE only = %v", ep.Upstream(), want)
				}
			}
			chain := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx)
			if chain.HasBufferedObserver() || chain.StreamAdapter(ctx, nil) != nil || chain.WSClientAdapter(ctx, nil) != nil || (chain.WSServerAdapter(ctx, nil) != nil) != (tc.sink != nil) {
				t.Errorf("WebSocket: want server hook only = %v", tc.sink != nil)
			}
		})
	}
}

func TestCanonicalShimsPreserveResponsesItemIDsAndMeterNativeUsage(t *testing.T) {
	// One output index, deliberately different IDs at each point in its lifecycle.
	events := []struct {
		name    string
		payload string
	}{
		{"response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"id":"item-first"}}`},
		{"response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"item_id":"item-delta","delta":"hello"}`},
		{"response.completed", `{"type":"response.completed","response":{"id":"response-upstream","model":"model-upstream","status":"completed","output":[{"id":"item-final","content":[ 1, 2 ]}],"usage":{"input_tokens":13,"output_tokens":21}}}`},
	}
	for _, transport := range []usage.Transport{usage.TransportSSE, usage.TransportWebSocket} {
		t.Run(string(transport), func(t *testing.T) {
			ctx := t.Context()
			var turns []usage.Turn
			sink := recordFunc(func(turn usage.Turn) { turns = append(turns, turn) })
			registry := allShimsEnabled(nil, sink)
			switch transport {
			case usage.TransportSSE:
				stream := registry.BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx).StreamAdapter(ctx, nil)
				for _, event := range events {
					stream(shim.SSEEvent(t, event.name, event.payload))
				}
			case usage.TransportWebSocket:
				server := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx).WSServerAdapter(ctx, nil)
				for _, event := range events {
					observeWSMessage(t, server, []byte(event.payload))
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
