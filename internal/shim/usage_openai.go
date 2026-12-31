package shim

import (
	"context"

	"github.com/ningw42/copilotd/internal/protocol/responses"
	"github.com/ningw42/copilotd/internal/shim/internal/wire"
	"github.com/ningw42/copilotd/internal/sse"
	"github.com/ningw42/copilotd/internal/usage"
)

type openAIUsageMeter struct {
	turnRecorder
}

var (
	_ BufferedTransformer      = (*openAIUsageMeter)(nil)
	_ EventTransformer         = (*openAIUsageMeter)(nil)
	_ ServerMessageTransformer = (*openAIUsageMeter)(nil)
)

func newOpenAIUsageMeter(ctx context.Context, sink usage.Sink) *openAIUsageMeter {
	return &openAIUsageMeter{turnRecorder: newTurnRecorder(ctx, sink)}
}

// The legacy transport hooks remain until the Responses binding migrates.
func (m *openAIUsageMeter) TransformBuffered(_ context.Context, body *Body) error {
	m.observe(wire.BufferedResponse(body.Bytes))
	return nil
}

func (m *openAIUsageMeter) TransformEvent(_ context.Context, f sse.Frame) []sse.Frame {
	m.observe(wire.ResponseFrame(f))
	return []sse.Frame{f}
}

func (m *openAIUsageMeter) TransformServerMessage(_ context.Context, message *Message) bool {
	m.observe(wire.ResponseEvent(message.Data, usage.TransportWebSocket))
	return true
}

func (m *openAIUsageMeter) observe(c responses.Completion, ok bool) {
	if ok {
		m.record(usage.Turn{ResponseID: c.ResponseID, Model: c.Model, Transport: c.Transport, OpenAIServiceTier: c.ServiceTier, Usage: c.Usage})
	}
}
