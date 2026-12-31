package shim

import (
	"context"
	"time"

	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/logging"
	"github.com/ningw42/copilotd/internal/shim/internal/binding"
	"github.com/ningw42/copilotd/internal/usage"
)

// UsageMeterRegistration binds the existing meter for registry assembly.
// The legacy factories remain private until the meter migrations in #323.
func UsageMeterRegistration(sink usage.Sink) Registration {
	row := Registration{Name: "usage-meter"}
	if sink == nil {
		return row
	}
	openAI := func(ctx context.Context) any { return newOpenAIUsageMeter(ctx, sink) }
	return binding.Bridge(row, map[endpoint.HTTPForward]binding.Factory[any]{
		endpoint.AnthropicMessages():   func(ctx context.Context) any { return newAnthropicUsageMeter(ctx, sink) },
		endpoint.OpenAIResponsesHTTP(): openAI,
	}, openAI)
}

// turnRecorder owns the immutable metadata shared by the two native Usage
// meter parsers. Surface-specific validation and accumulation remain with the
// parser; only the common Turn submission envelope is composed here.
type turnRecorder struct {
	sink           usage.Sink
	requestID      string
	requestedModel *string
	turnIndex      int
}

func newTurnRecorder(ctx context.Context, sink usage.Sink) turnRecorder {
	requestID, _ := logging.RequestIDFrom(ctx)
	return turnRecorder{sink: sink, requestID: requestID}
}

func (r *turnRecorder) observeRequestedModel(model *string) {
	r.requestedModel = model
}

func (r *turnRecorder) record(turn usage.Turn) {
	requestedModel := r.requestedModel
	// WebSocket forwarding does not invoke the HTTP request hook. Keep this
	// boundary defensive: even if an internal caller populated request metadata,
	// self-contained WebSocket Turns remain unattributed.
	if turn.Transport == usage.TransportWebSocket {
		requestedModel = nil
	}
	turn.At = time.Now()
	turn.RequestID = r.requestID
	turn.RequestedModel = requestedModel
	turn.TurnIndex = r.turnIndex
	r.turnIndex++
	r.sink.Record(turn)
}
