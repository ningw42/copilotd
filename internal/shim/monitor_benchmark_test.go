package shim

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/shim/shimtest"
	"github.com/ningw42/copilotd/internal/sse"
)

type benchmarkPostCommitHooks struct{}

func (benchmarkPostCommitHooks) TransformEvent(_ context.Context, frame sse.Frame) []sse.Frame {
	return []sse.Frame{frame}
}

func (benchmarkPostCommitHooks) Finalize(context.Context) []sse.Frame { return nil }

var (
	benchmarkFrames  []sse.Frame
	benchmarkPayload []byte
)

func BenchmarkHookMonitoring(b *testing.B) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	newProbe := func(context.Context) any { return benchmarkPostCommitHooks{} }
	registry := Registry{
		shimtest.HTTP("benchmark", newProbe, endpoint.OpenAIResponsesHTTP()),
		wsProbe("ws-benchmark", func(string) {}),
	}

	for _, monitoring := range []struct {
		name      string
		threshold time.Duration
	}{
		{name: "unmonitored", threshold: 0},
		{name: "enabled", threshold: time.Hour},
	} {
		b.Run("sse_event_transform/"+monitoring.name, func(b *testing.B) {
			chain := registry.BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx)
			adapter := chain.StreamAdapter(ctx, NewMonitor(logger, monitoring.threshold))
			frame := sse.Frame{Type: "response.output_text.delta", Raw: []byte("event: response.output_text.delta\ndata: {}\n\n")}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				benchmarkFrames = adapter.Transform(ctx, frame)
			}
		})

		b.Run("websocket_client_message/"+monitoring.name, func(b *testing.B) {
			chain := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx)
			adapter := chain.WSClientAdapter(ctx, NewMonitor(logger, monitoring.threshold))
			message := []byte(wsCreation)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				benchmarkPayload = adapter.RewriteCreationModel(MessageText, message)
			}
		})

		b.Run("websocket_server_message/"+monitoring.name, func(b *testing.B) {
			chain := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx)
			adapter := chain.WSServerAdapter(ctx, NewMonitor(logger, monitoring.threshold))
			message := []byte(responsesCompletion)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				adapter.Observe(message)
			}
		})
	}
}
