package shim

import (
	"context"

	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/requestsummary"
	"github.com/ningw42/copilotd/internal/shim/internal/binding"
	"github.com/ningw42/copilotd/internal/usage"
)

// Registration is one named feature, with a distinct factory slot per binding.
type Registration = binding.Registration

// Registry is the canonical onion order, before projection onto an Endpoint.
type Registry []Registration

// CanonicalRegistry returns the single ordered list. The composition root
// enables rows from configuration. The validated rules are read-only.
func CanonicalRegistry(sink usage.Sink, rules map[string]string) Registry {
	return Registry{
		{Name: "nop"},
		modelOverrideRegistration(rules),
		usageMeterRegistration(sink),
	}
}

// Plan is an immutable selection of factories for one mounted handler.
type Plan struct{ factories []namedFactory }

type namedFactory struct {
	name  string
	build binding.Factory[hooks]
}

func adapt[H any](factory binding.Factory[H], adapter func(H) hooks) binding.Factory[hooks] {
	if factory == nil {
		return nil
	}
	return func(ctx context.Context) hooks { return adapter(factory(ctx)) }
}

func (r Registry) project(selectFactory func(Registration) binding.Factory[hooks]) Plan {
	var plan Plan
	for _, row := range r {
		if !row.Enabled {
			continue
		}
		if build := selectFactory(row); build != nil {
			plan.factories = append(plan.factories, namedFactory{row.Name, build})
		}
	}
	return plan
}

// BindHTTP selects only the factories for this concrete HTTP Endpoint.
func (r Registry) BindHTTP(ep endpoint.HTTPForward) Plan {
	return r.project(func(row Registration) binding.Factory[hooks] {
		var build binding.Factory[hooks]
		switch ep {
		case endpoint.AnthropicMessages():
			build = adapt(row.Messages, messagesHooks)
		case endpoint.AnthropicCountTokens():
			build = adapt(row.CountTokens, countTokensHooks)
		case endpoint.OpenAIResponsesHTTP():
			build = adapt(row.ResponsesHTTP, responsesHTTPHooks)
		case endpoint.OpenAIChatCompletions():
			build = adapt(row.ChatCompletions, chatCompletionsHooks)
		case endpoint.GoogleInteractions():
			build = adapt(row.Interactions, interactionsHooks)
		}
		if build == nil {
			build = adapt(binding.LegacyHTTP(row, ep), bridgeHTTP)
		}
		return build
	})
}

// BindWS selects session factories independently of the Responses HTTP Route.
func (r Registry) BindWS(ep endpoint.WSForward) Plan {
	if ep != endpoint.OpenAIResponsesWS() {
		return Plan{}
	}
	return r.project(func(row Registration) binding.Factory[hooks] {
		if row.ResponsesWS != nil {
			return adapt(row.ResponsesWS, responsesWSHooks)
		}
		return adapt(binding.LegacyWS(row), bridgeWS)
	})
}

// NewChain marks the overrun count applicable even for an empty Plan.
func (p Plan) NewChain(ctx context.Context) *Chain {
	c := &Chain{overruns: requestsummary.NewHookOverrunRecorder(ctx)}
	for _, f := range p.factories {
		c.instances = append(c.instances, namedInstance{f.name, f.build(ctx)})
	}
	return c
}
