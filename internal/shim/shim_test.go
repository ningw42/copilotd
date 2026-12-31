package shim

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/logging"
	"github.com/ningw42/copilotd/internal/protocol/messages"
	"github.com/ningw42/copilotd/internal/protocol/responses"
	"github.com/ningw42/copilotd/internal/requestsummary"
	"github.com/ningw42/copilotd/internal/shim/shimtest"
	"github.com/ningw42/copilotd/internal/sse"
)

type wrappingShim struct {
	name   string
	events *[]string
}

var (
	_ RequestTransformer = (*wrappingShim)(nil)
	_ PreludeTransformer = (*wrappingShim)(nil)
)

func (s *wrappingShim) TransformRequest(_ context.Context, r *Request) error {
	*s.events = append(*s.events, "request:"+s.name)
	r.Body = []byte(s.name + "(" + string(r.Body) + ")")
	r.Header = http.Header{"X-Request-Order": {s.name + "(" + r.Header.Get("X-Request-Order") + ")"}}
	return nil
}

func (s *wrappingShim) TransformPrelude(_ context.Context, p *Prelude) error {
	*s.events = append(*s.events, "prelude:"+s.name)
	p.Status++
	p.Header = http.Header{"X-Prelude-Order": {s.name + "(" + p.Header.Get("X-Prelude-Order") + ")"}}
	return nil
}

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

func TestChainRunsRequestOutwardAndPreludeInward(t *testing.T) {
	ctx := context.Background()
	events := []string{}
	registry := Registry{}
	for _, name := range []string{"one", "two", "three"} {
		name := name
		registry = append(registry, shimtest.HTTP(name, func(context.Context) any {
			return &wrappingShim{name: name, events: &events}
		}, endpoint.AnthropicMessages()))
	}
	chain := registry.BindHTTP(endpoint.AnthropicMessages()).NewChain(ctx)

	header, body, err := chain.RunRequest(ctx, "model=x%2Fy", http.Header{"X-Request-Order": {"seed"}}, []byte("seed"))
	if err != nil {
		t.Fatalf("RunRequest: %v", err)
	}
	status, prelude, err := chain.RunPrelude(ctx, http.StatusOK, http.Header{"X-Prelude-Order": {"seed"}})
	if err != nil {
		t.Fatalf("RunPrelude: %v", err)
	}

	if got, want := string(body), "three(two(one(seed)))"; got != want {
		t.Errorf("request body = %q, want %q", got, want)
	}
	if got, want := header.Get("X-Request-Order"), "three(two(one(seed)))"; got != want {
		t.Errorf("request header = %q, want %q", got, want)
	}
	if got, want := prelude.Get("X-Prelude-Order"), "one(two(three(seed)))"; got != want {
		t.Errorf("prelude header = %q, want %q", got, want)
	}
	if status != http.StatusOK+3 {
		t.Errorf("prelude status = %d, want %d", status, http.StatusOK+3)
	}
	wantEvents := []string{
		"request:one", "request:two", "request:three",
		"prelude:three", "prelude:two", "prelude:one",
	}
	if !reflect.DeepEqual(events, wantEvents) {
		t.Errorf("events = %v, want %v", events, wantEvents)
	}
}

type queryReadingShim struct {
	query string
}

var _ RequestTransformer = (*queryReadingShim)(nil)

func (s *queryReadingShim) TransformRequest(_ context.Context, r *Request) error {
	s.query = r.Query()
	r.Header = http.Header{"X-Reassigned": {"yes"}}
	r.Body = []byte("reassigned")
	return nil
}

func TestRunRequestOwnsCarrierAndReturnsWholeFieldReassignments(t *testing.T) {
	instance := &queryReadingShim{}
	chain := (Registry{shimtest.HTTP("reader", func(context.Context) any {
		return instance
	}, endpoint.AnthropicMessages())}).BindHTTP(endpoint.AnthropicMessages()).NewChain(context.Background())

	header, body, err := chain.RunRequest(context.Background(), "q=a%2Fb", http.Header{"X-Old": {"value"}}, []byte("old"))
	if err != nil {
		t.Fatalf("RunRequest: %v", err)
	}
	if instance.query != "q=a%2Fb" {
		t.Errorf("Query() = %q, want exact query", instance.query)
	}
	if header.Get("X-Reassigned") != "yes" || string(body) != "reassigned" {
		t.Errorf("returned header/body = %v, %q, want whole-field reassignments", header, body)
	}
}

type bufferedWrappingShim struct {
	name   string
	events *[]string
}

var _ BufferedTransformer = (*bufferedWrappingShim)(nil)

func (s *bufferedWrappingShim) TransformBuffered(_ context.Context, b *Body) error {
	*s.events = append(*s.events, "buffered:"+s.name)
	b.Bytes = []byte(s.name + "(" + string(b.Bytes) + ")")
	return nil
}

func TestChainRunsBufferedResponseInwardAndOwnsCarrier(t *testing.T) {
	events := []string{}
	registry := Registry{}
	for _, name := range []string{"one", "two", "three"} {
		name := name
		registry = append(registry, shimtest.HTTP(name, func(context.Context) any {
			return &bufferedWrappingShim{name: name, events: &events}
		}, endpoint.AnthropicMessages()))
	}
	chain := registry.BindHTTP(endpoint.AnthropicMessages()).NewChain(context.Background())

	body, err := chain.RunBuffered(context.Background(), []byte("seed"))
	if err != nil {
		t.Fatalf("RunBuffered: %v", err)
	}

	if got, want := string(body), "one(two(three(seed)))"; got != want {
		t.Errorf("buffered body = %q, want %q", got, want)
	}
	wantEvents := []string{"buffered:three", "buffered:two", "buffered:one"}
	if !reflect.DeepEqual(events, wantEvents) {
		t.Errorf("events = %v, want %v", events, wantEvents)
	}
}

func TestChainBuffersResponseOnlyWhenEnabledInstanceImplementsHook(t *testing.T) {
	ctx := context.Background()
	withoutHook := (Registry{{Name: "nop", Enabled: true}}).BindHTTP(endpoint.AnthropicMessages()).NewChain(ctx)
	withHook := (Registry{shimtest.HTTP("buffered", func(context.Context) any {
		return &bufferedWrappingShim{}
	}, endpoint.AnthropicMessages())}).BindHTTP(endpoint.AnthropicMessages()).NewChain(ctx)

	if withoutHook.HasBufferedTransformer() {
		t.Error("nop chain unexpectedly opts into buffering")
	}
	if !withHook.HasBufferedTransformer() {
		t.Error("buffered hook presence did not opt into buffering")
	}
}

type eventTransformFunc func(context.Context, sse.Frame) []sse.Frame

func (f eventTransformFunc) TransformEvent(ctx context.Context, frame sse.Frame) []sse.Frame {
	return f(ctx, frame)
}

type finalizingEventShim struct {
	transform func(context.Context, sse.Frame) []sse.Frame
	finalize  func(context.Context) []sse.Frame
}

type streamFinalizerFunc func(context.Context) []sse.Frame

func (f streamFinalizerFunc) Finalize(ctx context.Context) []sse.Frame {
	return f(ctx)
}

func (s *finalizingEventShim) TransformEvent(ctx context.Context, frame sse.Frame) []sse.Frame {
	return s.transform(ctx, frame)
}

func (s *finalizingEventShim) Finalize(ctx context.Context) []sse.Frame {
	return s.finalize(ctx)
}

func TestStreamAdapterMonitorsDirectEventTransform(t *testing.T) {
	clock := newFakeMonitorClock()
	logs := &hookLogRecorder{minimum: slog.LevelDebug}
	monitor := NewMonitor(slog.New(logs), time.Second, WithClock(clock))
	ctx, summary := requestsummary.Begin(context.Background(), streamOutcomeObserverFunc(func(string, sse.Outcome) {}))
	chain := (Registry{shimtest.HTTP("slow-event", func(context.Context) any {
		return eventTransformFunc(func(_ context.Context, frame sse.Frame) []sse.Frame {
			clock.Advance(time.Second)
			return []sse.Frame{frame}
		})
	}, endpoint.OpenAIResponsesHTTP())}).BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx)
	adapter := chain.StreamAdapter(ctx, monitor)

	got := adapter.Transform(ctx, sse.Frame{Type: "delta", Raw: []byte("verbatim")})

	if len(got) != 1 || string(got[0].Raw) != "verbatim" {
		t.Fatalf("Transform() = %#v, want unchanged frame", got)
	}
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
	chain := (Registry{shimtest.HTTP("canceled-sse", func(context.Context) any {
		return eventTransformFunc(func(_ context.Context, frame sse.Frame) []sse.Frame {
			close(entered)
			<-release
			return []sse.Frame{frame}
		})
	}, endpoint.OpenAIResponsesHTTP())}).BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx)
	adapter := chain.StreamAdapter(ctx, monitor)
	done := make(chan struct{})
	go func() {
		adapter.Transform(ctx, sse.Frame{Raw: []byte("unchanged")})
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
	chain := (Registry{shimtest.HTTP("panicking-event", func(context.Context) any {
		return eventTransformFunc(func(context.Context, sse.Frame) []sse.Frame {
			clock.Advance(time.Second)
			panic(panicValue)
		})
	}, endpoint.OpenAIResponsesHTTP())}).BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx)

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		chain.StreamAdapter(ctx, monitor).Transform(ctx, sse.Frame{})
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
	chain := (Registry{shimtest.HTTP("unmonitored-event", func(context.Context) any {
		return eventTransformFunc(func(_ context.Context, frame sse.Frame) []sse.Frame {
			clock.Advance(10 * time.Second)
			return []sse.Frame{frame}
		})
	}, endpoint.OpenAIResponsesHTTP())}).BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx)

	frames := chain.StreamAdapter(ctx, monitor).Transform(ctx, sse.Frame{Raw: []byte("verbatim")})
	publication := summary.Finish(requestsummary.ResponseResult{})

	if len(frames) != 1 || string(frames[0].Raw) != "verbatim" {
		t.Fatalf("disabled Transform() = %#v, want unchanged frame", frames)
	}
	if clock.created != 0 || len(logs.snapshot()) != 0 {
		t.Fatalf("disabled SSE path created %d timers and %d records, want none", clock.created, len(logs.snapshot()))
	}
	assertHookOverrunsAttr(t, publication, 0)
}

func TestStreamAdapterFoldsInnerToOuterWithFanout(t *testing.T) {
	wrap := func(name string) eventTransformFunc {
		return func(_ context.Context, frame sse.Frame) []sse.Frame {
			return []sse.Frame{{Type: frame.Type, Raw: []byte(name + "(" + string(frame.Raw) + ")")}}
		}
	}
	registry := Registry{
		shimtest.HTTP("outer", func(context.Context) any { return wrap("outer") }, endpoint.AnthropicMessages()),
		shimtest.HTTP("fanout", func(context.Context) any {
			return eventTransformFunc(func(_ context.Context, frame sse.Frame) []sse.Frame {
				return []sse.Frame{
					{Type: frame.Type, Raw: []byte("left(" + string(frame.Raw) + ")")},
					{Type: frame.Type, Raw: []byte("right(" + string(frame.Raw) + ")")},
				}
			})
		}, endpoint.AnthropicMessages()),
		shimtest.HTTP("inner", func(context.Context) any { return wrap("inner") }, endpoint.AnthropicMessages()),
	}
	adapter := registry.BindHTTP(endpoint.AnthropicMessages()).NewChain(context.Background()).StreamAdapter(context.Background(), nil)

	frames := adapter.Transform(context.Background(), sse.Frame{Type: "delta", Raw: []byte("seed")})
	want := []sse.Frame{
		{Type: "delta", Raw: []byte("outer(left(inner(seed)))")},
		{Type: "delta", Raw: []byte("outer(right(inner(seed)))")},
	}
	if !reflect.DeepEqual(frames, want) {
		t.Errorf("frames = %#v, want %#v", frames, want)
	}
}

func TestStreamAdapterMonitorsFinalizerAndFinalizationSweepTransforms(t *testing.T) {
	clock := newFakeMonitorClock()
	logs := &hookLogRecorder{minimum: slog.LevelDebug}
	monitor := NewMonitor(slog.New(logs), time.Second, WithClock(clock))
	ctx, summary := requestsummary.Begin(context.Background(), streamOutcomeObserverFunc(func(string, sse.Outcome) {}))
	outer := eventTransformFunc(func(_ context.Context, frame sse.Frame) []sse.Frame {
		clock.Advance(time.Second)
		return []sse.Frame{frame}
	})
	inner := streamFinalizerFunc(func(context.Context) []sse.Frame {
		clock.Advance(time.Second)
		return []sse.Frame{{Type: "message_stop", Raw: []byte("terminal")}}
	})
	adapter := (Registry{
		shimtest.HTTP("outer-transform", func(context.Context) any { return outer }, endpoint.AnthropicMessages()),
		shimtest.HTTP("inner-finalize", func(context.Context) any { return inner }, endpoint.AnthropicMessages()),
	}).BindHTTP(endpoint.AnthropicMessages()).NewChain(ctx).StreamAdapter(ctx, monitor)

	frames := adapter.Finalize(ctx)

	if len(frames) != 1 || string(frames[0].Raw) != "terminal" {
		t.Fatalf("Finalize() = %#v, want terminal frame", frames)
	}
	records := logs.snapshot()
	if len(records) != 4 {
		t.Fatalf("finalization records = %d, want two crossing/ending pairs", len(records))
	}
	want := []struct {
		shim, hook string
		state      hookState
	}{
		{shim: "inner-finalize", hook: "stream_finalize", state: hookStateInFlight},
		{shim: "inner-finalize", hook: "stream_finalize", state: hookStateReturned},
		{shim: "outer-transform", hook: "event_transform", state: hookStateInFlight},
		{shim: "outer-transform", hook: "event_transform", state: hookStateReturned},
	}
	for i, expected := range want {
		if got := records[i]; got.attrs[logging.ShimKey].String() != expected.shim || got.attrs[logging.HookKey].String() != expected.hook || recordedHookState(got) != expected.state {
			t.Errorf("record %d = %#v, want shim=%s hook=%s state=%s", i, got, expected.shim, expected.hook, expected.state)
		}
	}
	publication := summary.Finish(requestsummary.ResponseResult{})
	assertHookOverrunsAttr(t, publication, 2)
}

func TestStreamAdapterRetransformsInnerFinalizeOutputThroughOuterHooks(t *testing.T) {
	held := []sse.Frame{}
	inner := &finalizingEventShim{
		transform: func(_ context.Context, frame sse.Frame) []sse.Frame {
			held = append(held, frame)
			return nil
		},
		finalize: func(context.Context) []sse.Frame { return held },
	}
	outer := eventTransformFunc(func(_ context.Context, frame sse.Frame) []sse.Frame {
		return []sse.Frame{{Type: frame.Type, Raw: []byte("altered(" + string(frame.Raw) + ")")}}
	})
	registry := Registry{
		shimtest.HTTP("outer-alter", func(context.Context) any { return outer }, endpoint.AnthropicMessages()),
		shimtest.HTTP("inner-hold", func(context.Context) any { return inner }, endpoint.AnthropicMessages()),
	}
	adapter := registry.BindHTTP(endpoint.AnthropicMessages()).NewChain(context.Background()).StreamAdapter(context.Background(), nil)

	frames := adapter.Transform(context.Background(), sse.Frame{Type: "message_stop", Raw: []byte("X")})
	if len(frames) != 0 {
		t.Fatalf("Transform() = %#v, want held frame", frames)
	}
	frames = adapter.Finalize(context.Background())
	want := []sse.Frame{{Type: "message_stop", Raw: []byte("altered(X)")}}
	if !reflect.DeepEqual(frames, want) {
		t.Errorf("final frames = %#v, want %#v", frames, want)
	}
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

func TestStreamAdapterSelectionAndHoldSemantics(t *testing.T) {
	ctx := context.Background()
	if adapter := (Registry{{Name: "nop", Enabled: true}}).
		BindHTTP(endpoint.AnthropicMessages()).NewChain(ctx).StreamAdapter(ctx, nil); adapter != nil {
		t.Errorf("nop StreamAdapter() = %T, want nil fast path", adapter)
	}
	finalizerOnly := Registry{shimtest.HTTP("finalizer-only", func(context.Context) any {
		return streamFinalizerFunc(func(context.Context) []sse.Frame { return nil })
	}, endpoint.AnthropicMessages())}
	if adapter := finalizerOnly.BindHTTP(endpoint.AnthropicMessages()).NewChain(ctx).StreamAdapter(ctx, nil); adapter == nil {
		t.Error("finalizer-only StreamAdapter() = nil, want composed transformer")
	}

	outerCalls := 0
	outer := eventTransformFunc(func(_ context.Context, frame sse.Frame) []sse.Frame {
		outerCalls++
		return []sse.Frame{frame}
	})
	hold := eventTransformFunc(func(context.Context, sse.Frame) []sse.Frame { return nil })
	adapter := (Registry{
		shimtest.HTTP("outer", func(context.Context) any { return outer }, endpoint.AnthropicMessages()),
		shimtest.HTTP("inner-hold", func(context.Context) any { return hold }, endpoint.AnthropicMessages()),
	}).BindHTTP(endpoint.AnthropicMessages()).NewChain(ctx).StreamAdapter(ctx, nil)
	frames := adapter.Transform(ctx, sse.Frame{Type: "delta", Raw: []byte("held")})
	if len(frames) != 0 || outerCalls != 0 {
		t.Errorf("held Transform() = %#v, outer calls %d; want no output/calls", frames, outerCalls)
	}
}

type monitoredWebSocketHooks struct {
	clock     *fakeMonitorClock
	clientCtx context.Context
	serverCtx context.Context
}

func (h *monitoredWebSocketHooks) TransformClientMessage(ctx context.Context, _ *Message) bool {
	h.clientCtx = ctx
	h.clock.Advance(time.Second)
	return true
}

func (h *monitoredWebSocketHooks) TransformServerMessage(ctx context.Context, _ *Message) bool {
	h.serverCtx = ctx
	h.clock.Advance(time.Second)
	return true
}

func TestWebSocketAdaptersMonitorBothDirectionsWithSharedRecorder(t *testing.T) {
	clock := newFakeMonitorClock()
	logs := &hookLogRecorder{minimum: slog.LevelDebug}
	monitor := NewMonitor(slog.New(logs), time.Second, WithClock(clock))
	requestCtx, summary := requestsummary.Begin(context.Background(), streamOutcomeObserverFunc(func(string, sse.Outcome) {}))
	executionCtx := context.WithValue(context.Background(), struct{ name string }{"context"}, "process-rooted execution")
	logCtx := context.WithValue(requestCtx, struct{ name string }{"context"}, "correlated response")
	hooks := &monitoredWebSocketHooks{clock: clock}
	chain := (Registry{shimtest.WS("both-directions", func(context.Context) any {
		return hooks
	})}).BindWS(endpoint.OpenAIResponsesWS()).NewChain(requestCtx)

	if emit := chain.WSClientAdapter(logCtx, monitor)(executionCtx, &Message{}); !emit {
		t.Fatal("client adapter dropped message")
	}
	if emit := chain.WSServerAdapter(logCtx, monitor)(executionCtx, &Message{}); !emit {
		t.Fatal("server adapter dropped message")
	}

	if hooks.clientCtx != executionCtx || hooks.serverCtx != executionCtx {
		t.Fatal("monitor replaced the process-rooted hook execution context")
	}
	records := logs.snapshot()
	if len(records) != 4 {
		t.Fatalf("WebSocket overrun records = %d, want two pairs", len(records))
	}
	wantHooks := []string{"client_message_transform", "client_message_transform", "server_message_transform", "server_message_transform"}
	for i, want := range wantHooks {
		if got := records[i].attrs[logging.HookKey].String(); got != want {
			t.Errorf("record %d hook = %q, want %q", i, got, want)
		}
	}
	publication := summary.Finish(requestsummary.ResponseResult{})
	assertHookOverrunsAttr(t, publication, 2)
}

type blockingWebSocketHooks struct {
	entered chan string
	release chan struct{}
}

func (h *blockingWebSocketHooks) TransformClientMessage(context.Context, *Message) bool {
	h.entered <- "client"
	<-h.release
	return true
}

func (h *blockingWebSocketHooks) TransformServerMessage(context.Context, *Message) bool {
	h.entered <- "server"
	<-h.release
	return true
}

func TestWebSocketDirectionsCountConcurrentOverrunsOnSharedRecorder(t *testing.T) {
	clock := newFakeMonitorClock()
	logs := &hookLogRecorder{minimum: slog.LevelDebug}
	monitor := NewMonitor(slog.New(logs), time.Second, WithClock(clock))
	ctx, summary := requestsummary.Begin(context.Background(), streamOutcomeObserverFunc(func(string, sse.Outcome) {}))
	hooks := &blockingWebSocketHooks{entered: make(chan string, 2), release: make(chan struct{})}
	chain := (Registry{shimtest.WS("concurrent-directions", func(context.Context) any {
		return hooks
	})}).BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx)
	client := chain.WSClientAdapter(ctx, monitor)
	server := chain.WSServerAdapter(ctx, monitor)

	var calls sync.WaitGroup
	calls.Add(2)
	go func() {
		defer calls.Done()
		client(context.Background(), &Message{})
	}()
	go func() {
		defer calls.Done()
		server(context.Background(), &Message{})
	}()
	<-hooks.entered
	<-hooks.entered
	clock.Advance(time.Second)
	close(hooks.release)
	calls.Wait()
	publication := summary.Finish(requestsummary.ResponseResult{})

	assertHookOverrunsAttr(t, publication, 2)
	if got := len(logs.snapshot()); got != 4 {
		t.Fatalf("concurrent directional records = %d, want two pairs", got)
	}
}

func TestWebSocketAdapterContinuesMonitoringAfterServerDrain(t *testing.T) {
	clock := newFakeMonitorClock()
	logs := &hookLogRecorder{minimum: slog.LevelDebug}
	monitor := NewMonitor(slog.New(logs), time.Second, WithClock(clock))
	requestCtx, summary := requestsummary.Begin(context.Background(), streamOutcomeObserverFunc(func(string, sse.Outcome) {}))
	drainCtx, startDrain := context.WithCancel(context.Background())
	hooks := &blockingWebSocketHooks{entered: make(chan string, 1), release: make(chan struct{})}
	chain := (Registry{shimtest.WS("draining-websocket", func(context.Context) any {
		return hooks
	})}).BindWS(endpoint.OpenAIResponsesWS()).NewChain(requestCtx)
	adapter := chain.WSClientAdapter(requestCtx, monitor)
	done := make(chan struct{})
	go func() {
		adapter(drainCtx, &Message{})
		close(done)
	}()
	<-hooks.entered
	startDrain()
	clock.Advance(time.Second)
	close(hooks.release)
	<-done

	records := logs.snapshot()
	if len(records) != 2 || recordedHookState(records[0]) != hookStateInFlight || recordedHookState(records[1]) != hookStateReturned {
		t.Fatalf("draining WebSocket records = %#v, want crossing/ending pair", records)
	}
	assertHookOverrunsAttr(t, summary.Finish(requestsummary.ResponseResult{}), 1)
}

func TestWebSocketAdaptersConfiguredZeroDisableMonitoring(t *testing.T) {
	clock := newFakeMonitorClock()
	logs := &hookLogRecorder{minimum: slog.LevelDebug}
	monitor := NewMonitor(slog.New(logs), 0, WithClock(clock))
	ctx, summary := requestsummary.Begin(context.Background(), streamOutcomeObserverFunc(func(string, sse.Outcome) {}))
	hooks := &monitoredWebSocketHooks{clock: clock}
	chain := (Registry{shimtest.WS("disabled-monitoring", func(context.Context) any {
		return hooks
	})}).BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx)

	if !chain.WSClientAdapter(ctx, monitor)(context.Background(), &Message{}) ||
		!chain.WSServerAdapter(ctx, monitor)(context.Background(), &Message{}) {
		t.Fatal("disabled monitoring changed WebSocket emission")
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
	checkFrame := func(adapter sse.FrameTransformer, kind, data string) {
		t.Helper()
		raw := "event: " + kind + "\ndata: " + data + "\n\n"
		before := clock.armed
		if got := adapter.Transform(ctx, sse.Frame{Type: kind, Raw: []byte(raw)}); len(got) != 1 || string(got[0].Raw) != raw {
			t.Fatalf("SSE changed: %q", got)
		}
		checkArms(before)
	}
	checkFrame(stream, "response.completed", "{")
	msgStream := registry.BindHTTP(endpoint.AnthropicMessages()).NewChain(ctx).StreamAdapter(ctx, monitor)
	checkFrame(msgStream, "content_block_delta", "not JSON")
	checkFrame(msgStream, "message_start", `{"type":"message_start","message":{"id":"m","model":"reported"}}`)
	checkFrame(msgStream, "message_delta", "{")
	checkFrame(msgStream, "message_stop", `{"type":"message_stop"}`)
	for _, transform := range []MessageTransform{client, server} {
		before := clock.armed
		msg := &Message{Kind: MessageText, Data: []byte("{")}
		if !transform(ctx, msg) || msg.Kind != MessageText || string(msg.Data) != "{" {
			t.Fatalf("Message changed: %+v", msg)
		}
		checkArms(before)
	}
}

func TestMixedPostCommitStepsAttributeEachOverrunToItsRegistration(t *testing.T) {
	clock := newFakeMonitorClock()
	logs := &hookLogRecorder{}
	monitor := NewMonitor(slog.New(logs), time.Second, WithClock(clock))
	slow := func(responses.Completion) { clock.Advance(time.Second) }
	typed := Registration{Name: "typed", Enabled: true,
		ResponsesHTTP: func(context.Context) responses.HTTPHooks { return responses.HTTPHooks{ObserveCompletion: slow} },
		ResponsesWS: func(context.Context) responses.WSHooks {
			return responses.WSHooks{
				RewriteCreationModel: func(model string) (string, bool) {
					clock.Advance(time.Second)
					return model, false
				},
				ObserveCompletion: slow,
			}
		},
	}
	registry := Registry{
		shimtest.HTTP("legacy-http", func(context.Context) any {
			return eventTransformFunc(func(_ context.Context, f sse.Frame) []sse.Frame {
				clock.Advance(time.Second)
				return []sse.Frame{f}
			})
		}, endpoint.OpenAIResponsesHTTP()),
		typed,
		{Name: "slow-messages", Enabled: true, Messages: func(context.Context) messages.Hooks {
			return messages.Hooks{ObserveCompletion: func(messages.Completion) { clock.Advance(time.Second) }}
		}},
		shimtest.WS("legacy-ws", func(context.Context) any { return &monitoredWebSocketHooks{clock: clock} }),
	}
	const event = `{"type":"response.completed","response":{"id":"r","status":"completed","model":"m","usage":{"input_tokens":0,"output_tokens":1}}}`
	ctx, httpSummary := requestsummary.Begin(t.Context(), streamOutcomeObserverFunc(func(string, sse.Outcome) {}))
	stream := registry.BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx).StreamAdapter(ctx, monitor)
	stream.Transform(ctx, sse.Frame{Type: "response.completed", Raw: []byte("event: response.completed\ndata: " + event + "\n\n")})
	assertHookOverrunsAttr(t, httpSummary.Finish(requestsummary.ResponseResult{}), 2)
	ctx, msgSummary := requestsummary.Begin(t.Context(), streamOutcomeObserverFunc(func(string, sse.Outcome) {}))
	msgStream := registry.BindHTTP(endpoint.AnthropicMessages()).NewChain(ctx).StreamAdapter(ctx, monitor)
	const start = `{"type":"message_start","message":{"id":"m","model":"reported","usage":{"input_tokens":1,"output_tokens":2}}}`
	msgStream.Transform(ctx, sse.Frame{Type: "message_start", Raw: []byte("event: message_start\ndata: " + start + "\n\n")})
	msgStream.Transform(ctx, sse.Frame{Type: "message_stop", Raw: []byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")})
	assertHookOverrunsAttr(t, msgSummary.Finish(requestsummary.ResponseResult{}), 1)
	ctx, wsSummary := requestsummary.Begin(t.Context(), streamOutcomeObserverFunc(func(string, sse.Outcome) {}))
	session := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx)
	session.WSClientAdapter(ctx, monitor)(ctx, &Message{Kind: MessageText, Data: []byte(`{"type":"response.create","model":"m"}`)})
	session.WSServerAdapter(ctx, monitor)(ctx, &Message{Kind: MessageBinary, Data: []byte(event)})
	assertHookOverrunsAttr(t, wsSummary.Finish(requestsummary.ResponseResult{}), 4)
	want := []string{
		"typed:event_transform", "legacy-http:event_transform",
		"slow-messages:event_transform",
		"typed:client_message_transform", "legacy-ws:client_message_transform",
		"legacy-ws:server_message_transform", "typed:server_message_transform",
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
