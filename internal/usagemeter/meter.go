// Package usagemeter submits native completion evidence to the usage sink.
package usagemeter

import (
	"context"
	"time"

	"github.com/ningw42/copilotd/internal/logging"
	"github.com/ningw42/copilotd/internal/protocol/messages"
	"github.com/ningw42/copilotd/internal/protocol/responses"
	"github.com/ningw42/copilotd/internal/usage"
)

// Meter shares a sink across bindings, never request or session state.
type Meter struct {
	Sink usage.Sink
}

func (m Meter) ResponsesHTTP(ctx context.Context) responses.HTTPHooks {
	r := newTurnRecorder(ctx, m.Sink)
	return responses.HTTPHooks{
		ObserveRequestedModel: r.observeRequestedModel,
		ObserveCompletion:     r.observeResponse,
	}
}

func (m Meter) ResponsesWS(ctx context.Context) responses.WSHooks {
	r := newTurnRecorder(ctx, m.Sink)
	return responses.WSHooks{ObserveCompletion: r.observeResponse}
}

func (m Meter) Messages(ctx context.Context) messages.Hooks {
	r := newTurnRecorder(ctx, m.Sink)
	return messages.Hooks{
		ObserveRequestedModel: r.observeRequestedModel,
		ObserveCompletion: func(c messages.Completion) {
			r.record(usage.Turn{ResponseID: c.ResponseID, Model: c.Model, Transport: c.Transport, Usage: c.Usage})
		},
	}
}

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

func (r *turnRecorder) observeResponse(c responses.Completion) {
	r.record(usage.Turn{
		ResponseID:        c.ResponseID,
		Model:             c.Model,
		Transport:         c.Transport,
		OpenAIServiceTier: c.ServiceTier,
		Usage:             c.Usage,
	})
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
