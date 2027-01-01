package shim

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/sse"
)

var benchmarkPayload []byte

func BenchmarkHookMonitoring(b *testing.B) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	registry := Registry{
		sseProbe("benchmark", func() {}),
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
			frame := sse.NewFrame("response.output_text.delta", []byte("event: response.output_text.delta\ndata: {}\n\n"))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				adapter(frame)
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
