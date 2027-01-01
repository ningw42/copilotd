package shim

import (
	"context"

	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/protocol/chatcompletions"
	"github.com/ningw42/copilotd/internal/protocol/counttokens"
	"github.com/ningw42/copilotd/internal/protocol/interactions"
	"github.com/ningw42/copilotd/internal/protocol/messages"
	"github.com/ningw42/copilotd/internal/protocol/responses"
	"github.com/ningw42/copilotd/internal/requestsummary"
)

type factory[H any] = func(context.Context) H

// Registration is one feature in onion order. Each non-nil factory builds
// one instance at request or established session time, never at mount.
type Registration struct {
	Name            string
	Enabled         bool
	Messages        factory[messages.Hooks]
	CountTokens     factory[counttokens.Hooks]
	ResponsesHTTP   factory[responses.HTTPHooks]
	ResponsesWS     factory[responses.WSHooks]
	ChatCompletions factory[chatcompletions.Hooks]
	Interactions    factory[interactions.Hooks]
}

// Registry is the canonical onion order, before projection onto an Endpoint.
type Registry []Registration

// EnabledNames returns a fresh, non-nil list in registry order, including
// enabled registrations without any Endpoint bindings.
func (r Registry) EnabledNames() []string {
	names := make([]string, 0, len(r))
	for _, row := range r {
		if row.Enabled {
			names = append(names, row.Name)
		}
	}
	return names
}

// Plan is an immutable selection of factories for one mounted handler.
type Plan struct{ factories []namedFactory }

type namedFactory struct {
	name  string
	build factory[hooks]
}

func adapt[H any](build factory[H], adapter func(H) hooks) factory[hooks] {
	if build == nil {
		return nil
	}
	return func(ctx context.Context) hooks { return adapter(build(ctx)) }
}

func (r Registry) project(selectFactory func(Registration) factory[hooks]) Plan {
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
	return r.project(func(row Registration) factory[hooks] {
		switch ep {
		case endpoint.AnthropicMessages():
			return adapt(row.Messages, messagesHooks)
		case endpoint.AnthropicCountTokens():
			return adapt(row.CountTokens, countTokensHooks)
		case endpoint.OpenAIResponsesHTTP():
			return adapt(row.ResponsesHTTP, responsesHTTPHooks)
		case endpoint.OpenAIChatCompletions():
			return adapt(row.ChatCompletions, chatCompletionsHooks)
		case endpoint.GoogleInteractions():
			return adapt(row.Interactions, interactionsHooks)
		}
		return nil
	})
}

// BindWS selects session factories independently of the Responses HTTP Route.
func (r Registry) BindWS(ep endpoint.WSForward) Plan {
	if ep != endpoint.OpenAIResponsesWS() {
		return Plan{}
	}
	return r.project(func(row Registration) factory[hooks] {
		return adapt(row.ResponsesWS, func(h responses.WSHooks) hooks { return hooks{ws: h} })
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
