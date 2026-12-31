package shim

import (
	"context"

	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/shim/internal/binding"
	"github.com/ningw42/copilotd/internal/shim/internal/wire"
)

// Keep the legacy request and client Message hooks until #327. Both paths
// share the read-only rule map; the wire reader is shared with attribution.
func modelOverrideRegistration(rules map[string]string) Registration {
	factory := func(scan wire.ModelScan) binding.Factory[any] {
		return func(context.Context) any { return &modelOverride{rules: rules, scan: scan} }
	}
	request := factory(wire.ScanRequestModel)
	return binding.Bridge(Registration{Name: "model-override"}, map[endpoint.HTTPForward]binding.Factory[any]{
		endpoint.AnthropicMessages():     request,
		endpoint.AnthropicCountTokens():  request,
		endpoint.OpenAIResponsesHTTP():   request,
		endpoint.OpenAIChatCompletions(): request,
		endpoint.GoogleInteractions():    factory(wire.ScanInteractionModel),
	}, factory(wire.ScanCreationModel))
}

type modelOverride struct {
	rules map[string]string
	scan  wire.ModelScan
}

func (o *modelOverride) TransformRequest(_ context.Context, request *Request) error {
	request.Body = o.rewrite(request.Body)
	return nil
}

func (o *modelOverride) TransformClientMessage(_ context.Context, message *Message) bool {
	if message.Kind == MessageText {
		message.Data = o.rewrite(message.Data)
	}
	return true
}

func (o *modelOverride) rewrite(payload []byte) []byte {
	if len(o.rules) == 0 {
		return payload
	}
	return wire.Rewrite(payload, o.scan, func(model string) (string, bool) {
		target, mapped := o.rules[model]
		return target, mapped
	})
}
