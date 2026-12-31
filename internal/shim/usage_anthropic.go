package shim

import (
	"context"

	"github.com/ningw42/copilotd/internal/protocol/messages"
	"github.com/ningw42/copilotd/internal/shim/internal/wire"
	"github.com/ningw42/copilotd/internal/sse"
	"github.com/ningw42/copilotd/internal/usage"
)

type anthropicUsageMeter struct {
	turnRecorder
	stream wire.MessageStream
}

var (
	_ BufferedTransformer = (*anthropicUsageMeter)(nil)
	_ EventTransformer    = (*anthropicUsageMeter)(nil)
)

func newAnthropicUsageMeter(ctx context.Context, sink usage.Sink) *anthropicUsageMeter {
	return &anthropicUsageMeter{turnRecorder: newTurnRecorder(ctx, sink)}
}

// The legacy transport hooks remain until the Messages binding migrates.
func (m *anthropicUsageMeter) TransformBuffered(_ context.Context, body *Body) error {
	if c, ok := wire.BufferedMessage(body.Bytes); ok {
		m.observe(c)
	}
	return nil
}

func (m *anthropicUsageMeter) TransformEvent(_ context.Context, frame sse.Frame) []sse.Frame {
	m.stream.Observe(frame, m.observe)
	return []sse.Frame{frame}
}

func (m *anthropicUsageMeter) observe(c messages.Completion) {
	m.record(usage.Turn{ResponseID: c.ResponseID, Model: c.Model, Transport: c.Transport, Usage: c.Usage})
}
