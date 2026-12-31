package shim

import (
	"context"

	"github.com/ningw42/copilotd/internal/protocol/chatcompletions"
	"github.com/ningw42/copilotd/internal/protocol/counttokens"
	"github.com/ningw42/copilotd/internal/protocol/interactions"
	"github.com/ningw42/copilotd/internal/protocol/messages"
	"github.com/ningw42/copilotd/internal/protocol/responses"
	"github.com/ningw42/copilotd/internal/shim/internal/wire"
	"github.com/ningw42/copilotd/internal/sse"
	"github.com/ningw42/copilotd/internal/usage"
)

// Decode separately for each typed or bridged observer of the final body.
func requestedModelObserver(observe func(*string)) func([]byte) {
	return func(body []byte) { observe(wire.RequestedModel(body)) }
}

type modelRewrite func([]byte, func(string) (string, bool)) []byte

func requestHooks(rewrite modelRewrite, lookup func(string) (string, bool), observe func(*string)) hooks {
	var step hooks
	if lookup != nil {
		step.request = func(_ context.Context, r *Request) error {
			r.Body = rewrite(r.Body, lookup)
			return nil
		}
	}
	if observe != nil {
		step.observeRequest = requestedModelObserver(observe)
	}
	return step
}

func countTokensHooks(h counttokens.Hooks) hooks {
	return requestHooks(wire.RewriteRequestModel, h.RewriteRequestModel, nil)
}

func chatCompletionsHooks(h chatcompletions.Hooks) hooks {
	return requestHooks(wire.RewriteRequestModel, h.RewriteRequestModel, nil)
}

func interactionsHooks(h interactions.Hooks) hooks {
	return requestHooks(wire.RewriteInteractionModel, h.RewriteRequestModel, nil)
}

func responsesWSHooks(h responses.WSHooks) hooks {
	var step hooks
	if h.RewriteCreationModel != nil {
		step.client = func(_ context.Context, m *Message) bool {
			if m.Kind == MessageText {
				m.Data = wire.RewriteCreationModel(m.Data, h.RewriteCreationModel)
			}
			return true
		}
	}
	if h.ObserveCompletion != nil {
		step.server = func(_ context.Context, m *Message) bool {
			if c, ok := wire.ResponseEvent(m.Data, usage.TransportWebSocket); ok {
				h.ObserveCompletion(c)
			}
			return true
		}
	}
	return step
}

func bufferedObserver[C any](decode func([]byte) (C, bool), observe func(C)) func(context.Context, *Body) error {
	return func(_ context.Context, body *Body) error {
		if c, ok := decode(body.Bytes); ok {
			observe(c)
		}
		return nil
	}
}

func responsesHTTPHooks(h responses.HTTPHooks) hooks {
	step := requestHooks(wire.RewriteRequestModel, h.RewriteRequestModel, h.ObserveRequestedModel)
	if h.ObserveCompletion != nil {
		step.buffered = bufferedObserver(wire.BufferedResponse, h.ObserveCompletion)
		step.event = func(_ context.Context, f sse.Frame) []sse.Frame {
			if c, ok := wire.ResponseFrame(f); ok {
				h.ObserveCompletion(c)
			}
			return []sse.Frame{f}
		}
	}
	return step
}

func messagesHooks(h messages.Hooks) hooks {
	step := requestHooks(wire.RewriteRequestModel, h.RewriteRequestModel, h.ObserveRequestedModel)
	if h.ObserveCompletion != nil {
		step.buffered = bufferedObserver(wire.BufferedMessage, h.ObserveCompletion)
		var stream wire.MessageStream
		step.event = func(_ context.Context, f sse.Frame) []sse.Frame {
			stream.Observe(f, h.ObserveCompletion)
			return []sse.Frame{f}
		}
	}
	return step
}
