package shim_test

import (
	"context"
	"slices"
	"testing"

	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/protocol/responses"
	"github.com/ningw42/copilotd/internal/shim"
)

func TestWebSocketAdaptersAreNilWithoutDirectionalParticipants(t *testing.T) {
	ctx := t.Context()
	chain := (shim.Registry{{Name: "empty", Enabled: true, ResponsesWS: func(context.Context) responses.WSHooks {
		return responses.WSHooks{}
	}}}).BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx)
	if chain.WSClientAdapter(ctx, nil) != nil || chain.WSServerAdapter(ctx, nil) != nil {
		t.Fatal("empty session hooks installed a WebSocket adapter")
	}
}

func TestWebSocketAdaptersShareOneInstanceInOppositeOrders(t *testing.T) {
	var seen []string
	var registry shim.Registry
	for _, name := range []string{"outer", "inner"} {
		registry = append(registry, shim.Registration{Name: name, Enabled: true, ResponsesWS: func(context.Context) responses.WSHooks {
			var creation string
			return responses.WSHooks{
				RewriteCreationModel: func(model string) (string, bool) {
					creation = model
					return model + "-" + name, true
				},
				ObserveCompletion: func(c responses.Completion) {
					seen = append(seen, name+":"+creation+":"+c.Model)
				},
			}
		}})
	}
	ctx := t.Context()
	chain := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx)
	client, server := chain.WSClientAdapter(ctx, nil), chain.WSServerAdapter(ctx, nil)
	const creation = `{"type":"response.create","model":"seed"}`
	if got := client.RewriteCreationModel(shim.MessageText, []byte(creation)); string(got) != `{"type":"response.create","model":"seed-outer-inner"}` {
		t.Fatalf("creation = %s", got)
	}
	const event = `{"type":"response.completed","response":{"id":"r","status":"completed","model":"reported","usage":{"input_tokens":1,"output_tokens":2}}}`
	payload := []byte(event)
	server.Observe(payload)
	if want := []string{"inner:seed-outer:reported", "outer:seed:reported"}; !slices.Equal(seen, want) || string(payload) != event {
		t.Fatalf("observations = %v, want %v and unchanged Message; got %s", seen, want, payload)
	}
}
