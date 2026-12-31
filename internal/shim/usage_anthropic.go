package shim

import (
	"context"

	"github.com/ningw42/copilotd/internal/protocol/messages"
	"github.com/ningw42/copilotd/internal/shim/internal/wire"
	"github.com/ningw42/copilotd/internal/sse"
)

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
