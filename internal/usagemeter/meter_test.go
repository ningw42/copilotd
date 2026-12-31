package usagemeter_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/logging"
	"github.com/ningw42/copilotd/internal/protocol/messages"
	"github.com/ningw42/copilotd/internal/protocol/responses"
	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usagemeter"
)

type recordingSink chan usage.Turn

func (s recordingSink) Record(turn usage.Turn) {
	select {
	case s <- turn:
	default:
		panic("unexpected extra Turn")
	}
}

func TestMeterKeepsAttributionAndOrdinalsLocalToEachInstance(t *testing.T) {
	sink := make(recordingSink, 5)
	meter := usagemeter.Meter{Sink: sink}
	first := meter.ResponsesHTTP(logging.WithRequestID(t.Context(), "first"))
	second := meter.ResponsesHTTP(logging.WithRequestID(t.Context(), "second"))
	ws := meter.ResponsesWS(logging.WithRequestID(t.Context(), "handshake"))
	msg := meter.Messages(logging.WithRequestID(t.Context(), "messages"))

	empty, requested, tier := "", "requested", "priority"
	first.ObserveRequestedModel(&empty)
	second.ObserveRequestedModel(nil)
	msg.ObserveRequestedModel(&requested)
	openAI := usage.OpenAIUsage{InputTokens: 1, OutputTokens: 2}
	anthropic := usage.AnthropicUsage{InputTokens: 3, OutputTokens: 4}
	event := responses.Completion{ResponseID: "w", Model: "server", Transport: usage.TransportWebSocket, Usage: openAI}
	before := time.Now()
	ws.ObserveCompletion(event)
	second.ObserveCompletion(responses.Completion{ResponseID: "s", Model: "reported", Transport: usage.TransportSSE, Usage: openAI})
	msg.ObserveCompletion(messages.Completion{ResponseID: "m", Model: "other", Transport: usage.TransportSSE, Usage: anthropic})
	first.ObserveCompletion(responses.Completion{ResponseID: "b", Model: "reported", Transport: usage.TransportBuffered, ServiceTier: &tier, Usage: openAI})
	ws.ObserveCompletion(event)
	after := time.Now()

	want := []usage.Turn{
		{RequestID: "handshake", ResponseID: "w", Model: "server", Transport: usage.TransportWebSocket, Usage: openAI},
		{RequestID: "second", ResponseID: "s", Model: "reported", Transport: usage.TransportSSE, Usage: openAI},
		{RequestID: "messages", ResponseID: "m", Model: "other", RequestedModel: new("requested"), Transport: usage.TransportSSE, Usage: anthropic},
		{RequestID: "first", ResponseID: "b", Model: "reported", RequestedModel: new(""), OpenAIServiceTier: new("priority"), Transport: usage.TransportBuffered, Usage: openAI},
		{RequestID: "handshake", ResponseID: "w", Model: "server", Transport: usage.TransportWebSocket, Usage: openAI, TurnIndex: 1},
	}
	if len(sink) != len(want) {
		t.Fatalf("recorded %d Turns, want %d", len(sink), len(want))
	}
	for i, expected := range want {
		got := <-sink
		if got.At.Before(before) || got.At.After(after) {
			t.Errorf("Turn %d observed at %v, want between %v and %v", i, got.At, before, after)
		}
		got.At = time.Time{}
		if !reflect.DeepEqual(got, expected) {
			t.Errorf("Turn %d = %+v, want %+v", i, got, expected)
		}
	}
}
