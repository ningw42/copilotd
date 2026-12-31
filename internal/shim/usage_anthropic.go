package shim

import (
	"context"

	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/protocol/messages"
	"github.com/ningw42/copilotd/internal/shim/internal/binding"
	"github.com/ningw42/copilotd/internal/shim/internal/wire"
	"github.com/ningw42/copilotd/internal/sse"
)

// WithLegacyMessagesMeter keeps the raw Messages bridge private until #325.
// Registry assembly supplies only the meter's typed factory.
func WithLegacyMessagesMeter(row Registration, factory func(context.Context) messages.Hooks) Registration {
	return binding.Bridge(row, map[endpoint.HTTPForward]binding.Factory[any]{
		endpoint.AnthropicMessages(): func(ctx context.Context) any {
			return &legacyMessagesMeter{hooks: factory(ctx)}
		},
	}, nil)
}

// legacyMessagesMeter adapts the shared recorder to the old Messages hooks.
type legacyMessagesMeter struct {
	hooks  messages.Hooks
	stream wire.MessageStream
}

var (
	_ BufferedTransformer = (*legacyMessagesMeter)(nil)
	_ EventTransformer    = (*legacyMessagesMeter)(nil)
)

func (m *legacyMessagesMeter) observeRequestedModel(model *string) {
	m.hooks.ObserveRequestedModel(model)
}

func (m *legacyMessagesMeter) TransformBuffered(_ context.Context, body *Body) error {
	if c, ok := wire.BufferedMessage(body.Bytes); ok {
		m.hooks.ObserveCompletion(c)
	}
	return nil
}

func (m *legacyMessagesMeter) TransformEvent(_ context.Context, frame sse.Frame) []sse.Frame {
	m.stream.Observe(frame, m.hooks.ObserveCompletion)
	return []sse.Frame{frame}
}
