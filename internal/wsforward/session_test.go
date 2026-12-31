package wsforward

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/identity"
	"github.com/ningw42/copilotd/internal/logging"
	"github.com/ningw42/copilotd/internal/protocol/responses"
	"github.com/ningw42/copilotd/internal/requestsummary"
	"github.com/ningw42/copilotd/internal/shim"
	"github.com/ningw42/copilotd/internal/shimregistry"
)

const (
	creation   = `{"type":"response.create","model":"m"}`
	completion = `{"type":"response.completed","response":{"id":"r","status":"completed","model":"reported","usage":{"input_tokens":1,"output_tokens":2}}}`
)

func wsRegistry(name string, build func(context.Context) responses.WSHooks) shim.Registry {
	return shim.Registry{{Name: name, Enabled: true, ResponsesWS: build}}
}

func TestMonitoredClientMessagePanicReachesExistingRecoveryBoundary(t *testing.T) {
	clock := newWebSocketMonitorClock()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, summary := requestsummary.Begin(context.Background(), telemetryStreamObserver{})
	registry := wsRegistry("monitored-panic", func(context.Context) responses.WSHooks {
		return responses.WSHooks{RewriteCreationModel: func(string) (string, bool) {
			clock.Advance(time.Second)
			panic("private panic")
		}}
	})
	chain := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx)
	adapter := chain.WSClientAdapter(ctx, shim.NewMonitor(logger, time.Second, shim.WithClock(clock)))
	if err := invokeHook(func() { adapter.RewriteCreationModel(shim.MessageText, []byte(creation)) }); err == nil {
		t.Fatal("hook panic did not reach the pump")
	}
	publication := summary.Finish(requestsummary.ResponseResult{})
	wantOverruns := slog.Int(logging.HookOverrunsKey, 1)
	foundOverruns := false
	for _, attr := range publication.Attrs {
		if attr.Key == logging.HookOverrunsKey {
			foundOverruns = true
			if !attr.Equal(wantOverruns) {
				t.Fatalf("Hook overrun attribute = %#v, want %#v", attr, wantOverruns)
			}
		}
	}
	if !foundOverruns {
		t.Fatalf("publication attributes = %#v, want %#v", publication.Attrs, wantOverruns)
	}
}

func TestProxyClientMessageShimPanicClosesBothSidesWith1011AndRecordsError(t *testing.T) {
	observed := &recordingWsMetrics{}
	upstreamClosed := make(chan websocket.StatusCode, 1)
	registry := wsRegistry("panicking-client-message", func(context.Context) responses.WSHooks {
		return responses.WSHooks{RewriteCreationModel: func(string) (string, bool) { panic("boom") }}
	})
	client, sessionDone, cleanup := startSessionWithRegistryAndMetrics(t, 1<<20, time.Second, registry, WsMetrics{SessionTerminal: observed}, func(conn *websocket.Conn) {
		_, _, err := conn.Read(context.Background())
		upstreamClosed <- websocket.CloseStatus(err)
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := client.Write(ctx, websocket.MessageText, []byte(creation)); err != nil {
		t.Fatalf("write panic trigger: %v", err)
	}
	_, _, err := client.Read(ctx)
	if got := websocket.CloseStatus(err); got != websocket.StatusInternalError {
		t.Fatalf("client close status = %v, want 1011 (err: %v)", got, err)
	}
	select {
	case got := <-upstreamClosed:
		if got != websocket.StatusInternalError {
			t.Errorf("upstream close status = %v, want 1011", got)
		}
	case <-ctx.Done():
		t.Fatal("upstream did not receive 1011 after client-message shim panic")
	}
	select {
	case <-sessionDone:
	case <-ctx.Done():
		t.Fatal("session did not stop after client-message shim panic")
	}
	_, terminals := observed.snapshot()
	if len(terminals) != 1 || terminals[0] != SessionError {
		t.Errorf("session terminals = %v, want [error]", terminals)
	}
}

func TestProxyServerMessageShimPanicClosesBothSidesWith1011AndRecordsError(t *testing.T) {
	observed := &recordingWsMetrics{}
	upstreamClosed := make(chan websocket.StatusCode, 1)
	registry := wsRegistry("panicking-server-message", func(context.Context) responses.WSHooks {
		return responses.WSHooks{ObserveCompletion: func(responses.Completion) { panic("boom") }}
	})
	client, sessionDone, cleanup := startSessionWithRegistryAndMetrics(t, 1<<20, time.Second, registry, WsMetrics{SessionTerminal: observed}, func(conn *websocket.Conn) {
		if err := conn.Write(context.Background(), websocket.MessageBinary, []byte(completion)); err != nil {
			upstreamClosed <- websocket.CloseStatus(err)
			return
		}
		_, _, err := conn.Read(context.Background())
		upstreamClosed <- websocket.CloseStatus(err)
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, _, err := client.Read(ctx)
	if got := websocket.CloseStatus(err); got != websocket.StatusInternalError {
		t.Fatalf("client close status = %v, want 1011 (err: %v)", got, err)
	}
	select {
	case got := <-upstreamClosed:
		if got != websocket.StatusInternalError {
			t.Errorf("upstream close status = %v, want 1011", got)
		}
	case <-ctx.Done():
		t.Fatal("upstream did not receive 1011 after server-message shim panic")
	}
	select {
	case <-sessionDone:
	case <-ctx.Done():
		t.Fatal("session did not stop after server-message shim panic")
	}
	_, terminals := observed.snapshot()
	if len(terminals) != 1 || terminals[0] != SessionError {
		t.Errorf("session terminals = %v, want [error]", terminals)
	}
}

func TestProxyPreservesResponsesMessagesWithChangingItemIDs(t *testing.T) {
	observed := &recordingWsMetrics{}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	messages := []struct {
		kind websocket.MessageType
		data string
	}{
		{websocket.MessageText, `{"type":`},
		{websocket.MessageText, ` { "type" : "vendor.metadata", "opaque" : [ 1 ] } `},
		{websocket.MessageText, `{"type":"response.output_item.added","output_index":0,"item":{"id":"id-added"}}`},
		{websocket.MessageBinary, `{"type":"response.output_text.delta","output_index":0,"item_id":"id-delta","delta":"hello"}`},
		{websocket.MessageText, `{"type":"response.output_item.done","output_index":0,"item":{"id":"id-done"}}`},
		{websocket.MessageText, `{"type":"response.completed","response":{"output":[{"id":"id-terminal"}]}}`},
	}
	registry := shimregistry.Canonical(nil, nil)
	client, sessionDone, cleanup := startSessionWithRegistryAndMetrics(t, 1<<20, time.Second, registry, WsMetrics{SessionTerminal: observed}, func(conn *websocket.Conn) {
		for _, msg := range messages {
			if err := conn.Write(ctx, msg.kind, []byte(msg.data)); err != nil {
				return
			}
		}
		_ = conn.Close(websocket.StatusNormalClosure, "done")
	})
	defer cleanup()

	for index, want := range messages {
		kind, got, err := client.Read(ctx)
		if err != nil {
			t.Fatalf("read server Message %d: %v", index, err)
		}
		if kind != want.kind || string(got) != want.data {
			t.Errorf("server Message %d = (%v, %q), want (%v, %q)", index, kind, got, want.kind, want.data)
		}
	}
	_, _, err := client.Read(ctx)
	if got := websocket.CloseStatus(err); got != websocket.StatusNormalClosure {
		t.Fatalf("client close status = %v, want 1000 rather than 1011 (err: %v)", got, err)
	}
	select {
	case <-sessionDone:
	case <-time.After(time.Second):
		t.Fatal("session did not stop after normal upstream close")
	}
	_, terminals := observed.snapshot()
	if len(terminals) != 1 || terminals[0] != SessionUpstreamClosed {
		t.Errorf("session terminals = %v, want [upstream_closed] and no SessionError", terminals)
	}
}

func TestProxySharesSynchronizedShimStateAcrossConcurrentDirectionsAndTurns(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	registry := wsRegistry("session-state", func(context.Context) responses.WSHooks {
		// Serial execution or separate instances would time out at the rendezvous.
		ids := make(chan string)
		return responses.WSHooks{
			RewriteCreationModel: func(string) (string, bool) {
				select {
				case id := <-ids:
					return id, true
				case <-ctx.Done():
					return "", false
				}
			},
			ObserveCompletion: func(c responses.Completion) {
				select {
				case ids <- c.ResponseID:
				case <-ctx.Done():
				}
			},
		}
	})
	ids := []string{"first", "second"}
	event := func(id string) string { return strings.Replace(completion, `"r"`, `"`+id+`"`, 1) }
	client, _, cleanup := startSessionWithRegistry(t, 1<<20, time.Second, registry, func(conn *websocket.Conn) {
		for _, id := range ids {
			if err := conn.Write(ctx, websocket.MessageText, []byte(event(id))); err != nil {
				return
			}
			kind, data, err := conn.Read(ctx)
			if err != nil || conn.Write(ctx, kind, data) != nil {
				return
			}
		}
		_ = conn.Close(websocket.StatusNormalClosure, "done")
	})
	defer cleanup()
	for _, id := range ids {
		if err := client.Write(ctx, websocket.MessageText, []byte(creation)); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{event(id), `{"type":"response.create","model":"` + id + `"}`} {
			kind, got, err := client.Read(ctx)
			if err != nil || kind != websocket.MessageText || string(got) != want {
				t.Fatalf("received (%v, %q, %v), want Text %q", kind, got, err, want)
			}
		}
	}
}

func TestProxySnapshotsRegistryAndBuildsFreshContextualChainPerSession(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept upstream WebSocket: %v", err)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		if err := conn.Write(context.Background(), websocket.MessageBinary, []byte("server-origin")); err != nil {
			return
		}
		kind, data, err := conn.Read(context.Background())
		if err != nil {
			return
		}
		if err := conn.Write(context.Background(), kind, data); err != nil {
			return
		}
		_ = conn.Close(websocket.StatusNormalClosure, "done")
	}))
	defer upstream.Close()

	var instanceCount atomic.Int64
	registry := wsRegistry("session-state", func(ctx context.Context) responses.WSHooks {
		instance := instanceCount.Add(1)
		requestID, _ := logging.RequestIDFrom(ctx)
		messageCount := 0
		return responses.WSHooks{RewriteCreationModel: func(string) (string, bool) {
			messageCount++
			return fmt.Sprintf("instance=%d message=%d request=%s", instance, messageCount, requestID), true
		}}
	})
	provider := identity.NewStatic(identity.Credential{BaseURL: upstream.URL, Token: "copilot-token"}, true)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	proxy := New(
		newTestCaller(provider, logger),
		time.Second,
		time.Second,
		1<<20,
		registry,
		logger,
		logger,
		0,
		WsMetrics{},
	)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := proxy.Shutdown(ctx); err != nil {
			t.Errorf("shutdown proxy: %v", err)
		}
	}()
	registry[0].ResponsesWS = func(context.Context) responses.WSHooks {
		panic("mutated caller registry")
	}

	handlerDone := make(chan struct{}, 2)
	handler := proxy.Handler(endpoint.OpenAIResponsesWS())
	downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := logging.WithRequestID(r.Context(), "request-99")
		handler.ServeHTTP(w, r.WithContext(ctx))
		handlerDone <- struct{}{}
	}))
	defer downstream.Close()
	clientURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/openai/v1/responses"

	for session := int64(1); session <= 2; session++ {
		client, response, err := websocket.Dial(context.Background(), clientURL, nil)
		if err != nil {
			if response != nil && response.Body != nil {
				_ = response.Body.Close()
			}
			t.Fatalf("dial session %d: %v", session, err)
		}
		kind, data, err := client.Read(context.Background())
		if err != nil {
			t.Fatalf("read server-origin message for session %d: %v", session, err)
		}
		if kind != websocket.MessageBinary || !bytes.Equal(data, []byte("server-origin")) {
			t.Errorf("server-origin message for session %d = (%v, %q), want (binary, server-origin)", session, kind, data)
		}
		if err := client.Write(context.Background(), websocket.MessageText, []byte(creation)); err != nil {
			t.Fatalf("write session %d client message: %v", session, err)
		}
		kind, data, err = client.Read(context.Background())
		if err != nil {
			t.Fatalf("read session %d echoed message: %v", session, err)
		}
		want := fmt.Sprintf(`{"type":"response.create","model":"instance=%d message=1 request=request-99"}`, session)
		if kind != websocket.MessageText || string(data) != want {
			t.Errorf("session %d echoed message = (%v, %q), want (text, %q)", session, kind, data, want)
		}
		_, _, _ = client.Read(context.Background())
		_ = client.CloseNow()
		select {
		case <-handlerDone:
		case <-time.After(time.Second):
			t.Fatalf("session %d handler did not finish", session)
		}
	}
}

func TestProxyShutdownClosesBothPeersDespiteBlockedLookupAndWinsOverLatePanic(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	observed := &recordingWsMetrics{}
	registry := wsRegistry("blocking-lookup", func(context.Context) responses.WSHooks {
		return responses.WSHooks{RewriteCreationModel: func(string) (string, bool) {
			close(entered)
			<-release
			panic("late hook panic after drain")
		}}
	})
	upstreamClosed := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept upstream WebSocket: %v", err)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		_, _, _ = conn.Read(context.Background())
		close(upstreamClosed)
	}))
	defer upstream.Close()
	provider := identity.NewStatic(identity.Credential{BaseURL: upstream.URL, Token: "copilot-token"}, true)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	proxy := New(
		newTestCaller(provider, logger),
		time.Second,
		time.Second,
		1<<20,
		registry,
		logger,
		logger,
		0,
		WsMetrics{SessionTerminal: observed},
	)
	handlerDone := make(chan struct{})
	downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxy.Handler(endpoint.OpenAIResponsesWS()).ServeHTTP(w, r)
		close(handlerDone)
	}))
	defer downstream.Close()
	clientURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/openai/v1/responses"
	client, response, err := websocket.Dial(context.Background(), clientURL, nil)
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		t.Fatalf("dial downstream WebSocket: %v", err)
	}
	defer func() { _ = client.CloseNow() }()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := client.Write(ctx, websocket.MessageText, []byte(creation)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("lookup did not start")
	}
	shutdownCtx, force := context.WithCancel(ctx)
	defer force()
	shutdown := make(chan error, 1)
	go func() { shutdown <- proxy.Shutdown(shutdownCtx) }()
	if _, _, err := client.Read(ctx); websocket.CloseStatus(err) != websocket.StatusGoingAway {
		t.Fatalf("client close = %v, want 1001", err)
	}
	select {
	case <-upstreamClosed:
	case <-ctx.Done():
		t.Fatal("sibling upstream pump did not unwind")
	}
	force()
	if err := <-shutdown; !errors.Is(err, context.Canceled) {
		t.Errorf("forced shutdown = %v, want canceled", err)
	}
	select {
	case <-handlerDone:
		t.Fatal("handler abandoned a running hook")
	default:
	}
	unblock()
	waitForHandler(t, handlerDone)
	if _, terminals := observed.snapshot(); len(terminals) != 1 || terminals[0] != SessionUpstreamClosed {
		t.Errorf("session terminals = %v, want shutdown rather than error", terminals)
	}
}

func TestProxyClosesOversizeMessageWith1009OnBothSides(t *testing.T) {
	upstreamClosed := make(chan websocket.StatusCode, 1)
	client, _, cleanup := startSession(t, 4, time.Second, func(conn *websocket.Conn) {
		_, _, err := conn.Read(context.Background())
		upstreamClosed <- websocket.CloseStatus(err)
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := client.Write(ctx, websocket.MessageText, []byte("12345")); err != nil {
		t.Fatalf("write oversize message: %v", err)
	}
	_, _, err := client.Read(ctx)
	if got := websocket.CloseStatus(err); got != websocket.StatusMessageTooBig {
		t.Fatalf("client close status = %v, want %v (err: %v)", got, websocket.StatusMessageTooBig, err)
	}

	select {
	case got := <-upstreamClosed:
		if got != websocket.StatusMessageTooBig {
			t.Errorf("upstream close status = %v, want %v", got, websocket.StatusMessageTooBig)
		}
	case <-ctx.Done():
		t.Fatal("upstream did not receive propagated 1009 close")
	}
}

func TestProxyClosesOversizeUpstreamMessageWith1009OnBothSides(t *testing.T) {
	upstreamClosed := make(chan websocket.StatusCode, 1)
	client, _, cleanup := startSession(t, 4, time.Second, func(conn *websocket.Conn) {
		if err := conn.Write(context.Background(), websocket.MessageText, []byte("12345")); err != nil {
			upstreamClosed <- websocket.CloseStatus(err)
			return
		}
		_, _, err := conn.Read(context.Background())
		upstreamClosed <- websocket.CloseStatus(err)
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, _, err := client.Read(ctx)
	if got := websocket.CloseStatus(err); got != websocket.StatusMessageTooBig {
		t.Fatalf("client close status = %v, want %v (err: %v)", got, websocket.StatusMessageTooBig, err)
	}

	select {
	case got := <-upstreamClosed:
		if got != websocket.StatusMessageTooBig {
			t.Errorf("upstream close status = %v, want %v", got, websocket.StatusMessageTooBig)
		}
	case <-ctx.Done():
		t.Fatal("upstream did not receive 1009 for its oversize message")
	}
}

func TestProxyPropagatesClientCloseCodeUpstream(t *testing.T) {
	upstreamClosed := make(chan websocket.StatusCode, 1)
	client, sessionDone, cleanup := startSession(t, 1<<20, time.Second, func(conn *websocket.Conn) {
		_, _, err := conn.Read(context.Background())
		upstreamClosed <- websocket.CloseStatus(err)
	})
	defer cleanup()

	const code websocket.StatusCode = 4001
	if err := client.Close(code, "client done"); err != nil {
		t.Fatalf("close client: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	select {
	case got := <-upstreamClosed:
		if got != code {
			t.Errorf("upstream close status = %v, want %v", got, code)
		}
	case <-ctx.Done():
		t.Fatal("upstream did not receive propagated client close")
	}
	select {
	case <-sessionDone:
	case <-ctx.Done():
		t.Fatal("session did not stop after client close")
	}
}

func TestProxyPropagatesUpstreamCloseCodeToClient(t *testing.T) {
	const code websocket.StatusCode = 4002
	client, sessionDone, cleanup := startSession(t, 1<<20, time.Second, func(conn *websocket.Conn) {
		_ = conn.Close(code, "upstream done")
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, _, err := client.Read(ctx)
	if got := websocket.CloseStatus(err); got != code {
		t.Fatalf("client close status = %v, want %v (err: %v)", got, code, err)
	}
	select {
	case <-sessionDone:
	case <-ctx.Done():
		t.Fatal("session did not stop after upstream close")
	}
}

func TestProxyUses1011ForUpstreamFailureWithoutCloseCode(t *testing.T) {
	client, sessionDone, cleanup := startSession(t, 1<<20, time.Second, func(conn *websocket.Conn) {
		_ = conn.CloseNow()
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, _, err := client.Read(ctx)
	if got := websocket.CloseStatus(err); got != websocket.StatusInternalError {
		t.Fatalf("client close status = %v, want %v (err: %v)", got, websocket.StatusInternalError, err)
	}
	select {
	case <-sessionDone:
	case <-ctx.Done():
		t.Fatal("session did not stop after abrupt upstream failure")
	}
}

func TestProxyUses1011ForUpstreamCloseWithoutStatus(t *testing.T) {
	client, _, cleanup := startSession(t, 1<<20, time.Second, func(conn *websocket.Conn) {
		_ = conn.Close(websocket.StatusNoStatusRcvd, "")
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, _, err := client.Read(ctx)
	if got := websocket.CloseStatus(err); got != websocket.StatusInternalError {
		t.Fatalf("client close status = %v, want %v (err: %v)", got, websocket.StatusInternalError, err)
	}
}

func TestProxyDoesNotApplyWriteTimeoutToWholeSession(t *testing.T) {
	client, _, cleanup := startSession(t, 1<<20, 25*time.Millisecond, func(conn *websocket.Conn) {
		messageType, payload, err := conn.Read(context.Background())
		if err != nil {
			return
		}
		_ = conn.Write(context.Background(), messageType, payload)
	})
	defer cleanup()

	time.Sleep(100 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	want := []byte("still alive")
	if err := client.Write(ctx, websocket.MessageText, want); err != nil {
		t.Fatalf("write after silent interval: %v", err)
	}
	_, got, err := client.Read(ctx)
	if err != nil {
		t.Fatalf("read after silent interval: %v", err)
	}
	if string(got) != string(want) {
		t.Errorf("payload = %q, want %q", got, want)
	}
}

func TestProxyWriteTimeoutTearsDownSlowReaderSession(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	dialer := net.Dialer{Control: slowPeerControl(t)}
	transport := &http.Transport{DialContext: dialer.DialContext}
	t.Cleanup(transport.CloseIdleConnections)
	upstreamClosed := make(chan websocket.StatusCode, 1)
	client, sessionDone, cleanup := startSessionWithRegistryAndMetrics(t, 32<<20, 25*time.Millisecond, nil, WsMetrics{}, func(conn *websocket.Conn) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := conn.Write(ctx, websocket.MessageBinary, make([]byte, 16<<20)); err != nil {
			upstreamClosed <- websocket.CloseStatus(err)
			return
		}
		_, _, err := conn.Read(ctx)
		upstreamClosed <- websocket.CloseStatus(err)
	}, sessionDownstream{
		listener: slowReaderListener{Listener: listener, t: t},
		client:   &http.Client{Transport: transport},
	})
	defer cleanup()
	// Deliberately do not read from client: the proxy's downstream write must
	// hit its per-write deadline and cancel the sibling upstream read.
	_ = client

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	select {
	case got := <-upstreamClosed:
		if got != websocket.StatusInternalError {
			t.Errorf("upstream close status = %v, want %v", got, websocket.StatusInternalError)
		}
	case <-ctx.Done():
		t.Fatal("upstream did not close after downstream write timeout")
	}
	select {
	case <-sessionDone:
	case <-ctx.Done():
		t.Fatal("session did not stop after downstream write timeout")
	}
}

type sessionDownstream struct {
	listener net.Listener
	client   *http.Client
}

func startSession(t *testing.T, maxMessageBytes int64, writeTimeout time.Duration, serveUpstream func(*websocket.Conn)) (*websocket.Conn, <-chan struct{}, func()) {
	t.Helper()
	return startSessionWithRegistry(t, maxMessageBytes, writeTimeout, nil, serveUpstream)
}

func startSessionWithRegistry(t *testing.T, maxMessageBytes int64, writeTimeout time.Duration, registry shim.Registry, serveUpstream func(*websocket.Conn)) (*websocket.Conn, <-chan struct{}, func()) {
	t.Helper()
	return startSessionWithRegistryAndMetrics(t, maxMessageBytes, writeTimeout, registry, WsMetrics{}, serveUpstream)
}

func startSessionWithRegistryAndMetrics(t *testing.T, maxMessageBytes int64, writeTimeout time.Duration, registry shim.Registry, metrics WsMetrics, serveUpstream func(*websocket.Conn), network ...sessionDownstream) (*websocket.Conn, <-chan struct{}, func()) {
	t.Helper()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept upstream WebSocket: %v", err)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		serveUpstream(conn)
	}))

	provider := identity.NewStatic(identity.Credential{
		BaseURL: upstream.URL,
		Token:   "copilot-token",
	}, true)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	proxy := New(
		newTestCaller(provider, logger),
		time.Second,
		writeTimeout,
		maxMessageBytes,
		registry,
		logger,
		logger,
		0,
		metrics,
	)
	sessionDone := make(chan struct{})
	downstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxy.Handler(endpoint.OpenAIResponsesWS()).ServeHTTP(w, r)
		close(sessionDone)
	}))
	var dialOptions *websocket.DialOptions
	if len(network) != 0 {
		_ = downstream.Listener.Close()
		downstream.Listener = network[0].listener
		dialOptions = &websocket.DialOptions{HTTPClient: network[0].client}
	}
	downstream.Start()
	clientURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/openai/v1/responses"
	client, response, err := websocket.Dial(context.Background(), clientURL, dialOptions)
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		downstream.Close()
		upstream.Close()
		t.Fatalf("dial downstream WebSocket: %v", err)
	}

	cleanup := func() {
		_ = client.CloseNow()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := proxy.Shutdown(ctx); err != nil {
			t.Errorf("shutdown proxy: %v", err)
		}
		downstream.Close()
		upstream.Close()
	}
	return client, sessionDone, cleanup
}
