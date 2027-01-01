package shim

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/logging"
	"github.com/ningw42/copilotd/internal/protocol/messages"
	"github.com/ningw42/copilotd/internal/protocol/responses"
	"github.com/ningw42/copilotd/internal/requestsummary"
	"github.com/ningw42/copilotd/internal/sse"
)

type streamOutcomeObserverFunc func(string, sse.Outcome)

func (f streamOutcomeObserverFunc) ObserveStreamOutcome(surface string, outcome sse.Outcome) {
	f(surface, outcome)
}

func TestChainConstructionMarksHookOverrunCountApplicable(t *testing.T) {
	ctx, summary := requestsummary.Begin(context.Background(), streamOutcomeObserverFunc(func(string, sse.Outcome) {}))
	_ = (Registry(nil)).BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx)

	publication := summary.Finish(requestsummary.ResponseResult{})
	assertHookOverrunsAttr(t, publication, 0)
}

func responsesCompletionProbe(name string, invoke func()) Registration {
	return Registration{Name: name, Enabled: true, ResponsesHTTP: func(context.Context) responses.HTTPHooks {
		return responses.HTTPHooks{ObserveCompletion: func(responses.Completion) { invoke() }}
	}}
}

// ReadSSEFrame parses a wire fixture with the same classification as the pump.
func ReadSSEFrame(t testing.TB, raw string) sse.Frame {
	t.Helper()
	frame, err := sse.NewReader(strings.NewReader(raw), nil).Read()
	if err != nil {
		t.Fatalf("read SSE fixture: %v", err)
	}
	return frame
}

func SSEEvent(t testing.TB, kind, data string) sse.Frame {
	t.Helper()
	return ReadSSEFrame(t, "event: "+kind+"\ndata: "+data+"\n\n")
}

func completionFrame(t *testing.T) sse.Frame {
	t.Helper()
	return SSEEvent(t, "response.completed", responsesCompletion)
}

func TestStreamAdapterMonitorsCompletionObservation(t *testing.T) {
	clock := newFakeMonitorClock()
	logs := &hookLogRecorder{minimum: slog.LevelDebug}
	monitor := NewMonitor(slog.New(logs), time.Second, WithClock(clock))
	ctx, summary := requestsummary.Begin(context.Background(), streamOutcomeObserverFunc(func(string, sse.Outcome) {}))
	probe := responsesCompletionProbe("slow-event", func() { clock.Advance(time.Second) })
	chain := (Registry{probe}).BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx)
	observe := chain.StreamAdapter(ctx, monitor)

	observe(completionFrame(t))

	records := logs.snapshot()
	if len(records) != 2 || recordedHookState(records[0]) != hookStateInFlight || recordedHookState(records[1]) != hookStateReturned {
		t.Fatalf("event-transform records = %#v, want in_flight/returned pair", records)
	}
	for i, record := range records {
		if record.attrs[logging.ShimKey].String() != "slow-event" || record.attrs[logging.HookKey].String() != "event_transform" {
			t.Errorf("record %d identity = shim:%q hook:%q", i, record.attrs[logging.ShimKey].String(), record.attrs[logging.HookKey].String())
		}
	}
	publication := summary.Finish(requestsummary.ResponseResult{})
	assertHookOverrunsAttr(t, publication, 1)
}

func TestStreamAdapterContinuesMonitoringAfterRequestCancellation(t *testing.T) {
	clock := newFakeMonitorClock()
	logs := &hookLogRecorder{minimum: slog.LevelDebug}
	monitor := NewMonitor(slog.New(logs), time.Second, WithClock(clock))
	ctx, cancel := context.WithCancel(context.Background())
	ctx, summary := requestsummary.Begin(ctx, streamOutcomeObserverFunc(func(string, sse.Outcome) {}))
	entered := make(chan struct{})
	release := make(chan struct{})
	probe := responsesCompletionProbe("canceled-sse", func() {
		close(entered)
		<-release
	})
	chain := (Registry{probe}).BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx)
	observe := chain.StreamAdapter(ctx, monitor)
	frame := completionFrame(t)
	done := make(chan struct{})
	go func() {
		observe(frame)
		close(done)
	}()
	<-entered
	cancel()
	clock.Advance(time.Second)
	close(release)
	<-done

	records := logs.snapshot()
	if len(records) != 2 || recordedHookState(records[0]) != hookStateInFlight || recordedHookState(records[1]) != hookStateReturned {
		t.Fatalf("canceled SSE records = %#v, want crossing/ending pair", records)
	}
	assertHookOverrunsAttr(t, summary.Finish(requestsummary.ResponseResult{}), 1)
}

func TestStreamAdapterMonitoredPanicKeepsValueAndAttribution(t *testing.T) {
	clock := newFakeMonitorClock()
	logs := &hookLogRecorder{minimum: slog.LevelDebug}
	monitor := NewMonitor(slog.New(logs), time.Second, WithClock(clock))
	ctx, summary := requestsummary.Begin(context.Background(), streamOutcomeObserverFunc(func(string, sse.Outcome) {}))
	panicValue := &struct{ label string }{label: "original"}
	probe := responsesCompletionProbe("panicking-event", func() {
		clock.Advance(time.Second)
		panic(panicValue)
	})
	chain := (Registry{probe}).BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx)
	observe := chain.StreamAdapter(ctx, monitor)

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		observe(completionFrame(t))
	}()

	if recovered != panicValue {
		t.Fatalf("recovered panic = %#v, want original %#v", recovered, panicValue)
	}
	records := logs.snapshot()
	if len(records) != 2 || recordedHookState(records[1]) != hookStatePanicked || records[1].attrs[logging.ShimKey].String() != "panicking-event" {
		t.Fatalf("panic records = %#v, want attributed in_flight/panicked pair", records)
	}
	publication := summary.Finish(requestsummary.ResponseResult{})
	assertHookOverrunsAttr(t, publication, 1)
}

func TestStreamAdapterConfiguredZeroDisablesMonitoring(t *testing.T) {
	clock := newFakeMonitorClock()
	logs := &hookLogRecorder{minimum: slog.LevelDebug}
	monitor := NewMonitor(slog.New(logs), 0, WithClock(clock))
	ctx, summary := requestsummary.Begin(context.Background(), streamOutcomeObserverFunc(func(string, sse.Outcome) {}))
	calls := 0
	probe := responsesCompletionProbe("unmonitored-event", func() {
		calls++
		clock.Advance(10 * time.Second)
	})
	chain := (Registry{probe}).BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx)
	observe := chain.StreamAdapter(ctx, monitor)

	observe(completionFrame(t))
	publication := summary.Finish(requestsummary.ResponseResult{})

	if calls != 1 {
		t.Fatalf("disabled monitoring ran %d callbacks, want 1", calls)
	}
	if clock.created != 0 || len(logs.snapshot()) != 0 {
		t.Fatalf("disabled SSE path created %d timers and %d records, want none", clock.created, len(logs.snapshot()))
	}
	assertHookOverrunsAttr(t, publication, 0)
}

func TestNilPostCommitAdaptersBypassEnabledMonitor(t *testing.T) {
	clock := newFakeMonitorClock()
	monitor := NewMonitor(slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second, WithClock(clock))
	ctx := context.Background()
	chain := (Registry{{Name: "no-post-commit-hooks", Enabled: true}}).BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx)

	if adapter := chain.StreamAdapter(ctx, monitor); adapter != nil {
		t.Errorf("StreamAdapter() = %T, want nil", adapter)
	}
	if adapter := chain.WSClientAdapter(ctx, monitor); adapter != nil {
		t.Errorf("WSClientAdapter() = %T, want nil", adapter)
	}
	if adapter := chain.WSServerAdapter(ctx, monitor); adapter != nil {
		t.Errorf("WSServerAdapter() = %T, want nil", adapter)
	}
	if clock.created != 0 {
		t.Fatalf("nil adapters created %d watchdog timers, want 0", clock.created)
	}
}

const (
	wsCreation          = `{"type":"response.create","model":"m"}`
	responsesCompletion = `{"type":"response.completed","response":{"id":"r","status":"completed","model":"m","usage":{"input_tokens":0,"output_tokens":1}}}`
)

func wsProbe(name string, invoke func(string)) Registration {
	return Registration{Name: name, Enabled: true, ResponsesWS: func(context.Context) responses.WSHooks {
		return responses.WSHooks{
			RewriteCreationModel: func(string) (string, bool) {
				invoke("client")
				return "", false
			},
			ObserveCompletion: func(responses.Completion) { invoke("server") },
		}
	}}
}

func blockingWSProbe(entered chan<- string, release <-chan struct{}) Registration {
	return wsProbe("blocking", func(direction string) {
		entered <- direction
		<-release
	})
}

func TestWebSocketDirectionsCountConcurrentOverrunsOnSharedRecorder(t *testing.T) {
	clock := newFakeMonitorClock()
	logs := &hookLogRecorder{minimum: slog.LevelDebug}
	monitor := NewMonitor(slog.New(logs), time.Second, WithClock(clock))
	ctx, summary := requestsummary.Begin(context.Background(), streamOutcomeObserverFunc(func(string, sse.Outcome) {}))
	entered, release := make(chan string, 2), make(chan struct{})
	chain := (Registry{blockingWSProbe(entered, release)}).BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx)
	client := chain.WSClientAdapter(ctx, monitor)
	server := chain.WSServerAdapter(ctx, monitor)

	var calls sync.WaitGroup
	calls.Add(2)
	go func() {
		defer calls.Done()
		client.RewriteCreationModel(MessageText, []byte(wsCreation))
	}()
	go func() {
		defer calls.Done()
		server.Observe([]byte(responsesCompletion))
	}()
	if first, second := <-entered, <-entered; first == second {
		t.Errorf("both probes ran in %s direction", first)
	}
	clock.Advance(time.Second)
	close(release)
	calls.Wait()
	publication := summary.Finish(requestsummary.ResponseResult{})

	assertHookOverrunsAttr(t, publication, 2)
	if got := len(logs.snapshot()); got != 4 {
		t.Fatalf("concurrent directional records = %d, want two pairs", got)
	}
}

func TestWebSocketAdapterContinuesMonitoringAfterLogContextCancellation(t *testing.T) {
	clock := newFakeMonitorClock()
	logs := &hookLogRecorder{minimum: slog.LevelDebug}
	monitor := NewMonitor(slog.New(logs), time.Second, WithClock(clock))
	requestCtx, summary := requestsummary.Begin(context.Background(), streamOutcomeObserverFunc(func(string, sse.Outcome) {}))
	logCtx, cancelLog := context.WithCancel(requestCtx)
	probe := wsProbe("cancel-log", func(string) {
		cancelLog()
		clock.Advance(time.Second)
	})
	chain := (Registry{probe}).BindWS(endpoint.OpenAIResponsesWS()).NewChain(requestCtx)
	chain.WSClientAdapter(logCtx, monitor).RewriteCreationModel(MessageText, []byte(wsCreation))

	records := logs.snapshot()
	if len(records) != 2 || recordedHookState(records[0]) != hookStateInFlight || recordedHookState(records[1]) != hookStateReturned {
		t.Fatalf("WebSocket records after log context cancellation = %#v, want crossing/ending pair", records)
	}
	assertHookOverrunsAttr(t, summary.Finish(requestsummary.ResponseResult{}), 1)
}

func TestWebSocketAdaptersConfiguredZeroDisableMonitoring(t *testing.T) {
	clock := newFakeMonitorClock()
	logs := &hookLogRecorder{minimum: slog.LevelDebug}
	monitor := NewMonitor(slog.New(logs), 0, WithClock(clock))
	ctx, summary := requestsummary.Begin(context.Background(), streamOutcomeObserverFunc(func(string, sse.Outcome) {}))
	var calls int
	probe := wsProbe("disabled-monitoring", func(string) { calls++; clock.Advance(time.Second) })
	chain := (Registry{probe}).BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx)
	chain.WSClientAdapter(ctx, monitor).RewriteCreationModel(MessageText, []byte(wsCreation))
	chain.WSServerAdapter(ctx, monitor).Observe([]byte(responsesCompletion))
	if calls != 2 {
		t.Fatalf("disabled monitoring ran %d callbacks, want 2", calls)
	}
	publication := summary.Finish(requestsummary.ResponseResult{})

	if clock.created != 0 || len(logs.snapshot()) != 0 {
		t.Fatalf("disabled WebSocket path created %d timers and %d records, want none", clock.created, len(logs.snapshot()))
	}
	assertHookOverrunsAttr(t, publication, 0)
}

func TestDecliningAdaptersArmWatchdogPerRegistration(t *testing.T) {
	// The fake timer records every arm. No semantic callback runs, so only
	// timing the adapter itself can produce an arm for these inputs.
	clock := newFakeMonitorClock()
	monitor := NewMonitor(slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second, WithClock(clock))
	unexpected := func(responses.Completion) { t.Fatal("observed malformed completion") }
	probe := func(name string) Registration {
		return Registration{Name: name, Enabled: true,
			Messages: func(context.Context) messages.Hooks {
				return messages.Hooks{ObserveCompletion: func(messages.Completion) { t.Fatal("observed incomplete message") }}
			},
			ResponsesHTTP: func(context.Context) responses.HTTPHooks { return responses.HTTPHooks{ObserveCompletion: unexpected} },
			ResponsesWS: func(context.Context) responses.WSHooks {
				return responses.WSHooks{
					RewriteCreationModel: func(string) (string, bool) { t.Fatal("rewrote malformed creation"); return "", false },
					ObserveCompletion:    unexpected,
				}
			},
		}
	}
	registry := Registry{probe("outer"), probe("inner")}
	ctx := t.Context()
	stream := registry.BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx).StreamAdapter(ctx, monitor)
	session := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx)
	client, server := session.WSClientAdapter(ctx, monitor), session.WSServerAdapter(ctx, monitor)
	checkArms := func(before int) {
		t.Helper()
		if got := clock.armed - before; got != 2 {
			t.Errorf("armed %d times, want once per registration", got)
		}
	}
	checkFrame := func(observe sse.FrameObserver, kind, data string) {
		t.Helper()
		before := clock.armed
		observe(SSEEvent(t, kind, data))
		checkArms(before)
	}
	checkFrame(stream, "response.completed", "{")
	msgStream := registry.BindHTTP(endpoint.AnthropicMessages()).NewChain(ctx).StreamAdapter(ctx, monitor)
	checkFrame(msgStream, "content_block_delta", "not JSON")
	checkFrame(msgStream, "message_start", `{"type":"message_start","message":{"id":"m","model":"reported"}}`)
	checkFrame(msgStream, "message_delta", "{")
	checkFrame(msgStream, "message_stop", `{"type":"message_stop"}`)
	for _, kind := range []MessageKind{MessageText, MessageBinary} {
		before := clock.armed
		if got := client.RewriteCreationModel(kind, []byte("{")); string(got) != "{" {
			t.Fatalf("Message changed: %q", got)
		}
		checkArms(before)
	}
	before := clock.armed
	server.Observe([]byte("{"))
	checkArms(before)
}

func TestMixedPostCommitStepsAttributeEachOverrunToItsRegistration(t *testing.T) {
	clock := newFakeMonitorClock()
	logs := &hookLogRecorder{}
	monitor := NewMonitor(slog.New(logs), time.Second, WithClock(clock))
	slow := func(string) { clock.Advance(time.Second) }
	typed := wsProbe("typed", slow)
	typed.ResponsesHTTP = func(context.Context) responses.HTTPHooks {
		return responses.HTTPHooks{ObserveCompletion: func(responses.Completion) { clock.Advance(time.Second) }}
	}
	registry := Registry{
		responsesCompletionProbe("outer-http", func() { clock.Advance(time.Second) }),
		typed,
		{Name: "slow-messages", Enabled: true, Messages: func(context.Context) messages.Hooks {
			return messages.Hooks{ObserveCompletion: func(messages.Completion) { clock.Advance(time.Second) }}
		}},
		wsProbe("inner-ws", slow),
	}
	ctx, httpSummary := requestsummary.Begin(t.Context(), streamOutcomeObserverFunc(func(string, sse.Outcome) {}))
	stream := registry.BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx).StreamAdapter(ctx, monitor)
	stream(completionFrame(t))
	assertHookOverrunsAttr(t, httpSummary.Finish(requestsummary.ResponseResult{}), 2)
	ctx, msgSummary := requestsummary.Begin(t.Context(), streamOutcomeObserverFunc(func(string, sse.Outcome) {}))
	msgStream := registry.BindHTTP(endpoint.AnthropicMessages()).NewChain(ctx).StreamAdapter(ctx, monitor)
	const start = `{"type":"message_start","message":{"id":"m","model":"reported","usage":{"input_tokens":1,"output_tokens":2}}}`
	msgStream(SSEEvent(t, "message_start", start))
	msgStream(SSEEvent(t, "message_stop", `{"type":"message_stop"}`))
	assertHookOverrunsAttr(t, msgSummary.Finish(requestsummary.ResponseResult{}), 1)
	ctx, wsSummary := requestsummary.Begin(t.Context(), streamOutcomeObserverFunc(func(string, sse.Outcome) {}))
	session := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx)
	session.WSClientAdapter(ctx, monitor).RewriteCreationModel(MessageText, []byte(wsCreation))
	session.WSServerAdapter(ctx, monitor).Observe([]byte(responsesCompletion))
	assertHookOverrunsAttr(t, wsSummary.Finish(requestsummary.ResponseResult{}), 4)
	want := []string{
		"typed:event_transform", "outer-http:event_transform",
		"slow-messages:event_transform",
		"typed:client_message_transform", "inner-ws:client_message_transform",
		"inner-ws:server_message_transform", "typed:server_message_transform",
	}
	records := logs.snapshot()
	if len(records) != 2*len(want) {
		t.Fatalf("overrun records = %d, want %d", len(records), 2*len(want))
	}
	for i, record := range records {
		got := record.attrs[logging.ShimKey].String() + ":" + record.attrs[logging.HookKey].String()
		state := []hookState{hookStateInFlight, hookStateReturned}[i%2]
		if got != want[i/2] || recordedHookState(record) != state {
			t.Errorf("record %d = %s %s, want %s %s", i, got, recordedHookState(record), want[i/2], state)
		}
	}
}
