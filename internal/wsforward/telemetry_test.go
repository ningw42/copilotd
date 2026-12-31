package wsforward

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/ningw42/copilotd/internal/config"
	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/identity"
	"github.com/ningw42/copilotd/internal/logging"
	"github.com/ningw42/copilotd/internal/protocol/responses"
	"github.com/ningw42/copilotd/internal/requestsummary"
	"github.com/ningw42/copilotd/internal/shim"
	"github.com/ningw42/copilotd/internal/shim/shimtest"
	"github.com/ningw42/copilotd/internal/sse"
	"github.com/ningw42/copilotd/internal/upstream"
)

type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type websocketMonitorClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*websocketMonitorTimer
}

type websocketMonitorTimer struct {
	clock    *websocketMonitorClock
	deadline time.Time
	callback func()
	active   bool
}

func newWebSocketMonitorClock() *websocketMonitorClock {
	return &websocketMonitorClock{now: time.Unix(3_000, 0)}
}

func (c *websocketMonitorClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *websocketMonitorClock) AfterFunc(d time.Duration, callback func()) shim.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	timer := &websocketMonitorTimer{clock: c, deadline: c.now.Add(d), callback: callback, active: true}
	c.timers = append(c.timers, timer)
	return timer
}

func (c *websocketMonitorClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var callbacks []func()
	for _, timer := range c.timers {
		if timer.active && !timer.deadline.After(c.now) {
			timer.active = false
			callbacks = append(callbacks, timer.callback)
		}
	}
	c.mu.Unlock()
	for _, callback := range callbacks {
		callback()
	}
}

func (t *websocketMonitorTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	wasActive := t.active
	t.active = false
	return wasActive
}

func (t *websocketMonitorTimer) Reset(d time.Duration) bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	wasActive := t.active
	t.deadline = t.clock.now.Add(d)
	t.active = true
	return wasActive
}

type monitoredBidirectionalShim struct {
	clock *websocketMonitorClock

	mu                sync.Mutex
	executionHadScope bool
	clientInvocations int
	serverInvocations int
}

func (s *monitoredBidirectionalShim) TransformClientMessage(ctx context.Context, _ *shim.Message) bool {
	s.mu.Lock()
	_, s.executionHadScope = logging.RequestIDFrom(ctx)
	s.clientInvocations++
	s.mu.Unlock()
	s.clock.Advance(375 * time.Millisecond)
	return true
}

func (s *monitoredBidirectionalShim) TransformServerMessage(ctx context.Context, _ *shim.Message) bool {
	s.mu.Lock()
	if _, scoped := logging.RequestIDFrom(ctx); scoped {
		s.executionHadScope = true
	}
	s.serverInvocations++
	s.mu.Unlock()
	s.clock.Advance(375 * time.Millisecond)
	return true
}

func (s *monitoredBidirectionalShim) snapshot() (bool, int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.executionHadScope, s.clientInvocations, s.serverInvocations
}

type telemetryStreamObserver struct{}

func (telemetryStreamObserver) ObserveStreamOutcome(string, sse.Outcome) {}

type recordingWsMetrics struct {
	mu        sync.Mutex
	accepts   []AcceptOutcome
	terminals []SessionTerminal
}

func (m *recordingWsMetrics) ObserveAccept(outcome AcceptOutcome) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.accepts = append(m.accepts, outcome)
}

func (m *recordingWsMetrics) ObserveSessionTerminal(terminal SessionTerminal) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.terminals = append(m.terminals, terminal)
}

func (m *recordingWsMetrics) snapshot() ([]AcceptOutcome, []SessionTerminal) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]AcceptOutcome(nil), m.accepts...), append([]SessionTerminal(nil), m.terminals...)
}

func TestProxyDoesNotConstructChainWhenDownstreamAcceptFails(t *testing.T) {
	accepted := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept upstream: %v", err)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		close(accepted)
		_, _, _ = conn.Read(r.Context())
	}))
	t.Cleanup(upstream.Close)
	provider := identity.NewStatic(identity.Credential{BaseURL: upstream.URL, Token: "copilot-token"}, true)
	constructed := 0
	registry := shim.Registry{{Name: "probe", Enabled: true, ResponsesWS: func(context.Context) responses.WSHooks {
		constructed++
		return responses.WSHooks{}
	}}}
	logger := slog.New(slog.DiscardHandler)
	observed := &recordingWsMetrics{}
	proxy := New(newTestCaller(provider, logger), time.Second, time.Second, 1<<20, registry, logger, logger, 0, WsMetrics{Accept: observed, SessionTerminal: observed})
	t.Cleanup(func() { shutdownPreupgradeTestProxy(t, proxy) })
	ctx, summary := requestsummary.Begin(t.Context(), telemetryStreamObserver{})
	// ResponseRecorder cannot be hijacked: the upstream socket is open, but
	// the proxy cannot establish the client side of the session.
	proxy.Handler(endpoint.OpenAIResponsesWS()).ServeHTTP(httptest.NewRecorder(), validUpgradeRequest().WithContext(ctx))
	select {
	case <-accepted:
	case <-time.After(time.Second):
		t.Fatal("upstream handshake did not succeed")
	}
	accepts, terminals := observed.snapshot()
	if len(accepts) != 1 || accepts[0] != AcceptRejected || len(terminals) != 0 {
		t.Fatalf("accepts=%v terminals=%v, want downstream rejection only", accepts, terminals)
	}
	if constructed != 0 {
		t.Errorf("constructed %d WebSocket instances before establishment", constructed)
	}
	for _, attr := range summary.Finish(requestsummary.ResponseResult{}).Attrs {
		if attr.Key == logging.HookOverrunsKey {
			t.Errorf("unexpected %v on failed downstream acceptance", attr)
		}
	}
}

func TestProxyObservesOnePreUpgradeAcceptOutcome(t *testing.T) {
	unavailable := identity.NewStatic(identity.Credential{
		BaseURL: "http://unused.invalid",
		Token:   "private-copilot-token",
	}, true)
	unavailable.SetError(context.Canceled)
	tests := []struct {
		name        string
		provider    identity.Provider
		handshake   http.RoundTripper
		dialTimeout time.Duration
		request     *http.Request
		wantStatus  int
		wantBody    string
		want        AcceptOutcome
	}{
		{
			name: "invalid upgrade is rejected",
			provider: identity.NewStatic(identity.Credential{
				BaseURL: "http://unused.invalid",
				Token:   "private-copilot-token",
			}, true),
			request:    httptest.NewRequest(http.MethodGet, "/openai/v1/responses", nil),
			wantStatus: http.StatusUpgradeRequired,
			want:       AcceptRejected,
		},
		{
			name:       "credential failure is rejected",
			provider:   unavailable,
			request:    validUpgradeRequest(),
			wantStatus: http.StatusServiceUnavailable,
			want:       AcceptRejected,
		},
		{
			name: "invalid upstream URL is a dial failure",
			provider: identity.NewStatic(identity.Credential{
				BaseURL: "://invalid",
				Token:   "private-copilot-token",
			}, true),
			request:    validUpgradeRequest(),
			wantStatus: http.StatusBadGateway,
			want:       AcceptDialFailed,
		},
		{
			name: "upstream timeout is a dial failure",
			provider: identity.NewStatic(identity.Credential{
				BaseURL: "http://upstream.invalid",
				Token:   "private-copilot-token",
			}, true),
			handshake: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				<-request.Context().Done()
				return nil, request.Context().Err()
			}),
			dialTimeout: 5 * time.Millisecond,
			request:     validUpgradeRequest(),
			wantStatus:  http.StatusGatewayTimeout,
			want:        AcceptDialFailed,
		},
		{
			name: "expired dial context wins over generic transport error",
			provider: identity.NewStatic(identity.Credential{
				BaseURL: "http://upstream.invalid",
				Token:   "private-copilot-token",
			}, true),
			handshake: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				<-request.Context().Done()
				return nil, errors.New("generic transport failure after deadline")
			}),
			dialTimeout: 5 * time.Millisecond,
			request:     validUpgradeRequest(),
			wantStatus:  http.StatusGatewayTimeout,
			wantBody:    `{"error":{"message":"the upstream request timed out","type":"api_error","code":null,"param":null}}`,
			want:        AcceptDialFailed,
		},
		{
			name: "expired rejected handshake preserves deadline after correlation",
			provider: identity.NewStatic(identity.Credential{
				BaseURL: "http://upstream.invalid",
				Token:   "private-copilot-token",
			}, true),
			handshake: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				<-request.Context().Done()
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"X-Request-Id": {"upstream-expired-handshake"}},
					Body:       http.NoBody,
					Request:    request,
				}, nil
			}),
			dialTimeout: 5 * time.Millisecond,
			request:     validUpgradeRequest().WithContext(logging.WithRequestID(context.Background(), "copilotd-expired-handshake")),
			wantStatus:  http.StatusGatewayTimeout,
			wantBody:    `{"error":{"message":"the upstream request timed out","type":"api_error","code":null,"param":null}}`,
			want:        AcceptDialFailed,
		},
		{
			name: "ordinary upstream execution error is a dial failure",
			provider: identity.NewStatic(identity.Credential{
				BaseURL: "http://upstream.invalid",
				Token:   "private-copilot-token",
			}, true),
			handshake: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("connection refused")
			}),
			request:    validUpgradeRequest(),
			wantStatus: http.StatusBadGateway,
			want:       AcceptDialFailed,
		},
		{
			name: "wrongly schemed upstream URL is a dial failure",
			provider: identity.NewStatic(identity.Credential{
				BaseURL: "ftp://upstream.invalid",
				Token:   "private-copilot-token",
			}, true),
			request:    validUpgradeRequest(),
			wantStatus: http.StatusBadGateway,
			wantBody:   `{"error":{"message":"could not reach the upstream","type":"api_error","code":null,"param":null}}`,
			want:       AcceptDialFailed,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var options []upstream.Option
			if test.handshake != nil {
				options = append(options, upstream.WithHandshakeTransport(test.handshake))
			}
			dialTimeout := test.dialTimeout
			if dialTimeout == 0 {
				dialTimeout = time.Second
			}
			observed := &recordingWsMetrics{}
			logger := slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
			proxy := New(
				newTestCaller(test.provider, logger, options...),
				dialTimeout,
				time.Second,
				1<<20,
				nil,
				logger,
				logger,
				0,
				WsMetrics{Accept: observed, SessionTerminal: observed},
			)
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				if err := proxy.Shutdown(ctx); err != nil {
					t.Errorf("shutdown proxy: %v", err)
				}
			})

			recorder := httptest.NewRecorder()
			proxy.Handler(endpoint.OpenAIResponsesWS()).ServeHTTP(recorder, test.request)

			if recorder.Code != test.wantStatus {
				t.Errorf("status = %d, want %d", recorder.Code, test.wantStatus)
			}
			if test.wantBody != "" && recorder.Body.String() != test.wantBody {
				t.Errorf("body = %q, want %q", recorder.Body.String(), test.wantBody)
			}
			accepts, terminals := observed.snapshot()
			if len(accepts) != 1 || accepts[0] != test.want {
				t.Errorf("accept observations = %v, want [%s]", accepts, test.want)
			}
			if len(terminals) != 0 {
				t.Errorf("pre-upgrade terminal observations = %v, want none", terminals)
			}
		})
	}
}

func TestProxyPublishesClientClosedSessionWithDirectionalCounts(t *testing.T) {
	observed := &recordingWsMetrics{}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	client, handlerDone, resultSummaries, cleanup := startTelemetrySession(t, logger, observed, 1<<20, func(conn *websocket.Conn) {
		for {
			messageType, payload, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			if err := conn.Write(context.Background(), messageType, payload); err != nil {
				return
			}
		}
	})
	defer cleanup()

	messages := [][]byte{[]byte("private-payload"), {0x00, 0xff}}
	for index, payload := range messages {
		messageType := websocket.MessageText
		if index == 1 {
			messageType = websocket.MessageBinary
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		if err := client.Write(ctx, messageType, payload); err != nil {
			cancel()
			t.Fatalf("write message: %v", err)
		}
		gotType, gotPayload, err := client.Read(ctx)
		cancel()
		if err != nil {
			t.Fatalf("read echoed message: %v", err)
		}
		if gotType != messageType || !bytes.Equal(gotPayload, payload) {
			t.Errorf("echo = (%v, %x), want (%v, %x)", gotType, gotPayload, messageType, payload)
		}
	}
	if err := client.Close(websocket.StatusNormalClosure, "done"); err != nil {
		t.Fatalf("close client: %v", err)
	}
	waitForHandler(t, handlerDone)

	accepts, terminals := observed.snapshot()
	if len(accepts) != 1 || accepts[0] != AcceptEstablished {
		t.Errorf("accept observations = %v, want [established]", accepts)
	}
	if len(terminals) != 1 || terminals[0] != SessionClientClosed {
		t.Errorf("terminal observations = %v, want [client_closed]", terminals)
	}

	totalBytes := int64(len(messages[0]) + len(messages[1]))
	result := publishedSessionResult(t, resultSummaries)
	wantResult := requestsummary.WebSocketResult{
		Terminal:  requestsummary.WebSocketClientClosed,
		CloseCode: int(websocket.StatusNormalClosure),
		MsgsC2U:   2,
		MsgsU2C:   2,
		BytesC2U:  totalBytes,
		BytesU2C:  totalBytes,
	}
	if result != wantResult {
		t.Errorf("session result = %#v, want %#v", result, wantResult)
	}
	out := logs.String()
	for _, want := range []string{`msg="websocket established"`, "status=101", "handshake_duration="} {
		if !strings.Contains(out, want) {
			t.Errorf("establishment log missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, `msg="websocket session"`) {
		t.Errorf("duplicate terminal session log emitted:\n%s", out)
	}
	for _, secret := range []string{"private-payload", "private-copilot-token"} {
		if strings.Contains(out, secret) {
			t.Errorf("session log leaked %q:\n%s", secret, out)
		}
	}
}

func TestProxyMonitorsBothDirectionsWithCorrelatedScopeAndProcessRootedExecution(t *testing.T) {
	const (
		requestID         = "ws-hook-request"
		upstreamRequestID = "ws-hook-upstream"
	)
	clock := newWebSocketMonitorClock()
	hooks := &monitoredBidirectionalShim{clock: clock}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-Id", upstreamRequestID)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept upstream WebSocket: %v", err)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		if err := conn.Write(context.Background(), websocket.MessageText, []byte("server-first")); err != nil {
			return
		}
		kind, payload, err := conn.Read(context.Background())
		if err != nil {
			return
		}
		if err := conn.Write(context.Background(), kind, payload); err != nil {
			return
		}
		_ = conn.Close(websocket.StatusNormalClosure, "done")
	}))
	defer upstream.Close()

	logs := &lockedLogBuffer{}
	base, err := logging.NewWithWriter(logs, config.ServeConfig{LogLevel: "info", LogFormat: "text"})
	if err != nil {
		t.Fatal(err)
	}
	proxyLogger := logging.ForComponent(base, "internal/wsforward")
	shimLogger := logging.ForComponent(base, "internal/shim")
	provider := identity.NewStatic(identity.Credential{BaseURL: upstream.URL, Token: "private-copilot-token"}, true)
	registry := shim.Registry{shimtest.WS("observed-bidirectional", func(context.Context) any {
		return hooks
	})}
	proxy := New(newTestCaller(provider, proxyLogger), time.Second, time.Second, 1<<20,
		registry, proxyLogger, shimLogger, 375*time.Millisecond, WsMetrics{}, WithShimMonitorClock(clock))
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := proxy.Shutdown(ctx); err != nil {
			t.Errorf("shutdown proxy: %v", err)
		}
	}()

	publications := make(chan requestsummary.Publication, 1)
	downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := logging.WithRequestID(r.Context(), requestID)
		ctx = logging.With(ctx,
			slog.String(logging.SurfaceKey, endpoint.OpenAI.String()),
			slog.String(logging.InboundKey, "GET /openai/v1/responses"),
			slog.Bool(logging.WSKey, true),
		)
		ctx, summary := requestsummary.Begin(ctx, telemetryStreamObserver{})
		proxy.Handler(endpoint.OpenAIResponsesWS()).ServeHTTP(w, r.WithContext(ctx))
		publications <- summary.Finish(requestsummary.ResponseResult{})
	}))
	defer downstream.Close()

	client, response, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(downstream.URL, "http"), nil)
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		t.Fatalf("dial downstream: %v", err)
	}
	defer func() { _ = client.CloseNow() }()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, payload, err := client.Read(ctx); err != nil || string(payload) != "server-first" {
		t.Fatalf("server-first message = %q, %v", payload, err)
	}
	if err := client.Write(ctx, websocket.MessageText, []byte("client-echo")); err != nil {
		t.Fatalf("write client message: %v", err)
	}
	if _, payload, err := client.Read(ctx); err != nil || string(payload) != "client-echo" {
		t.Fatalf("echoed message = %q, %v", payload, err)
	}
	_, _, _ = client.Read(ctx)
	publication := <-publications

	wantOverruns := slog.Int(logging.HookOverrunsKey, 3)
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
	hadScope, clientCalls, serverCalls := hooks.snapshot()
	if hadScope || clientCalls != 1 || serverCalls != 2 {
		t.Fatalf("hook execution scope/calls = scoped:%t client:%d server:%d, want false/1/2", hadScope, clientCalls, serverCalls)
	}
	var overrunLines []string
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if strings.Contains(line, `msg="shim hook overrun"`) {
			overrunLines = append(overrunLines, line)
		}
	}
	if len(overrunLines) != 6 {
		t.Fatalf("Hook overrun records = %d, want three pairs:\n%s", len(overrunLines), logs.String())
	}
	for _, line := range overrunLines {
		for _, want := range []string{
			"component=internal/shim", "shim=observed-bidirectional", "threshold=375ms",
			"request_id=" + requestID, "surface=openai", `inbound="GET /openai/v1/responses"`,
			"ws=true", "upstream_request_id=" + upstreamRequestID,
		} {
			if !strings.Contains(line, want) {
				t.Errorf("overrun record missing %q: %s", want, line)
			}
		}
	}
	if strings.Count(strings.Join(overrunLines, "\n"), "hook=client_message_transform") != 2 ||
		strings.Count(strings.Join(overrunLines, "\n"), "hook=server_message_transform") != 4 {
		t.Errorf("directional roles missing from records:\n%s", strings.Join(overrunLines, "\n"))
	}
}

func TestProxyDroppedClientMessageIsNotForwardedOrCounted(t *testing.T) {
	observed := &recordingWsMetrics{}
	var logs bytes.Buffer
	registry := shim.Registry{shimtest.WS("drop-client-message", func(context.Context) any {
		return clientMessageTransformFunc(func(_ context.Context, message *shim.Message) bool {
			return string(message.Data) != "drop"
		})
	})}
	received := make(chan string, 1)
	client, handlerDone, resultSummaries, cleanup := startTelemetrySessionWithRegistry(
		t,
		slog.New(slog.NewTextHandler(&logs, nil)),
		observed,
		1<<20,
		registry,
		func(conn *websocket.Conn) {
			kind, data, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			received <- string(data)
			_ = conn.Write(context.Background(), kind, []byte("ack"))
			_, _, _ = conn.Read(context.Background())
		},
	)
	defer cleanup()

	for _, data := range []string{"drop", "keep"} {
		if err := client.Write(context.Background(), websocket.MessageText, []byte(data)); err != nil {
			t.Fatalf("write %q: %v", data, err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, _, err := client.Read(ctx); err != nil {
		t.Fatalf("read upstream acknowledgment: %v", err)
	}
	select {
	case got := <-received:
		if got != "keep" {
			t.Errorf("upstream message = %q, want keep", got)
		}
	case <-ctx.Done():
		t.Fatal("kept message was not forwarded")
	}
	if err := client.Close(websocket.StatusNormalClosure, "done"); err != nil {
		t.Fatalf("close client: %v", err)
	}
	waitForHandler(t, handlerDone)

	result := publishedSessionResult(t, resultSummaries)
	if result.MsgsC2U != 1 || result.BytesC2U != 4 {
		t.Errorf("client-to-upstream session result = %#v, want one four-byte message", result)
	}
}

func TestProxyDroppedServerMessageIsNotForwardedOrCounted(t *testing.T) {
	observed := &recordingWsMetrics{}
	var logs bytes.Buffer
	registry := shim.Registry{shimtest.WS("drop-server-message", func(context.Context) any {
		return serverMessageTransformFunc(func(_ context.Context, message *shim.Message) bool {
			return string(message.Data) != "drop"
		})
	})}
	client, handlerDone, resultSummaries, cleanup := startTelemetrySessionWithRegistry(
		t,
		slog.New(slog.NewTextHandler(&logs, nil)),
		observed,
		1<<20,
		registry,
		func(conn *websocket.Conn) {
			_ = conn.Write(context.Background(), websocket.MessageText, []byte("drop"))
			_ = conn.Write(context.Background(), websocket.MessageText, []byte("keep"))
			_, _, _ = conn.Read(context.Background())
		},
	)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, data, err := client.Read(ctx)
	if err != nil {
		t.Fatalf("read kept server message: %v", err)
	}
	if string(data) != "keep" {
		t.Errorf("server message = %q, want keep", data)
	}
	if err := client.Close(websocket.StatusNormalClosure, "done"); err != nil {
		t.Fatalf("close client: %v", err)
	}
	waitForHandler(t, handlerDone)

	result := publishedSessionResult(t, resultSummaries)
	if result.MsgsU2C != 1 || result.BytesU2C != 4 {
		t.Errorf("upstream-to-client session result = %#v, want one four-byte message", result)
	}
}

func TestProxyClientMessageShimPanicIsWarnedAndRedacted(t *testing.T) {
	const (
		panicSecret   = "private-websocket-panic"
		messageSecret = "private-websocket-message"
	)
	observed := &recordingWsMetrics{}
	var logs bytes.Buffer
	registry := shim.Registry{shimtest.WS("panicking-client-message", func(context.Context) any {
		return clientMessageTransformFunc(func(context.Context, *shim.Message) bool {
			panic(panicSecret)
		})
	})}
	upstreamClosed := make(chan websocket.StatusCode, 1)
	client, handlerDone, resultSummaries, cleanup := startTelemetrySessionWithRegistry(
		t,
		slog.New(slog.NewTextHandler(&logs, nil)),
		observed,
		1<<20,
		registry,
		func(conn *websocket.Conn) {
			_, _, err := conn.Read(context.Background())
			upstreamClosed <- websocket.CloseStatus(err)
		},
	)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := client.Write(ctx, websocket.MessageText, []byte(messageSecret)); err != nil {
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
	waitForHandler(t, handlerDone)

	_, terminals := observed.snapshot()
	if len(terminals) != 1 || terminals[0] != SessionError {
		t.Errorf("terminal observations = %v, want [error]", terminals)
	}
	result := publishedSessionResult(t, resultSummaries)
	if result.Terminal != requestsummary.WebSocketError || result.CloseCode != int(websocket.StatusInternalError) {
		t.Errorf("panic session result = %#v, want error/1011", result)
	}
	logText := logs.String()
	for _, secret := range []string{panicSecret, messageSecret, "private-copilot-token"} {
		if strings.Contains(logText, secret) {
			t.Errorf("session log leaked %q:\n%s", secret, logText)
		}
	}
}

func TestProxyTreatsAbruptClientDisconnectAsCleanClientClosure(t *testing.T) {
	observed := &recordingWsMetrics{}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	upstreamClosed := make(chan websocket.StatusCode, 1)
	client, handlerDone, resultSummaries, cleanup := startTelemetrySession(t, logger, observed, 1<<20, func(conn *websocket.Conn) {
		_, _, err := conn.Read(context.Background())
		upstreamClosed <- websocket.CloseStatus(err)
	})
	defer cleanup()

	if err := client.CloseNow(); err != nil {
		t.Fatalf("abruptly close client: %v", err)
	}
	waitForHandler(t, handlerDone)

	select {
	case got := <-upstreamClosed:
		if got != websocket.StatusGoingAway {
			t.Errorf("upstream close status = %v, want 1001", got)
		}
	case <-time.After(time.Second):
		t.Fatal("upstream did not receive client-disconnect close")
	}
	_, terminals := observed.snapshot()
	if len(terminals) != 1 || terminals[0] != SessionClientClosed {
		t.Errorf("terminal observations = %v, want [client_closed]", terminals)
	}
	result := publishedSessionResult(t, resultSummaries)
	if result.Terminal != requestsummary.WebSocketClientClosed || result.CloseCode != int(websocket.StatusGoingAway) {
		t.Errorf("abrupt-close session result = %#v, want client_closed/1001", result)
	}
}

func TestProxyPublishesUpstreamCloseAsCleanTerminal(t *testing.T) {
	observed := &recordingWsMetrics{}
	var logs bytes.Buffer
	client, handlerDone, resultSummaries, cleanup := startTelemetrySession(
		t,
		slog.New(slog.NewTextHandler(&logs, nil)),
		observed,
		1<<20,
		func(conn *websocket.Conn) { _ = conn.Close(4002, "upstream done") },
	)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, _, err := client.Read(ctx)
	if got := websocket.CloseStatus(err); got != 4002 {
		t.Fatalf("client close status = %v, want 4002 (err: %v)", got, err)
	}
	waitForHandler(t, handlerDone)

	_, terminals := observed.snapshot()
	if len(terminals) != 1 || terminals[0] != SessionUpstreamClosed {
		t.Errorf("terminal observations = %v, want [upstream_closed]", terminals)
	}
	result := publishedSessionResult(t, resultSummaries)
	if result.Terminal != requestsummary.WebSocketUpstreamClosed || result.CloseCode != 4002 {
		t.Errorf("upstream-close session result = %#v, want upstream_closed/4002", result)
	}
}

func TestProxyPublishesOversizeAsAbnormalTerminal(t *testing.T) {
	observed := &recordingWsMetrics{}
	var logs bytes.Buffer
	client, handlerDone, resultSummaries, cleanup := startTelemetrySession(
		t,
		slog.New(slog.NewTextHandler(&logs, nil)),
		observed,
		4,
		func(conn *websocket.Conn) { _, _, _ = conn.Read(context.Background()) },
	)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := client.Write(ctx, websocket.MessageText, []byte("12345")); err != nil {
		t.Fatalf("write oversize message: %v", err)
	}
	_, _, err := client.Read(ctx)
	if got := websocket.CloseStatus(err); got != websocket.StatusMessageTooBig {
		t.Fatalf("client close status = %v, want 1009 (err: %v)", got, err)
	}
	waitForHandler(t, handlerDone)

	_, terminals := observed.snapshot()
	if len(terminals) != 1 || terminals[0] != SessionError {
		t.Errorf("terminal observations = %v, want [error]", terminals)
	}
	result := publishedSessionResult(t, resultSummaries)
	if result.Terminal != requestsummary.WebSocketError || result.CloseCode != int(websocket.StatusMessageTooBig) {
		t.Errorf("oversize session result = %#v, want error/1009", result)
	}
}

func startTelemetrySession(t *testing.T, logger *slog.Logger, observed *recordingWsMetrics, maxMessageBytes int64, serveUpstream func(*websocket.Conn)) (*websocket.Conn, <-chan struct{}, <-chan *requestsummary.Summary, func()) {
	t.Helper()
	return startTelemetrySessionWithRegistry(t, logger, observed, maxMessageBytes, nil, serveUpstream)
}

func startTelemetrySessionWithRegistry(t *testing.T, logger *slog.Logger, observed *recordingWsMetrics, maxMessageBytes int64, registry shim.Registry, serveUpstream func(*websocket.Conn)) (*websocket.Conn, <-chan struct{}, <-chan *requestsummary.Summary, func()) {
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
		Token:   "private-copilot-token",
	}, true)
	proxy := New(
		newTestCaller(provider, logger),
		time.Second,
		time.Second,
		maxMessageBytes,
		registry,
		logger,
		logger,
		0,
		WsMetrics{Accept: observed, SessionTerminal: observed},
	)
	handlerDone := make(chan struct{})
	resultSummaries := make(chan *requestsummary.Summary, 1)
	downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, summary := requestsummary.Begin(logging.WithRequestID(r.Context(), "request-telemetry"), telemetryStreamObserver{})
		resultSummaries <- summary
		proxy.Handler(endpoint.OpenAIResponsesWS()).ServeHTTP(w, r.WithContext(ctx))
		close(handlerDone)
	}))
	clientURL := "ws" + strings.TrimPrefix(downstream.URL, "http") + "/openai/v1/responses"
	client, response, err := websocket.Dial(context.Background(), clientURL, nil)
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
	return client, handlerDone, resultSummaries, cleanup
}

func publishedSessionResult(t *testing.T, summaries <-chan *requestsummary.Summary) requestsummary.WebSocketResult {
	t.Helper()
	publication := (<-summaries).Finish(requestsummary.ResponseResult{})
	var result requestsummary.WebSocketResult
	found := false
	for _, attr := range publication.Attrs {
		switch attr.Key {
		case logging.TerminalReasonKey:
			result.Terminal = requestsummary.WebSocketTerminal(attr.Value.String())
			found = true
		case logging.CloseCodeKey:
			result.CloseCode = int(attr.Value.Int64())
		case logging.MsgsC2UKey:
			result.MsgsC2U = attr.Value.Int64()
		case logging.MsgsU2CKey:
			result.MsgsU2C = attr.Value.Int64()
		case logging.BytesC2UKey:
			result.BytesC2U = attr.Value.Int64()
		case logging.BytesU2CKey:
			result.BytesU2C = attr.Value.Int64()
		}
	}
	if !found {
		t.Fatal("WebSocket handler published no session result")
	}
	return result
}

func waitForHandler(t *testing.T, handlerDone <-chan struct{}) {
	t.Helper()
	select {
	case <-handlerDone:
	case <-time.After(time.Second):
		t.Fatal("WebSocket handler did not return")
	}
}
