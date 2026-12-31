package shim

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/logging"
	"github.com/ningw42/copilotd/internal/sse"
	"github.com/ningw42/copilotd/internal/usage"
)

type memoryUsageSink struct {
	mu    sync.Mutex
	turns []usage.Turn
}

func (s *memoryUsageSink) Record(turn usage.Turn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turns = append(s.turns, turn)
}

func (s *memoryUsageSink) snapshot() []usage.Turn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]usage.Turn(nil), s.turns...)
}

func enabledUsageRegistry(sink usage.Sink) Registry {
	registry := CanonicalRegistry(sink, nil)
	for i := range registry {
		registry[i].Enabled = registry[i].Name == "usage-meter"
	}
	return registry
}

func enabledOpenAIUsageHTTP(ctx context.Context, sink usage.Sink) *Chain {
	return enabledUsageRegistry(sink).BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx)
}

func enabledOpenAIUsageStream(ctx context.Context, sink usage.Sink) sse.FrameTransformer {
	return enabledOpenAIUsageHTTP(ctx, sink).StreamAdapter(ctx, nil)
}

func enabledOpenAIUsageWSServer(ctx context.Context, sink usage.Sink) MessageTransform {
	return enabledUsageRegistry(sink).BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx).WSServerAdapter(ctx, nil)
}

func TestOpenAIUsageMeterRecordsRecordedSSECompletionWithoutChangingFrames(t *testing.T) {
	file, err := os.Open(filepath.Join("testdata", "usage", "openai-responses-sse.recorded.sse"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	sink := &memoryUsageSink{}
	constructionCtx := logging.WithRequestID(context.Background(), "sse-inbound-correlation")
	adapter := enabledOpenAIUsageStream(constructionCtx, sink)
	reader := sse.NewReader(file, nil)
	before := time.Now()
	for {
		frame, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got := adapter.Transform(context.Background(), frame)
		if !reflect.DeepEqual(got, []sse.Frame{frame}) {
			t.Fatalf("Transform(%q) = %#v, want exact original frame %#v", frame.Type, got, frame)
		}
	}
	turns := sink.snapshot()
	if len(turns) != 1 {
		t.Fatalf("recorded Turns = %d, want 1", len(turns))
	}
	turn := turns[0]
	if turn.OpenAIServiceTier != nil {
		t.Errorf("recorded fixture OpenAIServiceTier = %q, want unavailable", *turn.OpenAIServiceTier)
	}
	after := time.Now()
	if turn.At.Before(before) || turn.At.After(after) || turn.RequestID != "sse-inbound-correlation" ||
		turn.ResponseID != "resp_redacted_recorded_sse" || turn.Model != "gpt-5.6-sol" ||
		turn.Transport != usage.TransportSSE || turn.TurnIndex != 0 {
		t.Errorf("Turn envelope = %+v", turn)
	}
	native, ok := turn.Usage.(usage.OpenAIUsage)
	if !ok {
		t.Fatalf("Usage = %T, want usage.OpenAIUsage", turn.Usage)
	}
	if native.InputTokens != 12 || native.OutputTokens != 20 || pointerValue(native.CachedTokens) != 0 ||
		pointerValue(native.CacheWriteTokens) != 0 || pointerValue(native.ReasoningTokens) != 12 ||
		pointerValue(native.TotalTokens) != 32 {
		t.Errorf("native usage = %+v", native)
	}
}

func TestOpenAIUsageMeterJoinsRepeatedCRLFDataFieldsWithoutChangingTheFrame(t *testing.T) {
	sink := &memoryUsageSink{}
	adapter := enabledOpenAIUsageStream(context.Background(), sink)
	frame := sse.Frame{
		Type: "response.completed",
		Raw:  []byte("event: response.completed\r\ndata: {\"type\":\"response.completed\",\r\ndata:\t\"response\":{\"id\":\"resp-multiline\",\"model\":\"reported-model\",\"status\":\"completed\",\r\ndata: \"usage\":{\"input_tokens\":3,\"output_tokens\":4}}}\r\n\r\n"),
	}

	got := adapter.Transform(context.Background(), frame)

	if !reflect.DeepEqual(got, []sse.Frame{frame}) {
		t.Fatalf("Transform() = %#v, want exact original frame %#v", got, frame)
	}
	turns := sink.snapshot()
	if len(turns) != 1 || turns[0].ResponseID != "resp-multiline" || turns[0].Model != "reported-model" ||
		turns[0].Transport != usage.TransportSSE || turns[0].TurnIndex != 0 {
		t.Fatalf("recorded Turns = %+v", turns)
	}
	native := turns[0].Usage.(usage.OpenAIUsage)
	if native.InputTokens != 3 || native.OutputTokens != 4 {
		t.Errorf("native usage = %+v", native)
	}
}

func TestOpenAIUsageMeterDeclinesNonqualifyingSSEFramesExactly(t *testing.T) {
	tests := []struct {
		name string
		kind string
		raw  string
	}{
		{name: "missing terminal", kind: "response.created", raw: "event: response.created\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"model\":\"m\",\"status\":\"completed\",\"usage\":{\"input_tokens\":1,\"output_tokens\":2}}}\n\n"},
		{name: "absent data", kind: "response.completed", raw: "event: response.completed\nid: opaque\n\n"},
		{name: "empty data", kind: "response.completed", raw: "event: response.completed\ndata:\n\n"},
		{name: "malformed data", kind: "response.completed", raw: "event: response.completed\ndata: {\"type\":\n\n"},
		{name: "type conflict", kind: "response.completed", raw: "event: response.completed\ndata: {\"type\":\"response.failed\"}\n\n"},
		{name: "missing response", kind: "response.completed", raw: "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n"},
		{name: "null response", kind: "response.completed", raw: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":null}\n\n"},
		{name: "missing response id", kind: "response.completed", raw: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"model\":\"m\",\"status\":\"completed\",\"usage\":{\"input_tokens\":1,\"output_tokens\":2}}}\n\n"},
		{name: "empty response model", kind: "response.completed", raw: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"model\":\"\",\"status\":\"completed\",\"usage\":{\"input_tokens\":1,\"output_tokens\":2}}}\n\n"},
		{name: "missing response status", kind: "response.completed", raw: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"model\":\"m\",\"usage\":{\"input_tokens\":1,\"output_tokens\":2}}}\n\n"},
		{name: "nested response incomplete", kind: "response.completed", raw: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"model\":\"m\",\"status\":\"incomplete\",\"usage\":{\"input_tokens\":1,\"output_tokens\":2}}}\n\n"},
		{name: "missing core count", kind: "response.completed", raw: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"model\":\"m\",\"status\":\"completed\",\"usage\":{\"output_tokens\":2}}}\n\n"},
		{name: "invalid core count", kind: "response.completed", raw: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"model\":\"m\",\"status\":\"completed\",\"usage\":{\"input_tokens\":-1,\"output_tokens\":2}}}\n\n"},
		{name: "invalid optional count", kind: "response.completed", raw: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"model\":\"m\",\"status\":\"completed\",\"usage\":{\"input_tokens\":1,\"output_tokens\":2,\"total_tokens\":1.0}}}\n\n"},
		{name: "invalid details object", kind: "response.completed", raw: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"model\":\"m\",\"status\":\"completed\",\"usage\":{\"input_tokens\":1,\"output_tokens\":2,\"input_tokens_details\":[]}}}\n\n"},
		{name: "failed terminal", kind: "response.failed", raw: "event: response.failed\ndata: {\"type\":\"response.failed\"}\n\n"},
		{name: "incomplete terminal", kind: "response.incomplete", raw: "event: response.incomplete\ndata: {\"type\":\"response.incomplete\"}\n\n"},
		{name: "error terminal", kind: "error", raw: "event: error\ndata: {\"type\":\"error\"}\n\n"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sink := &memoryUsageSink{}
			adapter := enabledOpenAIUsageStream(context.Background(), sink)
			frame := sse.Frame{Type: test.kind, Raw: []byte(test.raw)}

			got := adapter.Transform(context.Background(), frame)

			if !reflect.DeepEqual(got, []sse.Frame{frame}) {
				t.Errorf("Transform() = %#v, want exact original frame %#v", got, frame)
			}
			if turns := sink.snapshot(); len(turns) != 0 {
				t.Errorf("declined frame recorded Turns: %+v", turns)
			}
		})
	}
}

func TestOpenAIUsageMeterKeepsSSECompletionsSelfContainedAcrossInterleavingAndDuplicates(t *testing.T) {
	sink := &memoryUsageSink{}
	constructionCtx := logging.WithRequestID(context.Background(), "captured-once")
	adapter := enabledOpenAIUsageStream(constructionCtx, sink)
	// Synthetic interleaved completions exercise per-completion tier ownership;
	// no recorded fixture is modified.
	frames := []sse.Frame{
		{Type: "response.failed", Raw: []byte("event: response.failed\ndata: {\"type\":\"response.failed\"}\n\n")},
		{Type: "response.completed", Raw: []byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-a\",\"model\":\"model-a\",\"status\":\"completed\",\"usage\":{\"input_tokens\":41}}}\n\n")},
		{Type: "response.incomplete", Raw: []byte("event: response.incomplete\ndata: {\"type\":\"response.incomplete\"}\n\n")},
		{Type: "response.completed", Raw: []byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-b\",\"model\":\"model-b\",\"status\":\"completed\",\"service_tier\":\"priority\",\"usage\":{\"input_tokens\":7,\"output_tokens\":8}}}\n\n")},
		{Type: "error", Raw: []byte("event: error\ndata: {\"type\":\"error\"}\n\n")},
		{Type: "response.completed", Raw: []byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-a\",\"model\":\"model-a\",\"status\":\"completed\",\"usage\":{\"input_tokens\":1,\"output_tokens\":2}}}\n\n")},
		{Type: "response.completed", Raw: []byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-b\",\"model\":\"model-b-duplicate\",\"status\":\"completed\",\"service_tier\":\"flex\",\"usage\":{\"input_tokens\":70,\"output_tokens\":80}}}\n\n")},
	}
	for _, frame := range frames {
		hookCtx := logging.WithRequestID(context.Background(), "must-not-replace-construction-correlation")
		if got := adapter.Transform(hookCtx, frame); !reflect.DeepEqual(got, []sse.Frame{frame}) {
			t.Fatalf("Transform(%q) = %#v, want exact original frame %#v", frame.Type, got, frame)
		}
	}

	turns := sink.snapshot()
	if len(turns) != 3 {
		t.Fatalf("recorded Turns = %+v, want three self-contained completions", turns)
	}
	wantIDs := []string{"resp-b", "resp-a", "resp-b"}
	wantModels := []string{"model-b", "model-a", "model-b-duplicate"}
	wantCounts := [][2]int64{{7, 8}, {1, 2}, {70, 80}}
	wantTiers := []*string{stringPointer("priority"), nil, stringPointer("flex")}
	for i, turn := range turns {
		native := turn.Usage.(usage.OpenAIUsage)
		if turn.RequestID != "captured-once" || turn.ResponseID != wantIDs[i] || turn.Model != wantModels[i] ||
			turn.Transport != usage.TransportSSE || turn.TurnIndex != i ||
			!reflect.DeepEqual(turn.OpenAIServiceTier, wantTiers[i]) ||
			native.InputTokens != wantCounts[i][0] || native.OutputTokens != wantCounts[i][1] {
			t.Errorf("Turn %d = %+v usage=%+v", i, turn, native)
		}
	}
}

func TestOpenAIUsageMeterAdvancesDuplicateSSESubmissionOrdinalWhenSinkDrops(t *testing.T) {
	sink := &dropFirstUsageSink{}
	adapter := enabledOpenAIUsageStream(context.Background(), sink)
	frame := sse.Frame{Type: "response.completed", Raw: []byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-duplicate\",\"model\":\"reported\",\"status\":\"completed\",\"usage\":{\"input_tokens\":1,\"output_tokens\":2}}}\n\n")}

	for range 2 {
		if got := adapter.Transform(context.Background(), frame); !reflect.DeepEqual(got, []sse.Frame{frame}) {
			t.Fatalf("Transform() = %#v, want exact original frame %#v", got, frame)
		}
	}

	turns := sink.kept.snapshot()
	if sink.calls != 2 {
		t.Fatalf("Sink.Record calls = %d, want one per duplicate", sink.calls)
	}
	if len(turns) != 1 || turns[0].ResponseID != "resp-duplicate" || turns[0].TurnIndex != 1 || turns[0].Transport != usage.TransportSSE {
		t.Fatalf("retained Turns = %+v, want second duplicate submission at ordinal one", turns)
	}
}

func TestCanonicalShimsPreserveResponsesItemIDsAndMeterNativeUsage(t *testing.T) {
	// One output index, deliberately different IDs at each point in its lifecycle.
	events := []struct {
		name    string
		kind    MessageKind
		payload string
	}{
		{"response.output_item.added", MessageText, `{"type":"response.output_item.added","output_index":0,"item":{"id":"item-first"}}`},
		{"response.output_text.delta", MessageText, `{"type":"response.output_text.delta","output_index":0,"item_id":"item-delta","delta":"hello"}`},
		{"response.completed", MessageBinary, `{"type":"response.completed","response":{"id":"response-upstream","model":"model-upstream","status":"completed","output":[{"id":"item-final","content":[ 1, 2 ]}],"usage":{"input_tokens":13,"output_tokens":21}}}`},
	}
	for _, transport := range []usage.Transport{usage.TransportSSE, usage.TransportWebSocket} {
		t.Run(string(transport), func(t *testing.T) {
			ctx := t.Context()
			sink := &memoryUsageSink{}
			registry := CanonicalRegistry(sink, nil)
			for i := range registry {
				registry[i].Enabled = true
			}
			switch transport {
			case usage.TransportSSE:
				stream := registry.BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx).StreamAdapter(ctx, nil)
				for _, event := range events {
					raw := "event: " + event.name + "\ndata: " + event.payload + "\n\n"
					got := stream.Transform(ctx, sse.Frame{Type: event.name, Raw: []byte(raw)})
					if len(got) != 1 || got[0].Type != event.name || string(got[0].Raw) != raw {
						t.Fatalf("%s: got %q, want one verbatim frame %q", event.name, got, raw)
					}
				}
			case usage.TransportWebSocket:
				server := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx).WSServerAdapter(ctx, nil)
				for _, event := range events {
					msg := &Message{Kind: event.kind, Data: []byte(event.payload)}
					if emit := server(ctx, msg); !emit || msg.Kind != event.kind || string(msg.Data) != event.payload {
						t.Fatalf("%s: emit=%t kind=%v data=%q, want %v %q", event.name, emit, msg.Kind, msg.Data, event.kind, event.payload)
					}
				}
			}

			turns := sink.snapshot()
			if len(turns) != 1 {
				t.Fatalf("recorded Turns = %+v, want one completion", turns)
			}
			turn := turns[0]
			native := turn.Usage.(usage.OpenAIUsage)
			if turn.ResponseID != "response-upstream" || turn.Model != "model-upstream" ||
				turn.Transport != transport || native.InputTokens != 13 || native.OutputTokens != 21 {
				t.Errorf("upstream-basis Turn = %+v usage=%+v", turn, native)
			}
		})
	}
}

func TestOpenAIUsageMeterRecordsRecordedWebSocketCompletionWithoutChangingMessages(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("testdata", "usage", "openai-responses-websocket.recorded.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	fixture = bytes.TrimSuffix(fixture, []byte("\n"))
	sink := &memoryUsageSink{}
	constructionCtx := logging.WithRequestID(context.Background(), "websocket-handshake-correlation")
	adapter := enabledOpenAIUsageWSServer(constructionCtx, sink)
	before := time.Now()
	for _, kind := range []MessageKind{MessageText, MessageBinary} {
		message := &Message{Kind: kind, Data: append([]byte(nil), fixture...)}
		executionCtx := logging.WithRequestID(context.Background(), "must-not-replace-handshake-correlation")

		if emit := adapter(executionCtx, message); !emit {
			t.Fatalf("TransformServerMessage(%v) returned emit=false", kind)
		}
		if message.Kind != kind || !bytes.Equal(message.Data, fixture) {
			t.Fatalf("TransformServerMessage(%v) changed Message to kind=%v data=%q", kind, message.Kind, message.Data)
		}
	}

	turns := sink.snapshot()
	if len(turns) != 2 {
		t.Fatalf("recorded Turns = %d, want one for each qualifying duplicate Message", len(turns))
	}
	after := time.Now()
	for index, turn := range turns {
		if turn.OpenAIServiceTier != nil {
			t.Errorf("Turn %d recorded fixture OpenAIServiceTier = %q, want unavailable", index, *turn.OpenAIServiceTier)
		}
		if turn.At.Before(before) || turn.At.After(after) || turn.RequestID != "websocket-handshake-correlation" ||
			turn.ResponseID != "resp_redacted_recorded_websocket" || turn.Model != "gpt-5.6-sol" ||
			turn.Transport != usage.TransportWebSocket || turn.TurnIndex != index {
			t.Errorf("Turn %d envelope = %+v", index, turn)
		}
		native, ok := turn.Usage.(usage.OpenAIUsage)
		if !ok {
			t.Fatalf("Turn %d Usage = %T, want usage.OpenAIUsage", index, turn.Usage)
		}
		if native.InputTokens != 12 || native.OutputTokens != 20 || pointerValue(native.CachedTokens) != 0 ||
			pointerValue(native.CacheWriteTokens) != 0 || pointerValue(native.ReasoningTokens) != 12 ||
			pointerValue(native.TotalTokens) != 32 {
			t.Errorf("Turn %d native usage = %+v", index, native)
		}
	}
}

func TestOpenAIUsageMeterKeepsWebSocketCompletionsSelfContainedAcrossInvalidAndTerminalMessages(t *testing.T) {
	sink := &memoryUsageSink{}
	adapter := enabledOpenAIUsageWSServer(context.Background(), sink)
	// Synthetic WebSocket literals cover independent present/missing tier
	// evidence alongside malformed and terminal Messages.
	payloads := [][]byte{
		[]byte(`{"type":"response.created","response":{"id":"created","model":"created-model","status":"in_progress","usage":{"input_tokens":99,"output_tokens":99}}}`),
		[]byte(`{"type":"vendor.completed","response":{"id":"wrong-event-type","model":"bad","status":"completed","usage":{"input_tokens":99,"output_tokens":99}}}`),
		[]byte(`{"type":"response.completed","response":{"id":"malformed"`),
		[]byte(`{"type":"response.completed","response":{"id":"missing-core","model":"bad","status":"completed","usage":{"input_tokens":41}}}`),
		[]byte(`{"type":"response.failed","response":{"id":"failed","model":"bad","status":"failed","usage":{"input_tokens":1,"output_tokens":2}}}`),
		[]byte(`{"type":"response.incomplete","response":{"id":"incomplete","model":"bad","status":"incomplete","usage":{"input_tokens":3,"output_tokens":4}}}`),
		[]byte(`{"type":"error","error":{"message":"session event"}}`),
		[]byte(`{"type":"response.completed","response":{"id":"invalid-optional","model":"bad","status":"completed","usage":{"input_tokens":5,"output_tokens":6,"total_tokens":"11"}}}`),
		[]byte(`{"type":"response.completed","response":{"id":"resp-a","model":"reported-a","status":"completed","service_tier":"priority","usage":{"input_tokens":0,"output_tokens":0,"input_tokens_details":{"cached_tokens":null},"output_tokens_details":null,"total_tokens":null}}}`),
		[]byte(`{"type":"response.completed","response":{"id":"negative-core","model":"bad","status":"completed","usage":{"input_tokens":-1,"output_tokens":2}}}`),
		[]byte(`{"type":"response.completed","response":{"id":"resp-b","model":"reported-b","status":"completed","usage":{"input_tokens":7,"output_tokens":8,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens_details":{"reasoning_tokens":0},"total_tokens":0}}}`),
		[]byte(`{"type":"response.completed","response":{"id":"resp-b","model":"reported-b-duplicate","status":"completed","service_tier":"fast","usage":{"input_tokens":70,"output_tokens":80}}}`),
	}
	for index, payload := range payloads {
		kind := MessageText
		if index%2 == 1 {
			kind = MessageBinary
		}
		message := &Message{Kind: kind, Data: append([]byte(nil), payload...)}
		executionCtx := logging.WithRequestID(context.Background(), "must-not-backfill-missing-construction-correlation")
		if emit := adapter(executionCtx, message); !emit {
			t.Fatalf("Message %d returned emit=false", index)
		}
		if message.Kind != kind || !bytes.Equal(message.Data, payload) {
			t.Fatalf("Message %d changed to kind=%v data=%q", index, message.Kind, message.Data)
		}
	}

	turns := sink.snapshot()
	if len(turns) != 3 {
		t.Fatalf("recorded Turns = %+v, want only three independently valid completions", turns)
	}
	wantIDs := []string{"resp-a", "resp-b", "resp-b"}
	wantModels := []string{"reported-a", "reported-b", "reported-b-duplicate"}
	wantCounts := [][2]int64{{0, 0}, {7, 8}, {70, 80}}
	wantTiers := []*string{stringPointer("priority"), nil, stringPointer("fast")}
	for index, turn := range turns {
		native := turn.Usage.(usage.OpenAIUsage)
		if turn.RequestID != "" || turn.ResponseID != wantIDs[index] || turn.Model != wantModels[index] ||
			turn.Transport != usage.TransportWebSocket || turn.TurnIndex != index ||
			!reflect.DeepEqual(turn.OpenAIServiceTier, wantTiers[index]) ||
			native.InputTokens != wantCounts[index][0] || native.OutputTokens != wantCounts[index][1] {
			t.Errorf("Turn %d = %+v usage=%+v", index, turn, native)
		}
	}
	missing := turns[0].Usage.(usage.OpenAIUsage)
	if missing.CachedTokens != nil || missing.CacheWriteTokens != nil || missing.ReasoningTokens != nil || missing.TotalTokens != nil {
		t.Errorf("omitted/null optional counts = %+v, want nil", missing)
	}
	reportedZero := turns[1].Usage.(usage.OpenAIUsage)
	if reportedZero.CachedTokens == nil || reportedZero.CacheWriteTokens == nil || reportedZero.ReasoningTokens == nil || reportedZero.TotalTokens == nil {
		t.Errorf("reported zero optional counts = %+v, want non-nil pointers", reportedZero)
	}
}

func TestOpenAIUsageMeterAdvancesDuplicateWebSocketSubmissionOrdinalWhenSinkDrops(t *testing.T) {
	sink := &dropFirstUsageSink{}
	adapter := enabledOpenAIUsageWSServer(context.Background(), sink)
	payload := []byte(`{"type":"response.completed","response":{"id":"resp-duplicate","model":"reported","status":"completed","usage":{"input_tokens":1,"output_tokens":2}}}`)

	for range 2 {
		message := &Message{Kind: MessageText, Data: append([]byte(nil), payload...)}
		if emit := adapter(context.Background(), message); !emit || message.Kind != MessageText || !bytes.Equal(message.Data, payload) {
			t.Fatalf("TransformServerMessage() = emit:%t Message:%+v, want true and exact input", emit, message)
		}
	}

	turns := sink.kept.snapshot()
	if sink.calls != 2 {
		t.Fatalf("Sink.Record calls = %d, want one per qualifying duplicate", sink.calls)
	}
	if len(turns) != 1 || turns[0].ResponseID != "resp-duplicate" || turns[0].TurnIndex != 1 || turns[0].Transport != usage.TransportWebSocket {
		t.Fatalf("retained Turns = %+v, want second duplicate submission at ordinal one", turns)
	}
}

type lastUsageSink struct {
	calls int
	last  usage.Turn
}

func (s *lastUsageSink) Record(turn usage.Turn) {
	s.calls++
	s.last = turn
}

func TestOpenAIUsageMeterHandlesSustainedWebSocketTurnsWithoutHistoryDependence(t *testing.T) {
	const completions = 4096
	sink := &lastUsageSink{}
	adapter := enabledOpenAIUsageWSServer(context.Background(), sink)
	payload := []byte(`{"type":"response.completed","response":{"id":"resp-repeated","model":"reported","status":"completed","usage":{"input_tokens":1,"output_tokens":2}}}`)
	for index := range completions {
		message := &Message{Kind: MessageBinary, Data: append([]byte(nil), payload...)}
		if emit := adapter(context.Background(), message); !emit || message.Kind != MessageBinary || !bytes.Equal(message.Data, payload) {
			t.Fatalf("completion %d did not pass through exactly", index)
		}
	}
	if sink.calls != completions || sink.last.ResponseID != "resp-repeated" || sink.last.TurnIndex != completions-1 || sink.last.Transport != usage.TransportWebSocket {
		t.Fatalf("sustained submissions = calls:%d last:%+v", sink.calls, sink.last)
	}
}

func TestOpenAIUsageMeterRecordsRecordedBufferedCompletionWithoutChangingBody(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("testdata", "usage", "openai-responses-buffered.recorded.json"))
	if err != nil {
		t.Fatal(err)
	}
	sink := &memoryUsageSink{}
	ctx := logging.WithRequestID(context.Background(), "inbound-correlation")
	chain := enabledOpenAIUsageHTTP(ctx, sink)
	before := time.Now()

	got, err := chain.RunBuffered(t.Context(), bytes.Clone(fixture))
	if err != nil || !bytes.Equal(got, fixture) {
		t.Fatalf("buffered payload = %q, %v; want %q", got, err, fixture)
	}
	turns := sink.snapshot()
	if len(turns) != 1 {
		t.Fatalf("recorded Turns = %d, want 1", len(turns))
	}
	turn := turns[0]
	if turn.OpenAIServiceTier != nil {
		t.Errorf("recorded fixture OpenAIServiceTier = %q, want unavailable", *turn.OpenAIServiceTier)
	}
	after := time.Now()
	if turn.At.Before(before) || turn.At.After(after) || turn.RequestID != "inbound-correlation" || turn.ResponseID != "resp_redacted_recorded_buffered" ||
		turn.Model != "gpt-5.6-sol" || turn.Transport != usage.TransportBuffered || turn.TurnIndex != 0 {
		t.Errorf("Turn envelope = %+v", turn)
	}
	native, ok := turn.Usage.(usage.OpenAIUsage)
	if !ok {
		t.Fatalf("Usage = %T, want usage.OpenAIUsage", turn.Usage)
	}
	if native.InputTokens != 12 || native.OutputTokens != 6 || pointerValue(native.CachedTokens) != 0 ||
		pointerValue(native.CacheWriteTokens) != 0 || pointerValue(native.ReasoningTokens) != 0 ||
		pointerValue(native.TotalTokens) != 18 {
		t.Errorf("native usage = %+v", native)
	}
}

func TestOpenAIUsageMeterPreservesMissingOptionalCountsAndReportedZero(t *testing.T) {
	bodies := [][]byte{
		[]byte(`{"id":"resp-null","model":"reported","status":"completed","usage":{"input_tokens":0,"output_tokens":0,"input_tokens_details":{"cached_tokens":null},"output_tokens_details":null,"total_tokens":null}}`),
		[]byte(`{"id":"resp-zero","model":"reported","status":"completed","usage":{"input_tokens":1,"output_tokens":2,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens_details":{"reasoning_tokens":0},"total_tokens":0}}`),
	}
	turns := observeSyntheticOpenAICompletions(t, syntheticOpenAITransportCase{transport: usage.TransportBuffered}, 2, bodies...)
	if turns[0].RequestID != "" {
		t.Fatalf("unexpected request correlation: %q", turns[0].RequestID)
	}
	missing := turns[0].Usage.(usage.OpenAIUsage)
	if missing.CachedTokens != nil || missing.CacheWriteTokens != nil || missing.ReasoningTokens != nil || missing.TotalTokens != nil {
		t.Errorf("missing/null optionals = %+v, want nil", missing)
	}
	reported := turns[1].Usage.(usage.OpenAIUsage)
	if reported.CachedTokens == nil || reported.CacheWriteTokens == nil || reported.ReasoningTokens == nil || reported.TotalTokens == nil {
		t.Errorf("reported zeros = %+v, want non-nil pointers", reported)
	}
}

func TestOpenAIUsageMeterDeclinesInvalidAndIncompleteCandidatesWithoutErrorOrMutation(t *testing.T) {
	tests := map[string]string{
		"malformed":           `{"id":`,
		"wrong object type":   `[]`,
		"missing id":          `{"model":"m","status":"completed","usage":{"input_tokens":1,"output_tokens":2}}`,
		"empty model":         `{"id":"r","model":"","status":"completed","usage":{"input_tokens":1,"output_tokens":2}}`,
		"incomplete":          `{"id":"r","model":"m","status":"incomplete","usage":{"input_tokens":1,"output_tokens":2}}`,
		"missing required":    `{"id":"r","model":"m","status":"completed","usage":{"output_tokens":2}}`,
		"null required":       `{"id":"r","model":"m","status":"completed","usage":{"input_tokens":null,"output_tokens":2}}`,
		"wrong required type": `{"id":"r","model":"m","status":"completed","usage":{"input_tokens":"1","output_tokens":2}}`,
		"fractional required": `{"id":"r","model":"m","status":"completed","usage":{"input_tokens":1.0,"output_tokens":2}}`,
		"negative required":   `{"id":"r","model":"m","status":"completed","usage":{"input_tokens":-1,"output_tokens":2}}`,
		"overflow required":   `{"id":"r","model":"m","status":"completed","usage":{"input_tokens":9223372036854775808,"output_tokens":2}}`,
		"wrong optional type": `{"id":"r","model":"m","status":"completed","usage":{"input_tokens":1,"output_tokens":2,"total_tokens":"3"}}`,
		"negative optional":   `{"id":"r","model":"m","status":"completed","usage":{"input_tokens":1,"output_tokens":2,"input_tokens_details":{"cached_tokens":-1}}}`,
		"overflow optional":   `{"id":"r","model":"m","status":"completed","usage":{"input_tokens":1,"output_tokens":2,"output_tokens_details":{"reasoning_tokens":9223372036854775808}}}`,
		"wrong detail object": `{"id":"r","model":"m","status":"completed","usage":{"input_tokens":1,"output_tokens":2,"input_tokens_details":[]}}`,
	}
	for name, literal := range tests {
		t.Run(name, func(t *testing.T) {
			observeSyntheticOpenAICompletions(t, syntheticOpenAITransportCase{transport: usage.TransportBuffered}, 0, []byte(literal))
		})
	}
}

func TestOpenAIUsageMeterDoesNotAddCrossFieldArithmeticValidation(t *testing.T) {
	response := []byte(`{"id":"resp-native","model":"reported","status":"completed","usage":{"input_tokens":1,"input_tokens_details":{"cached_tokens":8,"cache_write_tokens":9},"output_tokens":2,"output_tokens_details":{"reasoning_tokens":7},"total_tokens":1}}`)
	for _, transport := range syntheticOpenAITransportCases() {
		t.Run(transport.name, func(t *testing.T) {
			observeSyntheticOpenAICompletions(t, transport, 1, response)
		})
	}
}

func TestCanonicalRegistryKeepsUsageMeterExactLastWithOpenAIStreamingHooksActive(t *testing.T) {
	withoutSink := CanonicalRegistry(nil, nil)
	if len(withoutSink) == 0 || withoutSink[len(withoutSink)-1].Name != "usage-meter" || withoutSink[len(withoutSink)-1].Enabled {
		t.Fatalf("CanonicalRegistry(nil, nil) = %+v, want disabled usage-meter last", withoutSink)
	}
	sink := &memoryUsageSink{}
	withSink := CanonicalRegistry(sink, nil)
	registration := withSink[len(withSink)-1]
	if registration.Name != "usage-meter" || registration.Enabled {
		t.Fatalf("usage registration = %+v", registration)
	}
	ctx := t.Context()
	for hasSink, registry := range map[bool]Registry{false: withoutSink, true: withSink} {
		registry[len(registry)-1].Enabled = true
		for _, ep := range []endpoint.HTTPForward{endpoint.AnthropicMessages(), endpoint.OpenAIResponsesHTTP(), endpoint.AnthropicCountTokens(), endpoint.OpenAIChatCompletions(), endpoint.GoogleInteractions()} {
			chain := registry.BindHTTP(ep).NewChain(ctx)
			want := hasSink && (ep == endpoint.AnthropicMessages() || ep == endpoint.OpenAIResponsesHTTP())
			if chain.HasBufferedTransformer() != want || (chain.StreamAdapter(ctx, nil) != nil) != want || chain.WSServerAdapter(ctx, nil) != nil || chain.WSClientAdapter(ctx, nil) != nil {
				t.Errorf("%s: want buffered and SSE only = %v", ep.Upstream(), want)
			}
		}
		chain := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx)
		if chain.HasBufferedTransformer() || chain.StreamAdapter(ctx, nil) != nil || chain.WSClientAdapter(ctx, nil) != nil || (chain.WSServerAdapter(ctx, nil) != nil) != hasSink {
			t.Errorf("WebSocket: want server hook only = %v", hasSink)
		}
	}
}

func TestUsageMeterBindsResponsesOnlyThroughObserverSlots(t *testing.T) {
	registry := enabledUsageRegistry(&memoryUsageSink{})
	registration := &registry[len(registry)-1]
	ctx := t.Context()
	if registration.ResponsesHTTP == nil {
		t.Fatal("Usage meter has no typed Responses HTTP factory")
	}
	http := registration.ResponsesHTTP(ctx)
	if http.RewriteRequestModel != nil || http.ObserveRequestedModel == nil || http.ObserveCompletion == nil {
		t.Error("Responses HTTP meter must observe only Requested model and completed usage")
	}
	if registration.ResponsesWS == nil {
		t.Fatal("Usage meter has no typed Responses WebSocket factory")
	}
	ws := registration.ResponsesWS(ctx)
	if ws.RewriteCreationModel != nil || ws.ObserveCompletion == nil {
		t.Error("Responses WebSocket meter must observe only completed usage")
	}

	// Removing the two slots must not uncover a second, legacy meter.
	registration.ResponsesHTTP = nil
	registration.ResponsesWS = nil
	request := registry.BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx)
	session := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx)
	if request.HasBufferedTransformer() || request.StreamAdapter(ctx, nil) != nil || session.WSServerAdapter(ctx, nil) != nil {
		t.Error("Responses observations still active without typed factories")
	}
}

type syntheticOpenAITransportCase struct {
	name      string
	transport usage.Transport
	kind      MessageKind
}

func syntheticOpenAITransportCases() []syntheticOpenAITransportCase {
	return []syntheticOpenAITransportCase{
		{name: "buffered", transport: usage.TransportBuffered},
		{name: "SSE", transport: usage.TransportSSE},
		{name: "WebSocket text", transport: usage.TransportWebSocket, kind: MessageText},
		{name: "WebSocket binary", transport: usage.TransportWebSocket, kind: MessageBinary},
	}
}

func TestOpenAIUsageMeterServiceTierEvidenceMatrixAcrossTransports(t *testing.T) {
	// These synthetic member literals exercise the provider contract; recorded
	// Copilot fixtures remain unchanged and continue to represent absent evidence.
	tests := []struct {
		name    string
		members []byte
		want    *string
	}{
		{name: "absent"},
		{name: "null", members: []byte(`"service_tier":null,`)},
		{name: "empty", members: []byte(`"service_tier":"",`), want: stringPointer("")},
		{name: "known default", members: []byte(`"service_tier":"default",`), want: stringPointer("default")},
		{name: "known priority", members: []byte(`"service_tier":"priority",`), want: stringPointer("priority")},
		{name: "future", members: []byte(`"service_tier":"turbo-next",`), want: stringPointer("turbo-next")},
		{name: "whitespace control NUL and Unicode", members: []byte(`"service_tier":"  \t\u0000雪\n  ",`), want: stringPointer("  \t\x00雪\n  ")},
		{name: "escaped string", members: []byte(`"service_tier":"\u0070riority\/x",`), want: stringPointer("priority/x")},
		{name: "escaped exact key", members: []byte(`"\u0073ervice_tier":"fast",`), want: stringPointer("fast")},
		{name: "nested and differently cased only", members: []byte(`"metadata":{"service_tier":"nested"},"Service_Tier":"cased",`)},
		{name: "number", members: []byte(`"service_tier":42,`)},
		{name: "boolean", members: []byte(`"service_tier":true,`)},
		{name: "array", members: []byte(`"service_tier":["priority"],`)},
		{name: "object", members: []byte(`"service_tier":{"value":"priority"},`)},
		{name: "identical duplicate", members: []byte(`"service_tier":"priority","service_tier":"priority",`)},
		{name: "conflicting duplicate", members: []byte(`"service_tier":"priority","service_tier":"default",`)},
		{name: "escaped equivalent duplicate", members: []byte(`"service_tier":"priority","\u0073ervice_tier":"priority",`)},
		{name: "invalid UTF-8", members: []byte("\"service_tier\":\"bad-\xff\",")},
		{name: "lone high surrogate", members: []byte(`"service_tier":"\uD800",`)},
		{name: "lone low surrogate", members: []byte(`"service_tier":"\uDC00",`)},
		{name: "valid surrogate pair", members: []byte(`"service_tier":"\uD83D\uDE80",`), want: stringPointer("🚀")},
		{name: "genuine literal replacement character", members: []byte(`"service_tier":"�",`), want: stringPointer("�")},
		{name: "genuine escaped replacement character", members: []byte(`"service_tier":"\uFFFD",`), want: stringPointer("�")},
		{name: "literal backslash-u text", members: []byte(`"service_tier":"\\uD800",`), want: stringPointer(`\uD800`)},
		{name: "unrelated lone surrogate", members: []byte(`"service_tier":"priority","unrelated":"\uD800",`), want: stringPointer("priority")},
		{name: "unrelated invalid UTF-8", members: []byte("\"service_tier\":\"priority\",\"unrelated\":\"\xff\","), want: stringPointer("priority")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			response := syntheticOpenAIResponse(tc.members)
			for _, transport := range syntheticOpenAITransportCases() {
				t.Run(transport.name, func(t *testing.T) {
					turn := observeSyntheticOpenAICompletions(t, transport, 1, response)[0]
					if !reflect.DeepEqual(turn.OpenAIServiceTier, tc.want) {
						t.Errorf("OpenAIServiceTier = %v, want %v", turn.OpenAIServiceTier, tc.want)
					}
					native := turn.Usage.(usage.OpenAIUsage)
					if native.InputTokens != 1 || native.OutputTokens != 2 {
						t.Errorf("malformed optional evidence changed native usage: %+v", native)
					}
				})
			}
		})
	}
}

func TestOpenAIUsageMeterIgnoresEarlierEventTierEvidence(t *testing.T) {
	// Synthetic earlier-event literals prove that only the completed Response is
	// evidence; no recorded fixture is augmented with a tier.
	t.Run("SSE", func(t *testing.T) {
		sink := &memoryUsageSink{}
		adapter := enabledOpenAIUsageStream(context.Background(), sink)
		frames := []sse.Frame{
			{
				Type: "response.created",
				Raw:  []byte("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"service_tier\":\"priority\"}}\n\n"),
			},
			{
				Type: "response.completed",
				Raw:  []byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-tier\",\"model\":\"reported\",\"status\":\"completed\",\"usage\":{\"input_tokens\":1,\"output_tokens\":2}}}\n\n"),
			},
		}
		for _, frame := range frames {
			want := sse.Frame{Type: frame.Type, Raw: bytes.Clone(frame.Raw)}
			if got := adapter.Transform(context.Background(), frame); !reflect.DeepEqual(got, []sse.Frame{want}) {
				t.Fatalf("frame changed: got=%#v want=%#v", got, want)
			}
			clear(frame.Raw)
		}
		turns := sink.snapshot()
		if len(turns) != 1 || turns[0].OpenAIServiceTier != nil {
			t.Fatalf("Turns = %+v, want completion-local unavailable tier", turns)
		}
	})

	t.Run("WebSocket", func(t *testing.T) {
		sink := &memoryUsageSink{}
		adapter := enabledOpenAIUsageWSServer(context.Background(), sink)
		messages := []Message{
			{Kind: MessageText, Data: []byte(`{"type":"response.created","response":{"service_tier":"priority"}}`)},
			{Kind: MessageBinary, Data: syntheticOpenAICompletedEvent(syntheticOpenAIResponse(nil))},
		}
		for index := range messages {
			message := &messages[index]
			wantKind, wantData := message.Kind, bytes.Clone(message.Data)
			if emit := adapter(context.Background(), message); !emit || message.Kind != wantKind || !bytes.Equal(message.Data, wantData) {
				t.Fatalf("Message %d changed: emit=%t got=%+v want kind=%v data=%q", index, emit, message, wantKind, wantData)
			}
			clear(message.Data)
		}
		turns := sink.snapshot()
		if len(turns) != 1 || turns[0].OpenAIServiceTier != nil {
			t.Fatalf("Turns = %+v, want completion-local unavailable tier", turns)
		}
	})
}

func TestOpenAIUsageMeterOwnsTierEvidenceAcrossInputReuseAndLaterCompletions(t *testing.T) {
	// Synthetic completions deliberately transition from present to absent tier
	// evidence while each submitted transport buffer is cleared after observation.
	first := syntheticOpenAIResponse([]byte(`"service_tier":"priority",`))
	second := syntheticOpenAIResponse(nil)
	for _, transport := range syntheticOpenAITransportCases() {
		t.Run(transport.name, func(t *testing.T) {
			turns := observeSyntheticOpenAICompletions(t, transport, 2, first, second)
			if len(turns) != 2 || turns[0].OpenAIServiceTier == nil || *turns[0].OpenAIServiceTier != "priority" ||
				turns[1].OpenAIServiceTier != nil || turns[0].TurnIndex != 0 || turns[1].TurnIndex != 1 {
				t.Fatalf("immutable completion evidence = %+v", turns)
			}
		})
	}
}

func syntheticOpenAIResponse(members []byte) []byte {
	response := append([]byte(`{"id":"resp-tier","model":"reported","status":"completed",`), members...)
	return append(response, []byte(`"usage":{"input_tokens":1,"output_tokens":2}}`)...)
}

func syntheticOpenAICompletedEvent(response []byte) []byte {
	payload := append([]byte(`{"type":"response.completed","response":`), response...)
	return append(payload, '}')
}

func observeSyntheticOpenAICompletions(t *testing.T, transport syntheticOpenAITransportCase, wantTurns int, responses ...[]byte) []usage.Turn {
	t.Helper()
	sink := &memoryUsageSink{}
	ctx := context.Background()
	var observe func([]byte)
	switch transport.transport {
	case usage.TransportBuffered:
		chain := enabledOpenAIUsageHTTP(ctx, sink)
		observe = func(response []byte) {
			input, want := bytes.Clone(response), bytes.Clone(response)
			got, err := chain.RunBuffered(ctx, input)
			if err != nil || !bytes.Equal(got, want) || &got[0] != &input[0] {
				t.Fatalf("buffered completion changed: got=%q want=%q err=%v", got, want, err)
			}
			clear(input)
		}
	case usage.TransportSSE:
		stream := enabledOpenAIUsageStream(ctx, sink)
		observe = func(response []byte) {
			payload := syntheticOpenAICompletedEvent(response)
			frame := sse.Frame{Type: "response.completed", Raw: append(append([]byte("event: response.completed\ndata: "), payload...), '\n', '\n')}
			want := sse.Frame{Type: frame.Type, Raw: bytes.Clone(frame.Raw)}
			if got := stream.Transform(ctx, frame); !reflect.DeepEqual(got, []sse.Frame{want}) || &got[0].Raw[0] != &frame.Raw[0] {
				t.Fatalf("SSE completion changed: got=%#v want=%#v", got, want)
			}
			clear(frame.Raw)
		}
	case usage.TransportWebSocket:
		server := enabledOpenAIUsageWSServer(ctx, sink)
		observe = func(response []byte) {
			input := bytes.Clone(syntheticOpenAICompletedEvent(response))
			message := &Message{Kind: transport.kind, Data: input}
			want := bytes.Clone(input)
			if emit := server(ctx, message); !emit || message.Kind != transport.kind || !bytes.Equal(message.Data, want) || &message.Data[0] != &input[0] {
				t.Fatalf("WebSocket completion changed: emit=%t message=%+v want kind=%v data=%q", emit, message, transport.kind, want)
			}
			clear(input)
		}
	default:
		t.Fatalf("unsupported synthetic transport %q", transport.transport)
		return nil
	}

	for _, response := range responses {
		observe(response)
	}

	turns := sink.snapshot()
	if len(turns) != wantTurns {
		t.Fatalf("Turns = %+v, want %d", turns, wantTurns)
	}
	for index, turn := range turns {
		if turn.Transport != transport.transport || turn.TurnIndex != index {
			t.Fatalf("Turn %d = %+v, want transport %s and ordinal %d", index, turn, transport.transport, index)
		}
	}
	return turns
}

func pointerValue(value *int64) int64 {
	if value == nil {
		return -1
	}
	return *value
}
