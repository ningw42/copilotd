package forward

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ningw42/copilotd/internal/apierror"
	"github.com/ningw42/copilotd/internal/config"
	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/identity"
	"github.com/ningw42/copilotd/internal/logging"
	"github.com/ningw42/copilotd/internal/requestsummary"
	"github.com/ningw42/copilotd/internal/shim"
	"github.com/ningw42/copilotd/internal/sse"
	upstreampolicy "github.com/ningw42/copilotd/internal/upstream"
)

func newTestForwarder(provider identity.Provider, responseHeaderTimeout, outboundTimeout, writeTimeout, streamIdleTimeout, streamKeepaliveInterval time.Duration, maxRequestBytes, maxBufferedResponseBytes int64, registry shim.Registry, options ...Option) *Forwarder {
	logger := slog.Default()
	caller := upstreampolicy.New(provider, responseHeaderTimeout, outboundTimeout, maxBufferedResponseBytes, logger)
	return New(caller, outboundTimeout, writeTimeout, streamIdleTimeout, streamKeepaliveInterval, maxRequestBytes, registry, logger, logger, 0, options...)
}

// newStubForwarder builds a Forwarder whose upstream calls run on transport.
func newStubForwarder(provider identity.Provider, transport http.RoundTripper, outboundTimeout, writeTimeout, streamIdleTimeout, streamKeepaliveInterval time.Duration, maxRequestBytes, maxBufferedResponseBytes int64, registry shim.Registry, options ...Option) *Forwarder {
	return newStubForwarderWithLogger(provider, transport, outboundTimeout, writeTimeout, streamIdleTimeout, streamKeepaliveInterval, maxRequestBytes, maxBufferedResponseBytes, slog.Default(), registry, options...)
}

func newStubForwarderWithLogger(provider identity.Provider, transport http.RoundTripper, outboundTimeout, writeTimeout, streamIdleTimeout, streamKeepaliveInterval time.Duration, maxRequestBytes, maxBufferedResponseBytes int64, logger *slog.Logger, registry shim.Registry, options ...Option) *Forwarder {
	caller := newStubCaller(provider, transport, outboundTimeout, maxBufferedResponseBytes, logger)
	return New(caller, outboundTimeout, writeTimeout, streamIdleTimeout, streamKeepaliveInterval, maxRequestBytes, registry, logger, logger, 0, options...)
}

// newStubCaller builds a Caller whose calls run on transport. The replacement
// carries its own settings, so the response-header timeout is left unset.
func newStubCaller(provider identity.Provider, transport http.RoundTripper, outboundTimeout time.Duration, maxBufferedResponseBytes int64, logger *slog.Logger) *upstreampolicy.Caller {
	return upstreampolicy.New(provider, 0, outboundTimeout, maxBufferedResponseBytes, logger, upstreampolicy.WithTransport(transport))
}

func newMonitoredStreamTestForwarder(provider identity.Provider, transport http.RoundTripper, logger *slog.Logger, registry shim.Registry, threshold time.Duration, clock shim.Clock) *Forwarder {
	caller := newStubCaller(provider, transport, time.Second, 1<<20, logger)
	return New(caller, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, registry,
		logger, logger, threshold, WithShimMonitorClock(clock))
}

type requestMutationShim struct {
	query string
}

var _ shim.RequestTransformer = (*requestMutationShim)(nil)

func (s *requestMutationShim) TransformRequest(_ context.Context, r *shim.Request) error {
	s.query = r.Query()
	r.Body = []byte(`{"shimmed":true}`)
	r.Header = http.Header{
		"Content-Type":   {"application/shim+json"},
		"Editor-Version": {"shim-must-lose"},
		"X-Shim":         {"applied"},
	}
	return nil
}

func TestForwardRequestShimMutationsReachUpstreamAndQueryStaysCoreOwned(t *testing.T) {
	ep := endpoint.AnthropicMessages()
	var gotBody []byte
	var gotContentLength int64
	var gotHeader http.Header
	var gotMethod string
	var gotRequestURI string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		gotContentLength = r.ContentLength
		gotHeader = r.Header.Clone()
		gotMethod = r.Method
		gotRequestURI = r.RequestURI
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	instance := &requestMutationShim{}
	var gotSurface endpoint.Surface
	var gotRoute endpoint.Route
	registry := shim.Registry{{
		Name:    "request-mutation",
		Enabled: true,
		New: func(_ context.Context, surface endpoint.Surface, route endpoint.Route) any {
			gotSurface, gotRoute = surface, route
			return instance
		},
	}}
	f := newTestForwarder(readyStub(upstream.URL), 5*time.Second, 5*time.Second, 5*time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, registry)
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages?tag=first&escaped=%2f%2F&flag", strings.NewReader(`{"original":true}`))
	rec := newDeadlineRecorder()

	f.Handler(ep)(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want upstream 204", rec.Code)
	}
	if gotSurface != endpoint.Anthropic || gotRoute != ep.Upstream() {
		t.Errorf("shim factory Surface/Route = (%v, %q), want (Anthropic, %q)", gotSurface, gotRoute, ep.Upstream())
	}
	if instance.query != "tag=first&escaped=%2f%2F&flag" {
		t.Errorf("shim Query() = %q, want exact inbound raw query", instance.query)
	}
	wantRequestURI := string(ep.Upstream()) + "?tag=first&escaped=%2f%2F&flag"
	if gotRequestURI != wantRequestURI {
		t.Errorf("upstream RequestURI = %q, want core-owned verbatim query", gotRequestURI)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("upstream method = %q, want POST", gotMethod)
	}
	if string(gotBody) != `{"shimmed":true}` {
		t.Errorf("upstream body = %q, want shimmed body", gotBody)
	}
	if gotContentLength != int64(len(gotBody)) {
		t.Errorf("upstream ContentLength = %d, want sized shimmed body length %d", gotContentLength, len(gotBody))
	}
	if gotHeader.Get("Content-Type") != "application/shim+json" || gotHeader.Get("X-Shim") != "applied" {
		t.Errorf("upstream headers = %v, want shim mutations", gotHeader)
	}
	if gotHeader.Get("Editor-Version") != "vscode/1.104.1" {
		t.Errorf("Editor-Version = %q, want impersonation to override shim", gotHeader.Get("Editor-Version"))
	}
	if gotHeader.Get("Accept-Encoding") != "identity" {
		t.Errorf("Accept-Encoding = %q, want identity", gotHeader.Get("Accept-Encoding"))
	}
}

func TestGoogleQueryRejectedBeforeBodyLimitAndShimConstruction(t *testing.T) {
	registry := shim.Registry{{
		Name: "unexpected", Enabled: true,
		New: func(context.Context, endpoint.Surface, endpoint.Route) any {
			t.Error("constructed a Shim for a rejected query")
			return nil
		},
	}}
	f := newTestForwarder(readyStub("https://upstream.invalid"), time.Second, time.Second, time.Second, 0, 0, 2, 1024, registry)
	for _, body := range []string{"{}", "larger than the body limit"} {
		req := httptest.NewRequest(http.MethodPost, "/google/v1/interactions?alt=sse;%6bey=secret", strings.NewReader(body))
		rec := newDeadlineRecorder()
		f.Handler(endpoint.GoogleInteractions())(rec, req)
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), `"code":"invalid_request"`) || strings.Contains(rec.Body.String(), "secret") {
			t.Errorf("got %d %s, want secret-free Google invalid_request", rec.Code, rec.Body.String())
		}
		if remaining, _ := io.ReadAll(req.Body); string(remaining) != body {
			t.Error("read the request body before rejecting the query")
		}
	}
}

func TestForwardPreservesBareQuestionMarkFromEndpointContract(t *testing.T) {
	ep := endpoint.AnthropicMessages()
	var gotPath string
	var gotRawQuery string
	var gotForceQuery bool
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotPath = r.URL.Path
		gotRawQuery = r.URL.RawQuery
		gotForceQuery = r.URL.ForceQuery
		return &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: http.NoBody, Request: r}, nil
	})
	f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, time.Second, time.Second, 1<<20, 1<<20, nil)
	recorder := newDeadlineRecorder()

	f.Handler(ep)(recorder, httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages?", strings.NewReader(`{}`)))

	if recorder.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", recorder.Code)
	}
	if gotPath != string(ep.Upstream()) || gotRawQuery != "" || !gotForceQuery {
		t.Errorf("upstream URL = path %q raw query %q force query %v, want contract path %q with bare question mark", gotPath, gotRawQuery, gotForceQuery, ep.Upstream())
	}
}

func TestHTTPHandlersTrimCredentialBaseURLTrailingSlash(t *testing.T) {
	tests := []struct {
		name     string
		request  func() *http.Request
		endpoint func(*Forwarder) http.HandlerFunc
		wantPath string
	}{
		{
			name:    "raw passthrough",
			request: func() *http.Request { return httptest.NewRequest(http.MethodGet, "/models", nil) },
			endpoint: func(f *Forwarder) http.HandlerFunc {
				return f.PassthroughHandler(endpoint.Models())
			},
			wantPath: "/models",
		},
		{
			name: "inference",
			request: func() *http.Request {
				return httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{}`))
			},
			endpoint: func(f *Forwarder) http.HandlerFunc {
				return f.Handler(endpoint.AnthropicMessages())
			},
			wantPath: "/v1/messages",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath string
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				gotPath = r.URL.Path
				return &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: http.NoBody, Request: r}, nil
			})
			f := newStubForwarder(readyStub("https://upstream.invalid/"), transport, time.Second, time.Second, time.Second, time.Second, 1<<20, 1<<20, nil)
			rec := newDeadlineRecorder()

			tc.endpoint(f)(rec, tc.request())

			if rec.Code != http.StatusNoContent {
				t.Fatalf("status = %d, want 204", rec.Code)
			}
			if gotPath != tc.wantPath {
				t.Errorf("upstream URL path = %q, want single-slash join %q", gotPath, tc.wantPath)
			}
		})
	}
}

func TestForwardDoCorrelatesThroughConfiguredCallerLogger(t *testing.T) {
	var logs bytes.Buffer
	logger, err := logging.NewWithWriter(&logs, config.ServeConfig{LogLevel: "debug", LogFormat: "text"})
	if err != nil {
		t.Fatalf("build configured logger: %v", err)
	}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusNoContent,
			Header:     http.Header{upstreampolicy.RequestIDHeader: {"upstream-request-id"}},
			Body:       http.NoBody,
			Request:    r,
		}, nil
	})
	f := newStubForwarderWithLogger(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, time.Second, time.Second, 1<<20, 1<<20, logger, nil)
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{}`))
	request = request.WithContext(logging.WithRequestID(request.Context(), "copilotd-request-id"))

	f.Handler(endpoint.AnthropicMessages())(newDeadlineRecorder(), request)

	for _, want := range []string{"request_id=copilotd-request-id", "upstream_request_id=upstream-request-id"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("configured correlation log = %q, want %q", logs.String(), want)
		}
	}
}

type preludeMutationShim struct{}

var _ shim.PreludeTransformer = (*preludeMutationShim)(nil)

func (*preludeMutationShim) TransformPrelude(_ context.Context, p *shim.Prelude) error {
	p.Status = http.StatusMultiStatus
	p.Header.Set("X-Prelude", "applied")
	p.Header.Del("X-Remove")
	return nil
}

type bufferedResponseShim struct {
	calls int
	body  []byte
	err   error
}

var _ shim.BufferedTransformer = (*bufferedResponseShim)(nil)

func (s *bufferedResponseShim) TransformBuffered(_ context.Context, b *shim.Body) error {
	s.calls++
	if s.err != nil {
		return s.err
	}
	b.Bytes = append([]byte(nil), s.body...)
	return nil
}

func TestForwardBufferedShimTransformsBodyAndRecomputesContentLength(t *testing.T) {
	instance := &bufferedResponseShim{body: []byte(`{"transformed":true}`)}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusAccepted,
			Header: http.Header{
				"Content-Type":   {"application/json"},
				"Content-Length": {"8"},
			},
			Body:    io.NopCloser(strings.NewReader(`{"ok":1}`)),
			Request: r,
		}, nil
	})
	registry := shim.Registry{{
		Name:    "buffered",
		Enabled: true,
		New: func(context.Context, endpoint.Surface, endpoint.Route) any {
			return instance
		},
	}}
	f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, registry)
	rec := newDeadlineRecorder()

	f.Handler(endpoint.OpenAIResponsesHTTP())(rec, httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(`{}`)))

	if rec.Code != http.StatusAccepted {
		t.Errorf("status = %d, want 202", rec.Code)
	}
	if got, want := rec.Body.String(), `{"transformed":true}`; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	if got, want := rec.Header().Get("Content-Length"), "20"; got != want {
		t.Errorf("Content-Length = %q, want transformed length %q", got, want)
	}
	if instance.calls != 1 {
		t.Errorf("TransformBuffered calls = %d, want 1", instance.calls)
	}
}

type commitObservingRecorder struct {
	*deadlineRecorder
	body          *observedReadCloser
	readsAtCommit int
}

func (r *commitObservingRecorder) WriteHeader(status int) {
	r.readsAtCommit = r.body.reads
	r.deadlineRecorder.WriteHeader(status)
}

func TestForwardWithoutBufferedHookCommitsBeforeReadingVerbatimBody(t *testing.T) {
	const upstream = `{"opaque":true}`
	body := &observedReadCloser{reader: strings.NewReader(upstream)}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusAccepted,
			Header: http.Header{
				"Content-Type":   {"application/json"},
				"Content-Length": {strconv.Itoa(len(upstream))},
			},
			Body:    body,
			Request: r,
		}, nil
	})
	registry := shim.CanonicalRegistry(nil, nil)
	registry[0].Enabled = true
	f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1, registry)
	rec := &commitObservingRecorder{deadlineRecorder: newDeadlineRecorder(), body: body}

	f.Handler(endpoint.AnthropicMessages())(rec, httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{}`)))

	if rec.readsAtCommit != 0 {
		t.Errorf("upstream body reads at commit = %d, want zero for unbuffered path", rec.readsAtCommit)
	}
	if got := rec.Body.String(); got != upstream {
		t.Errorf("body = %q, want byte-exact %q", got, upstream)
	}
	if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(upstream)) {
		t.Errorf("Content-Length = %q, want untouched %d", got, len(upstream))
	}
}

func TestForwardBufferedShimSkipsNonIdentityEncodedResponse(t *testing.T) {
	upstream := []byte("\x1f\x8bopaque")
	instance := &bufferedResponseShim{body: []byte("must-not-appear")}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type":     {"application/json"},
				"Content-Encoding": {"gzip"},
				"Content-Length":   {strconv.Itoa(len(upstream))},
			},
			Body:    io.NopCloser(bytes.NewReader(upstream)),
			Request: r,
		}, nil
	})
	registry := shim.Registry{{
		Name:    "buffered",
		Enabled: true,
		New: func(context.Context, endpoint.Surface, endpoint.Route) any {
			return instance
		},
	}}
	f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1, registry)
	rec := newDeadlineRecorder()

	f.Handler(endpoint.OpenAIResponsesHTTP())(rec, httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(`{}`)))

	if instance.calls != 0 {
		t.Errorf("TransformBuffered calls = %d, want zero for encoded response", instance.calls)
	}
	if !bytes.Equal(rec.Body.Bytes(), upstream) {
		t.Errorf("body = %q, want encoded bytes %q", rec.Body.Bytes(), upstream)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Errorf("Content-Encoding = %q, want gzip untouched", got)
	}
	if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(upstream)) {
		t.Errorf("Content-Length = %q, want untouched %d", got, len(upstream))
	}
}

func TestForwardBufferedResponseOverCapRendersBeforeCommit(t *testing.T) {
	instance := &bufferedResponseShim{body: []byte("must-not-appear")}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusAccepted,
			Header: http.Header{
				"Content-Type": {"application/json"},
				"X-Upstream":   {"must-not-leak"},
			},
			Body:    io.NopCloser(strings.NewReader("123456789")),
			Request: r,
		}, nil
	})
	registry := shim.Registry{{
		Name:    "buffered",
		Enabled: true,
		New: func(context.Context, endpoint.Surface, endpoint.Route) any {
			return instance
		},
	}}
	provider := readyStub("https://upstream.invalid")
	caller := newStubCaller(provider, transport, time.Second, 8, slog.Default())
	// The inference path must use the cap owned by the shared Caller.
	f := New(caller, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, registry, slog.Default(), slog.Default(), 0)
	rec := newDeadlineRecorder()

	f.Handler(endpoint.OpenAIResponsesHTTP())(rec, httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(`{}`)))

	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
	const wantBody = `{"error":{"message":"upstream response body exceeds the maximum allowed size","type":"api_error","code":null,"param":null}}`
	if got := rec.Body.String(); got != wantBody {
		t.Errorf("body = %q, want native cap error %q", got, wantBody)
	}
	if instance.calls != 0 {
		t.Errorf("TransformBuffered calls = %d, want zero for over-cap body", instance.calls)
	}
	if got := rec.Header().Get("X-Upstream"); got != "" {
		t.Errorf("X-Upstream = %q, want no upstream header committed", got)
	}
}

func TestForwardCleanupCancelsBeforeClosingResponseBody(t *testing.T) {
	body := &cancelAwareBody{chunks: [][]byte{[]byte(`{"ok":true}`)}}
	transport := bodyTransport(body, http.Header{"Content-Type": {"application/json"}})
	f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)
	recorder := newDeadlineRecorder()

	f.Handler(endpoint.AnthropicMessages())(recorder, httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{}`)))

	if recorder.Code != http.StatusOK || recorder.Body.String() != `{"ok":true}` {
		t.Errorf("response = status %d body %q, want upstream 200 body", recorder.Code, recorder.Body.String())
	}
	assertBodyCleanup(t, body, true)
}

type contextReadCloser struct {
	ctx     context.Context
	started chan struct{}
}

func (b *contextReadCloser) Read([]byte) (int, error) {
	close(b.started)
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (*contextReadCloser) Close() error { return nil }

func TestForwardClientCancelDuringBufferedReadIsSilent(t *testing.T) {
	started := make(chan struct{})
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       &contextReadCloser{ctx: r.Context(), started: started},
			Request:    r,
		}, nil
	})
	registry := shim.Registry{{
		Name:    "buffered",
		Enabled: true,
		New: func(context.Context, endpoint.Surface, endpoint.Route) any {
			return &bufferedResponseShim{}
		},
	}}
	f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, registry)
	ctx, cancel := context.WithCancel(context.Background())
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{}`)).WithContext(ctx)
	writer := &failingResponseWriter{header: make(http.Header)}
	done := make(chan struct{})
	go func() {
		f.Handler(endpoint.AnthropicMessages())(writer, request)
		close(done)
	}()

	<-started
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("handler did not return after cancellation interrupted the buffered read")
	}
	if writer.status != 0 || len(writer.written) != 0 || len(writer.header) != 0 {
		t.Errorf("client-cancel response = status %d headers %v body %q, want no write", writer.status, writer.header, writer.written)
	}
}

func TestForwardBufferedReadTimeoutRendersClassifiedGatewayTimeout(t *testing.T) {
	var logs bytes.Buffer
	logger, err := logging.NewWithWriter(&logs, config.ServeConfig{LogLevel: "info", LogFormat: "text"})
	if err != nil {
		t.Fatalf("build logger: %v", err)
	}
	started := make(chan struct{})
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       &contextReadCloser{ctx: r.Context(), started: started},
			Request:    r,
		}, nil
	})
	registry := shim.Registry{{
		Name:    "buffered",
		Enabled: true,
		New: func(context.Context, endpoint.Surface, endpoint.Route) any {
			return &bufferedResponseShim{}
		},
	}}
	f := newStubForwarderWithLogger(readyStub("https://upstream.invalid"), transport, 20*time.Millisecond, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, logger, registry)
	recorder := newDeadlineRecorder()

	f.Handler(endpoint.OpenAIResponsesHTTP())(recorder, httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(`{}`)))

	select {
	case <-started:
	default:
		t.Fatal("buffered response body was not read")
	}
	if recorder.Code != http.StatusGatewayTimeout {
		t.Errorf("status = %d, want 504", recorder.Code)
	}
	const wantBody = `{"error":{"message":"the upstream request timed out","type":"api_error","code":null,"param":null}}`
	if got := recorder.Body.String(); got != wantBody {
		t.Errorf("body = %q, want classified timeout %q", got, wantBody)
	}
	if got := strings.Count(logs.String(), "upstream call failed"); got != 1 {
		t.Errorf("failure log records = %d, want 1: %q", got, logs.String())
	}
}

func TestForwardStartsBufferedReadTimerOnlyAfterResponse(t *testing.T) {
	const outboundTimeout = 10 * time.Millisecond
	instance := &bufferedResponseShim{body: []byte(`{"transformed":true}`)}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		time.Sleep(4 * outboundTimeout)
		if err := r.Context().Err(); err != nil {
			t.Errorf("upstream call context ended before response: %v", err)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
			Request:    r,
		}, nil
	})
	registry := shim.Registry{{
		Name:    "buffered",
		Enabled: true,
		New: func(context.Context, endpoint.Surface, endpoint.Route) any {
			return instance
		},
	}}
	f := newStubForwarder(readyStub("https://upstream.invalid"), transport, outboundTimeout, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, registry)
	recorder := newDeadlineRecorder()

	f.Handler(endpoint.OpenAIResponsesHTTP())(recorder, httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(`{}`)))

	if recorder.Code != http.StatusOK || recorder.Body.String() != `{"transformed":true}` {
		t.Errorf("response = status %d body %q, want transformed response after delayed headers", recorder.Code, recorder.Body.String())
	}
}

func TestForwardBufferedShimFailureRendersBeforeCommit(t *testing.T) {
	instance := &bufferedResponseShim{err: errors.New("private transform failure")}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusAccepted,
			Header: http.Header{
				"Content-Type": {"application/json"},
				"X-Upstream":   {"must-not-leak"},
			},
			Body:    io.NopCloser(strings.NewReader(`{"ok":true}`)),
			Request: r,
		}, nil
	})
	registry := shim.Registry{{
		Name:    "buffered",
		Enabled: true,
		New: func(context.Context, endpoint.Surface, endpoint.Route) any {
			return instance
		},
	}}
	f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, registry)
	rec := newDeadlineRecorder()

	f.Handler(endpoint.AnthropicMessages())(rec, httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{}`)))

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
	const wantBody = `{"type":"error","error":{"type":"api_error","message":"copilotd: shim failed"}}`
	if got := rec.Body.String(); got != wantBody {
		t.Errorf("body = %q, want native shim error %q", got, wantBody)
	}
	if got := rec.Header().Get("X-Upstream"); got != "" {
		t.Errorf("X-Upstream = %q, want no upstream header committed", got)
	}
}

type firstWriteRecorder struct {
	*deadlineRecorder
	firstStatus int
	firstHeader http.Header
}

func newFirstWriteRecorder() *firstWriteRecorder {
	return &firstWriteRecorder{deadlineRecorder: newDeadlineRecorder()}
}

func (r *firstWriteRecorder) Write(p []byte) (int, error) {
	if r.firstHeader == nil {
		r.firstStatus = r.Code
		r.firstHeader = r.Header().Clone()
	}
	return r.ResponseRecorder.Write(p)
}

func TestForwardPreludeShimCommitsMutationsBeforeBodyOnBothPaths(t *testing.T) {
	const bufferedBody = `{"ok":true}`
	const streamBody = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	tests := []struct {
		name        string
		contentType string
		body        string
	}{
		{name: "buffered", contentType: "application/json", body: bufferedBody},
		{name: "stream", contentType: "text/event-stream", body: streamBody},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusCreated,
					Header: http.Header{
						"Content-Type": {tc.contentType},
						"X-Remove":     {"upstream"},
					},
					Body:    io.NopCloser(strings.NewReader(tc.body)),
					Request: r,
				}, nil
			})
			registry := shim.Registry{{
				Name:    "prelude-mutation",
				Enabled: true,
				New: func(context.Context, endpoint.Surface, endpoint.Route) any {
					return &preludeMutationShim{}
				},
			}}
			f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, registry)
			rec := newFirstWriteRecorder()

			f.Handler(endpoint.AnthropicMessages())(rec, httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{}`)))

			if rec.firstStatus != http.StatusMultiStatus {
				t.Errorf("status at first body byte = %d, want prelude-mutated 207", rec.firstStatus)
			}
			if rec.firstHeader.Get("X-Prelude") != "applied" || rec.firstHeader.Get("X-Remove") != "" {
				t.Errorf("headers at first body byte = %v, want prelude mutations", rec.firstHeader)
			}
			if got := rec.Body.String(); got != tc.body {
				t.Errorf("body = %q, want verbatim %q", got, tc.body)
			}
		})
	}
}

type rejectingRequestShim struct {
	err error
}

var _ shim.RequestTransformer = (*rejectingRequestShim)(nil)

func (s *rejectingRequestShim) TransformRequest(context.Context, *shim.Request) error {
	return s.err
}

func TestForwardRequestShimRejectionUsesNativeShapeWithoutCallingUpstream(t *testing.T) {
	tests := []struct {
		name       string
		ep         endpoint.HTTPForward
		err        error
		wantStatus int
		wantType   string
		wantBody   string
	}{
		{
			name:       "bare Anthropic failure defaults to shim error",
			ep:         endpoint.AnthropicMessages(),
			err:        errors.New("private implementation detail"),
			wantStatus: http.StatusInternalServerError,
			wantType:   "api_error",
			wantBody:   `{"type":"error","error":{"type":"api_error","message":"copilotd: shim failed"}}`,
		},
		{
			name:       "deliberate OpenAI rejection keeps selected kind and message",
			ep:         endpoint.OpenAIResponsesHTTP(),
			err:        apierror.Reject(apierror.InvalidRequest, "unsupported option"),
			wantStatus: http.StatusBadRequest,
			wantType:   "invalid_request_error",
			wantBody:   `{"error":{"message":"unsupported option","type":"invalid_request_error","code":null,"param":null}}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			upstreamCalls := 0
			transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
				upstreamCalls++
				return nil, errors.New("must not be called")
			})
			registry := shim.Registry{{
				Name:    "reject",
				Enabled: true,
				New: func(context.Context, endpoint.Surface, endpoint.Route) any {
					return &rejectingRequestShim{err: tc.err}
				},
			}}
			f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, registry)
			rec := newDeadlineRecorder()

			f.Handler(tc.ep)(rec, httptest.NewRequest(http.MethodPost, "/provider/route", strings.NewReader(`{}`)))

			if rec.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if got := rec.Body.String(); got != tc.wantBody {
				t.Errorf("body = %q, want native shape %q", got, tc.wantBody)
			}
			if upstreamCalls != 0 {
				t.Errorf("upstream calls = %d, want zero", upstreamCalls)
			}
			if tc.ep.Surface() == endpoint.Anthropic {
				if got := anthropicErrorType(t, rec.Body.Bytes()); got != tc.wantType {
					t.Errorf("error.type = %q, want %q", got, tc.wantType)
				}
			}
		})
	}
}

type rejectingPreludeShim struct{}

var _ shim.PreludeTransformer = (*rejectingPreludeShim)(nil)

func (*rejectingPreludeShim) TransformPrelude(context.Context, *shim.Prelude) error {
	return apierror.Reject(apierror.InvalidRequest, "response envelope rejected")
}

func TestForwardPreludeShimRejectionReplacesUpstreamResponseBeforeCommit(t *testing.T) {
	upstreamBody := &observedReadCloser{reader: strings.NewReader("must-not-leak")}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}, "X-Upstream": {"must-not-leak"}},
			Body:       upstreamBody,
			Request:    r,
		}, nil
	})
	registry := shim.Registry{{
		Name:    "reject-prelude",
		Enabled: true,
		New: func(context.Context, endpoint.Surface, endpoint.Route) any {
			return &rejectingPreludeShim{}
		},
	}}
	f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, registry)
	rec := newDeadlineRecorder()

	f.Handler(endpoint.OpenAIResponsesHTTP())(rec, httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(`{}`)))

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
	const wantBody = `{"error":{"message":"response envelope rejected","type":"invalid_request_error","code":null,"param":null}}`
	if got := rec.Body.String(); got != wantBody {
		t.Errorf("body = %q, want %q", got, wantBody)
	}
	if got := rec.Header().Get("X-Upstream"); got != "" {
		t.Errorf("X-Upstream = %q, want prelude rejection before upstream headers commit", got)
	}
	if upstreamBody.reads != 0 || !upstreamBody.closed {
		t.Errorf("upstream body reads/closed = %d/%t, want 0/true", upstreamBody.reads, upstreamBody.closed)
	}
}

func TestForwardEnabledNopIsByteExactWithEmptyChainOnBothPaths(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		body        string
	}{
		{name: "buffered", contentType: "application/json", body: `{"unknown":{"nested":true}}`},
		{name: "stream", contentType: "text/event-stream", body: "event: message_stop\r\ndata: {\"type\":\"message_stop\",\"unknown\":true}\r\n\r\n"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			run := func(registry shim.Registry) *deadlineRecorder {
				transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusAccepted,
						Header:     http.Header{"Content-Type": {tc.contentType}, "X-Upstream": {"preserved"}},
						Body:       io.NopCloser(strings.NewReader(tc.body)),
						Request:    r,
					}, nil
				})
				f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, registry)
				rec := newDeadlineRecorder()
				f.Handler(endpoint.AnthropicMessages())(rec, httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"raw":true}`)))
				return rec
			}

			empty := run(nil)
			nopRegistry := shim.CanonicalRegistry(nil, nil)
			nopRegistry[0].Enabled = true
			nop := run(nopRegistry)

			if nop.Code != empty.Code || !bytes.Equal(nop.Body.Bytes(), empty.Body.Bytes()) || !reflect.DeepEqual(nop.Header(), empty.Header()) {
				t.Errorf("enabled nop response = status %d headers %v body %q; empty chain = status %d headers %v body %q", nop.Code, nop.Header(), nop.Body.Bytes(), empty.Code, empty.Header(), empty.Body.Bytes())
			}
			if got := nop.Body.String(); got != tc.body {
				t.Errorf("nop body = %q, want exact upstream bytes %q", got, tc.body)
			}
		})
	}
}

func TestForwardResponsesItemIDStabilizerSSEGateScopeAndFailSafe(t *testing.T) {
	const (
		dataLess          = ": upstream keepalive\r\nretry: 1000\r\n\r\n"
		malformed         = "event: vendor.malformed\r\ndata: {\"type\":\r\n\r\n"
		inert             = "event: vendor.metadata\r\ndata:  { \"type\" : \"vendor.metadata\", \"opaque\" : [ 1 ] } \r\n\r\n"
		added             = "event: response.output_item.added\r\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"id-added\"}}\r\n\r\n"
		contentPart       = "event: response.content_part.added\r\ndata: {\"type\":\"response.content_part.added\",\r\ndata: \"output_index\":0,\"item_id\":\"id-content-part\"}\r\n\r\n"
		delta             = "event: response.output_text.delta\r\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"item_id\":\"id-delta\"}\r\n\r\n"
		done              = "event: response.output_item.done\r\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"id-done\"}}\r\n\r\n"
		terminal          = "event: response.completed\r\ndata: {\"type\":\"response.completed\",\"response\":{\"output\":[{\"id\":\"id-terminal\"}]}}\r\n\r\n"
		responsesUpstream = dataLess + malformed + inert + added + contentPart + delta + done + terminal
		anthropicUpstream = ": anthropic keepalive\r\n\r\nevent: message_stop\r\ndata: {\"type\":\"message_stop\",\"opaque\":true}\r\n\r\n"
	)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		switch r.URL.Path {
		case string(endpoint.RouteOpenAIResponses):
			_, _ = io.WriteString(w, responsesUpstream)
		case string(endpoint.RouteAnthropicMessages):
			_, _ = io.WriteString(w, anthropicUpstream)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	run := func(t *testing.T, ep endpoint.HTTPForward, enabled bool) (*deadlineRecorder, requestsummary.StreamResult) {
		t.Helper()
		registry := shim.CanonicalRegistry(nil, nil)
		registry[1].Enabled = enabled
		f := newTestForwarder(readyStub(upstream.URL), 5*time.Second, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, registry)
		req := httptest.NewRequest(http.MethodPost, "/provider/route", strings.NewReader(`{"stream":true}`))
		ctx, stream := beginStreamPublication(req.Context())
		req = req.WithContext(ctx)
		rec := newDeadlineRecorder()

		f.Handler(ep)(rec, req)

		result, ok := stream.finish()
		if !ok {
			t.Fatal("forwarder did not publish an SSE stream result")
		}
		return rec, result
	}

	t.Run("flag off is byte-verbatim", func(t *testing.T) {
		rec, result := run(t, endpoint.OpenAIResponsesHTTP(), false)
		if got := rec.Body.String(); got != responsesUpstream {
			t.Errorf("flag-off body = %q, want byte-verbatim %q", got, responsesUpstream)
		}
		if result.Outcome != sse.OutcomeClean || result.Frames != 8 {
			t.Errorf("flag-off stream result = %#v, want clean with 8 frames", result)
		}
	})

	t.Run("enabled stabilizes and forwards uncertain frames", func(t *testing.T) {
		rec, result := run(t, endpoint.OpenAIResponsesHTTP(), true)
		if result.Outcome != sse.OutcomeClean || result.Frames != 8 {
			t.Errorf("enabled stream result = %#v, want clean with 8 frames", result)
		}
		frames := readForwardSSEFrames(t, rec.Body.Bytes())
		if len(frames) != 8 {
			t.Fatalf("enabled frames = %d, want 8", len(frames))
		}
		for i, want := range []string{dataLess, malformed, inert} {
			if got := string(frames[i].Raw); got != want {
				t.Errorf("fail-safe frame %d = %q, want untouched %q", i, got, want)
			}
		}

		var ids []string
		for _, frame := range frames[3:7] {
			var event map[string]json.RawMessage
			if err := json.Unmarshal(forwardSSEData(t, frame.Raw), &event); err != nil {
				t.Fatalf("decode %s: %v", frame.Type, err)
			}
			if itemRaw := event["item"]; itemRaw != nil {
				var item struct {
					ID string `json:"id"`
				}
				if err := json.Unmarshal(itemRaw, &item); err != nil {
					t.Fatal(err)
				}
				ids = append(ids, item.ID)
				continue
			}
			var id string
			if err := json.Unmarshal(event["item_id"], &id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		var completed struct {
			Response struct {
				Output []struct {
					ID string `json:"id"`
				} `json:"output"`
			} `json:"response"`
		}
		if err := json.Unmarshal(forwardSSEData(t, frames[7].Raw), &completed); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, completed.Response.Output[0].ID)
		for i, id := range ids {
			if id != "id-added" {
				t.Errorf("stable id %d = %q, want id-added", i, id)
			}
		}
		if got := bytes.Count(frames[4].Raw, []byte("data:")); got != 2 {
			t.Errorf("changed multi-data frame has %d data fields, want 2", got)
		}
		if !bytes.HasPrefix(frames[4].Raw, []byte("event: response.content_part.added\r\n")) {
			t.Errorf("changed multi-data frame lost event line: %q", frames[4].Raw)
		}
	})

	t.Run("enabled Anthropic Messages stays byte-verbatim", func(t *testing.T) {
		rec, result := run(t, endpoint.AnthropicMessages(), true)
		if got := rec.Body.String(); got != anthropicUpstream {
			t.Errorf("out-of-scope body = %q, want byte-verbatim %q", got, anthropicUpstream)
		}
		if result.Outcome != sse.OutcomeClean || result.Frames != 2 {
			t.Errorf("out-of-scope stream result = %#v, want clean with 2 frames", result)
		}
	})
}

func readForwardSSEFrames(t *testing.T, raw []byte) []sse.Frame {
	t.Helper()
	reader := sse.NewReader(bytes.NewReader(raw), nil)
	var frames []sse.Frame
	for {
		frame, err := reader.Read()
		if err == io.EOF {
			return frames
		}
		if err != nil {
			t.Fatal(err)
		}
		frames = append(frames, frame)
	}
}

func forwardSSEData(t *testing.T, raw []byte) []byte {
	t.Helper()
	var payload []byte
	found := false
	for _, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimSuffix(line, []byte("\r"))
		data, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		data = bytes.TrimPrefix(data, []byte(" "))
		if found {
			payload = append(payload, '\n')
		}
		payload = append(payload, data...)
		found = true
	}
	if !found {
		t.Fatalf("frame has no data field: %q", raw)
	}
	return payload
}

func TestStreamPolicyMapsStallToNativeTerminal(t *testing.T) {
	policy := streamPolicy(endpoint.AnthropicMessages(), time.Minute, 90*time.Second, 15*time.Second, sse.RealClock{}, nil)
	if policy.IdleTimeout != 90*time.Second {
		t.Fatalf("IdleTimeout = %v, want 90s", policy.IdleTimeout)
	}
	rec := httptest.NewRecorder()
	if err := policy.RenderError(rec, sse.OutcomeStall); err != nil {
		t.Fatalf("RenderError() error = %v", err)
	}
	const want = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"copilotd: upstream stream stalled\"}}\n\n"
	if got := rec.Body.String(); got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

func TestStreamPolicyMapsShimFailureToNativeTerminal(t *testing.T) {
	policy := streamPolicy(endpoint.AnthropicMessages(), time.Minute, 90*time.Second, 15*time.Second, sse.RealClock{}, nil)
	rec := httptest.NewRecorder()

	if err := policy.RenderError(rec, sse.OutcomeShimError); err != nil {
		t.Fatalf("RenderError() error = %v", err)
	}

	const want = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"copilotd: shim failed\"}}\n\n"
	if got := rec.Body.String(); got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

func TestStreamPolicySelectsEndpointTerminalAndKeepalive(t *testing.T) {
	tests := []struct {
		name          string
		ep            endpoint.HTTPForward
		wantKeepalive time.Duration
		terminalData  string
		terminal      map[string]bool
	}{
		{
			name:          "Anthropic forwards upstream pings without injection",
			ep:            endpoint.AnthropicMessages(),
			wantKeepalive: 0,
			terminal:      map[string]bool{"message_stop": true, "error": true},
		},
		{
			name:          "Chat Completions injects keepalive and ends on data",
			ep:            endpoint.OpenAIChatCompletions(),
			wantKeepalive: 17 * time.Second,
			terminalData:  "[DONE]",
		},
		{
			name:          "Responses injects keepalive and recognizes named terminal events",
			ep:            endpoint.OpenAIResponsesHTTP(),
			wantKeepalive: 17 * time.Second,
			terminal: map[string]bool{
				"response.completed":  true,
				"response.failed":     true,
				"response.incomplete": true,
				"error":               true,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			policy := streamPolicy(tc.ep, time.Minute, 90*time.Second, 17*time.Second, sse.RealClock{}, nil)
			if policy.KeepaliveInterval != tc.wantKeepalive {
				t.Errorf("KeepaliveInterval = %v, want %v", policy.KeepaliveInterval, tc.wantKeepalive)
			}
			if policy.TerminalData != tc.terminalData {
				t.Errorf("TerminalData = %q, want %q", policy.TerminalData, tc.terminalData)
			}
			for _, eventType := range []string{"message_stop", "response.completed", "response.failed", "response.incomplete", "error", "[DONE]", "unknown"} {
				if got, want := policy.Terminal(eventType), tc.terminal[eventType]; got != want {
					t.Errorf("Terminal(%q) = %t, want %t", eventType, got, want)
				}
			}
		})
	}
}

func TestNewUsesConfiguredStreamTimers(t *testing.T) {
	f := newTestForwarder(readyStub("https://upstream.invalid"), time.Minute, time.Minute, time.Minute, 37*time.Second, 13*time.Second, 1<<20, 1<<20, nil)
	if f.streamIdleTimeout != 37*time.Second {
		t.Errorf("streamIdleTimeout = %v, want 37s", f.streamIdleTimeout)
	}
	if f.streamKeepaliveInterval != 13*time.Second {
		t.Errorf("streamKeepaliveInterval = %v, want 13s", f.streamKeepaliveInterval)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type observedReadCloser struct {
	reader io.Reader
	reads  int
	closed bool
}

func (r *observedReadCloser) Read(p []byte) (int, error) {
	r.reads++
	return r.reader.Read(p)
}

func (r *observedReadCloser) Close() error {
	r.closed = true
	return nil
}

type manualHookClock struct {
	now   time.Time
	timer *manualHookTimer
}

type manualHookTimer struct {
	clock    *manualHookClock
	deadline time.Time
	callback func()
	active   bool
}

func newManualHookClock() *manualHookClock {
	return &manualHookClock{now: time.Unix(2_000, 0)}
}

func (c *manualHookClock) Now() time.Time { return c.now }

func (c *manualHookClock) AfterFunc(d time.Duration, callback func()) shim.Timer {
	c.timer = &manualHookTimer{clock: c, deadline: c.now.Add(d), callback: callback, active: true}
	return c.timer
}

func (c *manualHookClock) Advance(d time.Duration) {
	c.now = c.now.Add(d)
	if c.timer != nil && c.timer.active && !c.timer.deadline.After(c.now) {
		c.timer.active = false
		c.timer.callback()
	}
}

func (t *manualHookTimer) Stop() bool {
	wasActive := t.active
	t.active = false
	return wasActive
}

func (t *manualHookTimer) Reset(d time.Duration) bool {
	wasActive := t.active
	t.deadline = t.clock.now.Add(d)
	t.active = true
	return wasActive
}

type advancingEventShim struct {
	clock *manualHookClock
	delay time.Duration
}

func (s *advancingEventShim) TransformEvent(_ context.Context, frame sse.Frame) []sse.Frame {
	s.clock.Advance(s.delay)
	return []sse.Frame{frame}
}

type panickingEventShim struct {
	clock *manualHookClock
	delay time.Duration
}

func (s *panickingEventShim) TransformEvent(context.Context, sse.Frame) []sse.Frame {
	s.clock.Advance(s.delay)
	panic("SECRET-PANIC-VALUE")
}

type postTerminalPanickingEventShim struct {
	clock *manualHookClock
	delay time.Duration
}

func (s *postTerminalPanickingEventShim) TransformEvent(_ context.Context, frame sse.Frame) []sse.Frame {
	if frame.Type == "message_stop" || frame.Type == "interaction.completed" {
		return []sse.Frame{frame}
	}
	s.clock.Advance(s.delay)
	panic("SECRET-POST-TERMINAL-PANIC")
}

type holdingEventShim struct {
	held []sse.Frame
}

func (s *holdingEventShim) TransformEvent(_ context.Context, frame sse.Frame) []sse.Frame {
	s.held = append(s.held, frame)
	return nil
}

func (s *holdingEventShim) Finalize(context.Context) []sse.Frame {
	return s.held
}

type prefixingEventShim struct{}

func (*prefixingEventShim) TransformEvent(_ context.Context, frame sse.Frame) []sse.Frame {
	frame.Raw = append([]byte(": outer-transform\n"), frame.Raw...)
	return []sse.Frame{frame}
}

type finalizePanickingEventShim struct {
	clock *manualHookClock
	delay time.Duration
}

func (*finalizePanickingEventShim) TransformEvent(context.Context, sse.Frame) []sse.Frame {
	return nil
}

func (s *finalizePanickingEventShim) Finalize(context.Context) []sse.Frame {
	s.clock.Advance(s.delay)
	panic("SECRET-FINALIZE-PANIC")
}

func assertHookOverrunPair(t *testing.T, logText, shimName, hook string) {
	t.Helper()
	var states []string
	for _, line := range strings.Split(strings.TrimSpace(logText), "\n") {
		if !strings.Contains(line, `msg="shim hook overrun"`) || !strings.Contains(line, "shim="+shimName) || !strings.Contains(line, "hook="+hook) {
			continue
		}
		switch {
		case strings.Contains(line, "hook_state=in_flight"):
			states = append(states, "in_flight")
		case strings.Contains(line, "hook_state=panicked"):
			states = append(states, "panicked")
		}
	}
	if !reflect.DeepEqual(states, []string{"in_flight", "panicked"}) {
		t.Fatalf("Hook overrun states for %s/%s = %v, want [in_flight panicked]\n%s", shimName, hook, states, logText)
	}
}

func TestForwardUsesConfiguredHookOverrunThresholdAndCorrelatedContext(t *testing.T) {
	const (
		terminal          = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
		requestID         = "hook-overrun-request"
		upstreamRequestID = "hook-overrun-upstream"
	)
	threshold := 375 * time.Millisecond
	clock := newManualHookClock()
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type":                 {"text/event-stream"},
				upstreampolicy.RequestIDHeader: {upstreamRequestID},
			},
			Body:    io.NopCloser(strings.NewReader(terminal)),
			Request: r,
		}, nil
	})
	registry := shim.Registry{{
		Name:    "delayed-event",
		Enabled: true,
		New: func(context.Context, endpoint.Surface, endpoint.Route) any {
			return &advancingEventShim{clock: clock, delay: threshold}
		},
	}}
	var logs bytes.Buffer
	base, err := logging.NewWithWriter(&logs, config.ServeConfig{LogLevel: "info", LogFormat: "text"})
	if err != nil {
		t.Fatal(err)
	}
	provider := readyStub("https://upstream.invalid")
	caller := newStubCaller(provider, transport, time.Second, 1<<20, logging.ForComponent(base, "internal/upstream"))
	shimLogger := logging.ForComponent(base, "internal/shim")
	forwarder := New(caller, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, registry,
		logging.ForComponent(base, "internal/sse"), shimLogger, threshold, WithShimMonitorClock(clock))

	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"stream":true}`))
	requestCtx := logging.WithRequestID(req.Context(), requestID)
	requestCtx = logging.With(requestCtx,
		slog.String(logging.SurfaceKey, endpoint.Anthropic.String()),
		slog.String(logging.InboundKey, "POST /anthropic/v1/messages"),
	)
	ctx, summary := requestsummary.Begin(requestCtx, &recordingStreamOutcomeObserver{})
	req = req.WithContext(ctx)
	recorder := newDeadlineRecorder()

	forwarder.Handler(endpoint.AnthropicMessages())(recorder, req)
	publication := summary.Finish(requestsummary.ResponseResult{})

	if got := recorder.Body.String(); got != terminal {
		t.Fatalf("body = %q, want unchanged terminal %q", got, terminal)
	}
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
	overrunLines := []string{}
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if strings.Contains(line, `msg="shim hook overrun"`) {
			overrunLines = append(overrunLines, line)
		}
	}
	if len(overrunLines) != 2 {
		t.Fatalf("Hook overrun records = %d, want pair:\n%s", len(overrunLines), logs.String())
	}
	for _, line := range overrunLines {
		for _, want := range []string{
			"component=internal/shim", "shim=delayed-event", "hook=event_transform",
			"threshold=375ms", "request_id=" + requestID, "surface=anthropic",
			`inbound="POST /anthropic/v1/messages"`, "upstream_request_id=" + upstreamRequestID,
		} {
			if !strings.Contains(line, want) {
				t.Errorf("overrun record missing %q: %s", want, line)
			}
		}
	}
}

func TestForwardStreamShimPanicRendersNativeTerminalAndReleasesUpstream(t *testing.T) {
	const upstreamFrame = "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"secret\":\"must-not-leak\"}\n\n"
	threshold := 375 * time.Millisecond
	clock := newManualHookClock()
	body := &observedReadCloser{reader: strings.NewReader(upstreamFrame)}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       body,
			Request:    r,
		}, nil
	})
	registry := shim.Registry{{
		Name:    "panicking-event",
		Enabled: true,
		New: func(context.Context, endpoint.Surface, endpoint.Route) any {
			return &panickingEventShim{clock: clock, delay: threshold}
		},
	}}
	var logs bytes.Buffer
	logger, err := logging.NewWithWriter(&logs, config.ServeConfig{LogLevel: "info", LogFormat: "text"})
	if err != nil {
		t.Fatal(err)
	}
	f := newMonitoredStreamTestForwarder(readyStub("https://upstream.invalid"), transport, logger, registry, threshold, clock)
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"stream":true}`))
	ctx, stream := beginStreamPublication(req.Context())
	req = req.WithContext(ctx)
	rec := newDeadlineRecorder()

	f.Handler(endpoint.AnthropicMessages())(rec, req)

	const want = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"copilotd: shim failed\"}}\n\n"
	if got := rec.Body.String(); got != want {
		t.Errorf("body = %q, want one native shim terminal %q", got, want)
	}
	result, ok := stream.finish()
	if !ok || result.Outcome != sse.OutcomeShimError || result.Frames != 0 {
		t.Errorf("stream result = %#v, %t, want shim_error with zero transformed frames", result, ok)
	}
	if !body.closed {
		t.Error("upstream body is open after stream shim panic")
	}
	assertHookOverrunPair(t, logs.String(), "panicking-event", "event_transform")
	if strings.Contains(logs.String(), "SECRET-PANIC-VALUE") || strings.Contains(logs.String(), "must-not-leak") {
		t.Errorf("monitored panic logs leaked private data:\n%s", logs.String())
	}
}

func TestForwardSuppressesPostTerminalShimPanicAndRecordsIt(t *testing.T) {
	const terminal = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	const trailing = "event: vendor.trailing\ndata: SECRET-TRAILING-CONTENT\n\n"
	const requestID = "suppressed-shim-request-id"
	const upstreamRequestID = "suppressed-shim-upstream-id"
	threshold := 375 * time.Millisecond
	clock := newManualHookClock()
	body := &observedReadCloser{reader: strings.NewReader(terminal + trailing)}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type":                 {"text/event-stream"},
				upstreampolicy.RequestIDHeader: {upstreamRequestID},
			},
			Body:    body,
			Request: r,
		}, nil
	})
	registry := shim.Registry{{
		Name:    "post-terminal-panic",
		Enabled: true,
		New: func(context.Context, endpoint.Surface, endpoint.Route) any {
			return &postTerminalPanickingEventShim{clock: clock, delay: threshold}
		},
	}}
	var logs bytes.Buffer
	logger, err := logging.NewWithWriter(&logs, config.ServeConfig{LogLevel: "info", LogFormat: "text"})
	if err != nil {
		t.Fatal(err)
	}
	f := newMonitoredStreamTestForwarder(readyStub("https://upstream.invalid"), transport, logger, registry, threshold, clock)
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"stream":true}`))
	ctx, stream := beginStreamPublication(logging.WithRequestID(req.Context(), requestID))
	req = req.WithContext(ctx)
	rec := newDeadlineRecorder()

	f.Handler(endpoint.AnthropicMessages())(rec, req)

	if got := rec.Body.String(); got != terminal {
		t.Errorf("body = %q, want only upstream terminal %q", got, terminal)
	}
	result, ok := stream.finish()
	if !ok || result.Outcome != sse.OutcomeClean || result.Frames != 1 {
		t.Errorf("stream result = %#v, %t, want clean with one terminal frame", result, ok)
	}
	if got := f.SuppressedShimErrorCount(); got != 1 {
		t.Errorf("suppressed shim panic count = %d, want 1", got)
	}
	logText := logs.String()
	if !strings.Contains(logText, "suppressed post-terminal shim error") || !strings.Contains(logText, "stage=transform") || !strings.Contains(logText, "request_id="+requestID) || !strings.Contains(logText, "upstream_request_id="+upstreamRequestID) {
		t.Errorf("warning = %q, want suppression metadata", logText)
	}
	assertHookOverrunPair(t, logText, "post-terminal-panic", "event_transform")
	for _, secret := range []string{"SECRET-POST-TERMINAL-PANIC", "SECRET-TRAILING-CONTENT"} {
		if strings.Contains(logText, secret) {
			t.Errorf("warning leaked %q: %s", secret, logText)
		}
	}
	if !body.closed {
		t.Error("upstream body is open after suppressed shim panic")
	}
}

func TestForwardComposesHeldFinalizeOutputThroughOuterShim(t *testing.T) {
	const terminal = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	body := &observedReadCloser{reader: strings.NewReader(terminal)}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       body,
			Request:    r,
		}, nil
	})
	registry := shim.Registry{
		{Name: "outer-prefix", Enabled: true, New: func(context.Context, endpoint.Surface, endpoint.Route) any { return &prefixingEventShim{} }},
		{Name: "inner-hold", Enabled: true, New: func(context.Context, endpoint.Surface, endpoint.Route) any { return &holdingEventShim{} }},
	}
	f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, registry)
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"stream":true}`))
	ctx, stream := beginStreamPublication(req.Context())
	req = req.WithContext(ctx)
	rec := newDeadlineRecorder()

	f.Handler(endpoint.AnthropicMessages())(rec, req)

	want := ": outer-transform\n" + terminal
	if got := rec.Body.String(); got != want {
		t.Errorf("body = %q, want fully composed held terminal %q", got, want)
	}
	result, ok := stream.finish()
	if !ok || result.Outcome != sse.OutcomeClean || result.Frames != 1 {
		t.Errorf("stream result = %#v, %t, want clean with one finalized frame", result, ok)
	}
	if !body.closed {
		t.Error("upstream body is open after finalized stream")
	}
}

func TestForwardFinalizePanicRendersNativeTerminalAndReleasesUpstream(t *testing.T) {
	const upstreamFrame = "event: content_block_delta\ndata: {\"type\":\"content_block_delta\"}\n\n"
	threshold := 375 * time.Millisecond
	clock := newManualHookClock()
	body := &observedReadCloser{reader: strings.NewReader(upstreamFrame)}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       body,
			Request:    r,
		}, nil
	})
	registry := shim.Registry{{
		Name:    "finalize-panic",
		Enabled: true,
		New: func(context.Context, endpoint.Surface, endpoint.Route) any {
			return &finalizePanickingEventShim{clock: clock, delay: threshold}
		},
	}}
	var logs bytes.Buffer
	logger, err := logging.NewWithWriter(&logs, config.ServeConfig{LogLevel: "info", LogFormat: "text"})
	if err != nil {
		t.Fatal(err)
	}
	f := newMonitoredStreamTestForwarder(readyStub("https://upstream.invalid"), transport, logger, registry, threshold, clock)
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"stream":true}`))
	ctx, stream := beginStreamPublication(req.Context())
	req = req.WithContext(ctx)
	rec := newDeadlineRecorder()

	f.Handler(endpoint.AnthropicMessages())(rec, req)

	const want = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"copilotd: shim failed\"}}\n\n"
	if got := rec.Body.String(); got != want {
		t.Errorf("body = %q, want one native shim terminal %q", got, want)
	}
	result, ok := stream.finish()
	if !ok || result.Outcome != sse.OutcomeShimError || result.Frames != 0 {
		t.Errorf("stream result = %#v, %t, want shim_error with no partial frames", result, ok)
	}
	if !body.closed {
		t.Error("upstream body is open after Finalize panic")
	}
	assertHookOverrunPair(t, logs.String(), "finalize-panic", "stream_finalize")
}

func TestForwardEndpointContractControlsEventStreamProcessing(t *testing.T) {
	const (
		countTokensBody = `{"input_tokens":17}`
		anthropicBody   = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
		openAIBody      = "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n"
	)
	tests := []struct {
		name       string
		ep         endpoint.HTTPForward
		body       string
		wantPumped bool
	}{
		{
			name: "Anthropic Count Tokens stays verbatim when upstream mislabels JSON as an event stream",
			ep:   endpoint.AnthropicCountTokens(),
			body: countTokensBody,
		},
		{
			name:       "Anthropic Messages pumps an event stream allowed by its contract",
			ep:         endpoint.AnthropicMessages(),
			body:       anthropicBody,
			wantPumped: true,
		},
		{
			name:       "OpenAI Responses pumps an event stream allowed by its contract",
			ep:         endpoint.OpenAIResponsesHTTP(),
			body:       openAIBody,
			wantPumped: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"Content-Type":   {"text/event-stream"},
						"Content-Length": {strconv.Itoa(len(tc.body))},
					},
					Body:    io.NopCloser(strings.NewReader(tc.body)),
					Request: r,
				}, nil
			})
			f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)
			req := httptest.NewRequest(http.MethodPost, "/provider/route", strings.NewReader(`{}`))
			ctx, stream := beginStreamPublication(req.Context())
			req = req.WithContext(ctx)
			rec := newDeadlineRecorder()

			f.Handler(tc.ep)(rec, req)

			if got := rec.Body.String(); got != tc.body {
				t.Errorf("body = %q, want upstream bytes verbatim %q", got, tc.body)
			}
			result, pumped := stream.finish()
			if pumped != tc.wantPumped {
				t.Errorf("SSE pump recorded result = %t, want %t (result %#v)", pumped, tc.wantPumped, result)
			}
			if tc.wantPumped {
				if result.Outcome != sse.OutcomeClean || result.Frames != 1 {
					t.Errorf("stream result = %#v, want clean one-frame terminal", result)
				}
				if got := rec.Header().Get("Content-Length"); got != "" {
					t.Errorf("Content-Length = %q, want stripped by SSE pump", got)
				}
			} else if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(tc.body)) {
				t.Errorf("Content-Length = %q, want buffered upstream value %d", got, len(tc.body))
			}
		})
	}
}

func TestForwardParameterizedEventStreamUsesPump(t *testing.T) {
	const upstreamFrame = "event: content_block_delta\ndata: {\"type\":\"content_block_delta\"}\n\n"
	const synthesized = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"copilotd: upstream stream ended before a terminal event\"}}\n\n"
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusAccepted,
			Header: http.Header{
				"Content-Type":      {"text/event-stream; charset=utf-8"},
				"Content-Length":    {"65"},
				"X-Upstream-Marker": {"present"},
				"Connection":        {"X-Upstream-Hop"},
				"X-Upstream-Hop":    {"must-not-cross"},
			},
			Body:    io.NopCloser(strings.NewReader(upstreamFrame)),
			Request: r,
		}, nil
	})
	f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)
	downstream := httptest.NewServer(f.Handler(endpoint.AnthropicMessages()))
	defer downstream.Close()

	resp, err := http.Post(downstream.URL, "application/json", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}

	if resp.StatusCode != http.StatusAccepted {
		t.Errorf("status = %d, want upstream 202", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "text/event-stream; charset=utf-8" {
		t.Errorf("Content-Type = %q, want parameterized upstream value", got)
	}
	if got := resp.Header.Get("Content-Length"); got != "" {
		t.Errorf("Content-Length = %q, want stripped for streaming response", got)
	}
	if got := resp.Header.Get("X-Upstream-Marker"); got != "present" {
		t.Errorf("X-Upstream-Marker = %q, want present", got)
	}
	if got := resp.Header.Get("Connection"); got != "" {
		t.Errorf("Connection = %q, want hop-by-hop header stripped", got)
	}
	if got := resp.Header.Get("X-Upstream-Hop"); got != "" {
		t.Errorf("X-Upstream-Hop = %q, want Connection-listed header stripped", got)
	}
	if got := string(body); got != upstreamFrame+synthesized {
		t.Errorf("body = %q, want upstream frame followed by native synthesized terminal %q", got, upstreamFrame+synthesized)
	}
}

func TestForwardRemovesExplicitIdentityEncodingFromEventStream(t *testing.T) {
	const terminal = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusAccepted,
			Header: http.Header{
				"Content-Type":     {"text/event-stream"},
				"Content-Encoding": {"  IdEnTiTy\t"},
			},
			Body:    io.NopCloser(strings.NewReader(terminal)),
			Request: r,
		}, nil
	})
	f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"stream":true}`))
	rec := newDeadlineRecorder()

	f.Handler(endpoint.AnthropicMessages())(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Errorf("status = %d, want upstream 202", rec.Code)
	}
	if got := rec.Header().Values("Content-Encoding"); len(got) != 0 {
		t.Errorf("downstream Content-Encoding values = %q, want absent for explicit identity", got)
	}
	if got := rec.Body.String(); got != terminal {
		t.Errorf("body = %q, want terminal frame verbatim %q", got, terminal)
	}
}

func TestForwardRejectsUnsupportedEventStreamEncodingBeforeCommit(t *testing.T) {
	const message = "upstream returned unsupported Content-Encoding for an event stream"
	const anthropicError = `{"type":"error","error":{"type":"api_error","message":"` + message + `"}}`
	const openAIError = `{"error":{"message":"` + message + `","type":"api_error","code":null,"param":null}}`
	tests := []struct {
		name      string
		ep        endpoint.HTTPForward
		encodings []string
		wantBody  string
	}{
		{
			name:      "Anthropic rejects gzip",
			ep:        endpoint.AnthropicMessages(),
			encodings: []string{"gzip"},
			wantBody:  anthropicError,
		},
		{
			name:      "OpenAI rejects another coding in its native envelope",
			ep:        endpoint.OpenAIResponsesHTTP(),
			encodings: []string{"br"},
			wantBody:  openAIError,
		},
		{
			name:      "rejects comma-separated coding chain",
			ep:        endpoint.AnthropicMessages(),
			encodings: []string{"identity, gzip"},
			wantBody:  anthropicError,
		},
		{
			name:      "rejects explicit empty value",
			ep:        endpoint.AnthropicMessages(),
			encodings: []string{""},
			wantBody:  anthropicError,
		},
		{
			name:      "rejects repeated identity fields",
			ep:        endpoint.AnthropicMessages(),
			encodings: []string{"identity", "identity"},
			wantBody:  anthropicError,
		},
		{
			name:      "rejects repeated different fields",
			ep:        endpoint.AnthropicMessages(),
			encodings: []string{"identity", "gzip"},
			wantBody:  anthropicError,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			upstreamBody := &observedReadCloser{reader: strings.NewReader("upstream-secret-body")}
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusTeapot,
					Header: http.Header{
						"Content-Type":      {"text/event-stream"},
						"Content-Encoding":  append([]string(nil), tc.encodings...),
						"X-Upstream-Secret": {"must-not-leak"},
					},
					Body:    upstreamBody,
					Request: r,
				}, nil
			})
			f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)
			req := httptest.NewRequest(http.MethodPost, "/provider/route", strings.NewReader(`{"stream":true}`))
			rec := newDeadlineRecorder()

			f.Handler(tc.ep)(rec, req)

			if rec.Code != http.StatusBadGateway {
				t.Errorf("status = %d, want copilotd-originated 502", rec.Code)
			}
			if got := rec.Header().Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", got)
			}
			if got := rec.Header().Values("Content-Encoding"); len(got) != 0 {
				t.Errorf("rejected upstream Content-Encoding leaked downstream: %q", got)
			}
			if got := rec.Header().Get("X-Upstream-Secret"); got != "" {
				t.Errorf("rejected upstream header leaked downstream: %q", got)
			}
			if got := rec.Body.String(); got != tc.wantBody {
				t.Errorf("body = %q, want native error %q", got, tc.wantBody)
			}
			if upstreamBody.reads != 0 {
				t.Errorf("upstream body reads = %d, want zero before rejection", upstreamBody.reads)
			}
			if !upstreamBody.closed {
				t.Error("upstream body was not closed after rejection")
			}
		})
	}
}

func TestForwardKeepsCompressedBufferedResponseOpaque(t *testing.T) {
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	if _, err := zw.Write([]byte(`{"opaque":true}`)); err != nil {
		t.Fatalf("compress fixture: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("finish compressed fixture: %v", err)
	}
	wantBody := append([]byte(nil), compressed.Bytes()...)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("X-Upstream-Marker", "present")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(wantBody)
	}))
	defer upstream.Close()

	f := newTestForwarder(readyStub(upstream.URL), 5*time.Second, 5*time.Second, 5*time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{}`))
	rec := newDeadlineRecorder()

	f.Handler(endpoint.AnthropicMessages())(rec, req)

	if rec.Code != http.StatusPartialContent {
		t.Errorf("status = %d, want upstream 206", rec.Code)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Errorf("Content-Encoding = %q, want gzip", got)
	}
	if got := rec.Header().Get("X-Upstream-Marker"); got != "present" {
		t.Errorf("X-Upstream-Marker = %q, want present", got)
	}
	if got := rec.Body.Bytes(); !bytes.Equal(got, wantBody) {
		t.Errorf("body = %x, want compressed upstream bytes %x", got, wantBody)
	}
}

type recordingStreamOutcomeObserver struct {
	surface string
	outcome sse.Outcome
	count   int
}

func (o *recordingStreamOutcomeObserver) ObserveStreamOutcome(surface string, outcome sse.Outcome) {
	o.surface = surface
	o.outcome = outcome
	o.count++
}

type streamPublication struct {
	summary  *requestsummary.Summary
	observer *recordingStreamOutcomeObserver
}

func beginStreamPublication(ctx context.Context) (context.Context, streamPublication) {
	observer := &recordingStreamOutcomeObserver{}
	ctx, summary := requestsummary.Begin(ctx, observer)
	return ctx, streamPublication{summary: summary, observer: observer}
}

func (p streamPublication) finish() (requestsummary.StreamResult, bool) {
	publication := p.summary.Finish(requestsummary.ResponseResult{})
	result := requestsummary.StreamResult{Surface: p.observer.surface, Outcome: p.observer.outcome}
	for _, attr := range publication.Attrs {
		switch attr.Key {
		case logging.FramesKey:
			result.Frames = int(attr.Value.Int64())
		case logging.FallbacksKey:
			result.Fallbacks = int(attr.Value.Int64())
		case logging.KeepalivesKey:
			result.Keepalives = int(attr.Value.Int64())
		}
	}
	return result, p.observer.count == 1
}

func TestForwardPublishesActualPumpResult(t *testing.T) {
	const first = "event: content_block_delta\ndata: {\"type\":\"content_block_delta\"}\n\n"
	const terminal = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(first + terminal)),
			Request:    r,
		}, nil
	})
	f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"stream":true}`))
	observer := &recordingStreamOutcomeObserver{}
	ctx, summary := requestsummary.Begin(req.Context(), observer)
	req = req.WithContext(ctx)

	f.Handler(endpoint.AnthropicMessages())(newDeadlineRecorder(), req)

	publication := summary.Finish(requestsummary.ResponseResult{})
	wantAttrs := []slog.Attr{
		slog.String(logging.MethodKey, ""),
		slog.Int(logging.StatusKey, 0),
		slog.Int64(logging.BytesKey, 0),
		slog.Duration(logging.DurationKey, 0),
		slog.String(logging.OutcomeKey, "clean"),
		slog.Int(logging.FramesKey, 2),
		slog.Int(logging.FallbacksKey, 0),
		slog.Int(logging.HookOverrunsKey, 0),
	}
	if !reflect.DeepEqual(publication.Attrs, wantAttrs) {
		t.Errorf("summary attrs = %#v, want pump projection %#v", publication.Attrs, wantAttrs)
	}
	if observer.count != 1 || observer.surface != "anthropic" || observer.outcome != sse.OutcomeClean {
		t.Errorf("stream observation = count %d surface %q outcome %q, want 1 anthropic clean", observer.count, observer.surface, observer.outcome)
	}
}

func TestForwardReportsDataTypeFallbacks(t *testing.T) {
	const terminal = "data: {\"type\":\"message_stop\"}\n\n"
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(terminal)),
			Request:    r,
		}, nil
	})
	f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"stream":true}`))
	ctx, stream := beginStreamPublication(req.Context())
	req = req.WithContext(ctx)

	f.Handler(endpoint.AnthropicMessages())(newDeadlineRecorder(), req)

	if got := f.fallbacks.Count(); got != 1 {
		t.Errorf("fallback count = %d, want 1 for data-only frame", got)
	}
	result, ok := stream.finish()
	if !ok {
		t.Fatal("stream summary is empty")
	}
	if result.Fallbacks != 1 {
		t.Errorf("stream fallback count = %d, want 1 for data-only frame", result.Fallbacks)
	}
}

func googleStreamForwarder(body io.ReadCloser, registry shim.Registry) *Forwarder {
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusCreated,
			Header:     http.Header{"Content-Type": {"text/event-stream; charset=utf-8"}},
			Body:       body, Request: r,
		}, nil
	})
	return newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Minute, time.Minute, 25*time.Second, 10*time.Second, 1<<20, 1<<20, registry)
}

func TestGoogleStreamIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		body, upstream := io.Pipe()
		defer upstream.Close()
		f := googleStreamForwarder(body, nil)
		ctx, stream := beginStreamPublication(t.Context())
		req := httptest.NewRequestWithContext(ctx, "POST", "/google/v1/interactions", nil)
		rec := newDeadlineRecorder()
		start := time.Now()
		f.Handler(endpoint.GoogleInteractions())(rec, req)

		const want = ":\n\n:\n\nevent: error\ndata: " + `{"event_type":"error","error":{"code":"gateway_timeout","message":"copilotd: upstream stream stalled"}}` + "\n\n"
		if got := time.Since(start); got != 25*time.Second || rec.Body.String() != want {
			t.Errorf("after %s got %q, want two keepalives then a stall at 25s", got, rec.Body)
		}
		if result, ok := stream.finish(); !ok || result.Outcome != sse.OutcomeStall || result.Frames != 0 || result.Keepalives != 2 {
			t.Errorf("idle stream result = %+v", result)
		}
	})
}

func TestGoogleStreamDrainsLateTrailerWithoutKeepalives(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const terminal = "event: interaction.completed\ndata: {}\n\n"
		const trailer = "event: done\ndata: [DONE]\n\n"
		body, upstream := io.Pipe()
		f := googleStreamForwarder(body, nil)
		rec := newDeadlineRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.Handler(endpoint.GoogleInteractions())(rec, httptest.NewRequest("POST", "/google/v1/interactions", nil))
		}()
		_, _ = io.WriteString(upstream, terminal)
		time.Sleep(15 * time.Second) // Past the keepalive tick, before the upstream stall deadline.
		_, _ = io.WriteString(upstream, trailer)
		upstream.Close()
		<-done
		if got := rec.Body.String(); got != terminal+trailer {
			t.Errorf("expected delayed trailer with no idle comment; got %q", got)
		}
	})
}

func TestGoogleStreamTerminals(t *testing.T) {
	const completed = "event: interaction.completed\ndata: " + `{"event_type":"interaction.completed","interaction":{"status":"failed"}}` + "\n\n"
	const done = "event: done\r\ndata: [DONE]\r\n\r\n"
	const truncated = "event: error\ndata: " + `{"event_type":"error","error":{"code":"api_error","message":"copilotd: upstream stream ended before a terminal event"}}` + "\n\n"
	for _, tc := range []struct {
		name, wire, suffix string
		outcome            sse.Outcome
		fallbacks          int
	}{
		{"failed interaction", completed, "", sse.OutcomeClean, 0},
		{"optional trailer", completed + done, "", sse.OutcomeClean, 0},
		{"upstream error", "event: error\ndata: {\"event_type\":\"error\"}\n\n", "", sse.OutcomeClean, 0},
		{"empty event", "event:\ndata: {\"event_type\":\"interaction.completed\"}\n\n", "", sse.OutcomeClean, 1},
		{"bare event resets delta", "event: step.delta\nevent\ndata: {\"event_type\":\"interaction.completed\"}\n\n", "", sse.OutcomeClean, 1},
		{"bare event resets terminal", "event: interaction.completed\nevent\ndata: {\"event_type\":\"step.delta\"}\n\n", truncated, sse.OutcomeSynthesized, 1},
		{"not data.type", "data: {\"type\":\"error\"}\n\n", truncated, sse.OutcomeSynthesized, 1},
		{"trailer alone", done, truncated, sse.OutcomeSynthesized, 0},
		{"data alone", "data: [DONE]\n\n", truncated, sse.OutcomeSynthesized, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := googleStreamForwarder(io.NopCloser(strings.NewReader(tc.wire)), nil)
			ctx, stream := beginStreamPublication(t.Context())
			req := httptest.NewRequestWithContext(ctx, "POST", "/google/v1/interactions", nil)
			rec := newDeadlineRecorder()
			f.Handler(endpoint.GoogleInteractions())(rec, req)
			if rec.Code != 201 || rec.Body.String() != tc.wire+tc.suffix {
				t.Errorf("got %d %q, want 201 %q", rec.Code, rec.Body, tc.wire+tc.suffix)
			}
			if got, ok := stream.finish(); !ok || got.Surface != "google" || got.Outcome != tc.outcome || got.Fallbacks != tc.fallbacks {
				t.Errorf("got %+v, want google %s with %d fallbacks", got, tc.outcome, tc.fallbacks)
			}
		})
	}
}

func TestGoogleStreamShimPanic(t *testing.T) {
	const terminal = "event: interaction.completed\ndata: {}\n\n"
	const trailer = "event: done\ndata: [DONE]\n\n"
	const failure = "event: error\ndata: " + `{"event_type":"error","error":{"code":"api_error","message":"copilotd: shim failed"}}` + "\n\n"
	for _, tc := range []struct {
		name, wire, want string
		outcome          sse.Outcome
		suppressed       uint64
	}{
		{"before terminal", trailer, failure, sse.OutcomeShimError, 0},
		{"after terminal", terminal + trailer, terminal, sse.OutcomeClean, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := shim.Registry{{Name: "panic", Enabled: true, New: func(context.Context, endpoint.Surface, endpoint.Route) any {
				return &postTerminalPanickingEventShim{clock: newManualHookClock()}
			}}}
			f := googleStreamForwarder(io.NopCloser(strings.NewReader(tc.wire)), registry)
			ctx, stream := beginStreamPublication(t.Context())
			rec := newDeadlineRecorder()
			f.Handler(endpoint.GoogleInteractions())(rec, httptest.NewRequestWithContext(ctx, "POST", "/google/v1/interactions", nil))
			got, ok := stream.finish()
			if !ok || got.Outcome != tc.outcome || rec.Body.String() != tc.want || f.SuppressedShimErrorCount() != tc.suppressed {
				t.Errorf("result=%+v body=%q suppressed=%d", got, rec.Body, f.SuppressedShimErrorCount())
			}
		})
	}
}

func TestGoogleStreamInterrupted(t *testing.T) {
	const first = "event: step.delta\ndata: {}\n\n"
	const failure = "event: error\ndata: " + `{"event_type":"error","error":{"code":"api_error","message":"copilotd: upstream stream failed"}}` + "\n\n"
	for _, outcome := range []sse.Outcome{sse.OutcomeClientCancel, sse.OutcomeUpstreamError} {
		t.Run(string(outcome), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				body, upstream := io.Pipe()
				defer upstream.Close()
				f := googleStreamForwarder(body, nil)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ctx, stream := beginStreamPublication(ctx)
				rec := newDeadlineRecorder()
				go f.Handler(endpoint.GoogleInteractions())(rec, httptest.NewRequestWithContext(ctx, "POST", "/google/v1/interactions", nil))
				_, _ = io.WriteString(upstream, first)
				synctest.Wait()
				want := first
				if outcome == sse.OutcomeClientCancel {
					cancel()
				} else {
					upstream.CloseWithError(io.ErrUnexpectedEOF)
					want += failure
				}
				synctest.Wait()
				if got, ok := stream.finish(); !ok || got.Outcome != outcome || rec.Body.String() != want {
					t.Errorf("result=%+v body=%q, want %s %q", got, rec.Body, outcome, want)
				}
			})
		})
	}
}

func TestForwardOpenAITerminalsAreVerbatimAndNeverDoubled(t *testing.T) {
	for _, eventType := range []string{"response.completed", "response.failed", "response.incomplete", "error"} {
		t.Run(eventType, func(t *testing.T) {
			raw := "event: " + eventType + "\ndata: {\"type\":\"" + eventType + "\",\"unknown\":true}\n\n"
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(raw)),
					Request:    r,
				}, nil
			})
			f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)
			req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(`{"stream":true}`))
			ctx, stream := beginStreamPublication(req.Context())
			req = req.WithContext(ctx)
			rec := newDeadlineRecorder()

			f.Handler(endpoint.OpenAIResponsesHTTP())(rec, req)

			if got := rec.Body.String(); got != raw {
				t.Errorf("body = %q, want exact terminal %q with no synthesized duplicate", got, raw)
			}
			got, ok := stream.finish()
			if !ok {
				t.Fatal("stream summary is empty")
			}
			if got.Outcome != sse.OutcomeClean || got.Frames != 1 {
				t.Errorf("stream result = %#v, want clean one-frame terminal", got)
			}
		})
	}
}

func TestForwardLeavesStreamSummaryEmptyForBufferedResponse(t *testing.T) {
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
			Request:    r,
		}, nil
	})
	f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"stream":false}`))
	ctx, stream := beginStreamPublication(req.Context())
	req = req.WithContext(ctx)

	f.Handler(endpoint.AnthropicMessages())(newDeadlineRecorder(), req)

	if got, ok := stream.finish(); ok {
		t.Errorf("buffered response published stream result %#v, want no result", got)
	}
}

func TestForwardPublishesCanonicalOpenAIStreamSurface(t *testing.T) {
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    r,
		}, nil
	})
	f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(`{"stream":true}`))
	ctx, stream := beginStreamPublication(req.Context())
	req = req.WithContext(ctx)

	f.Handler(endpoint.OpenAIResponsesHTTP())(newDeadlineRecorder(), req)

	got, ok := stream.finish()
	if !ok {
		t.Fatal("OpenAI stream summary is empty")
	}
	if got.Surface != "openai" {
		t.Errorf("OpenAI stream surface = %q, want canonical openai", got.Surface)
	}
}

func anthropicErrorType(t *testing.T, body []byte) string {
	t.Helper()
	var response struct {
		Type  string `json:"type"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &response); err != nil || response.Type != "error" {
		t.Fatalf("body is not Anthropic-shaped: %s", body)
	}
	return response.Error.Type
}

type deadlineRecorder struct {
	*httptest.ResponseRecorder
}

func newDeadlineRecorder() *deadlineRecorder {
	return &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
}

func (r *deadlineRecorder) SetWriteDeadline(time.Time) error { return nil }

// readyStub returns a ready Static provider whose Credential points at baseURL
// and carries a fixed impersonation set and Copilot token.
func readyStub(baseURL string) *identity.Static {
	return identity.NewStatic(identity.Credential{
		BaseURL: baseURL,
		Token:   "copilot-token",
		Headers: http.Header{
			"Copilot-Integration-Id": {"vscode-chat"},
			"Editor-Version":         {"vscode/1.104.1"},
		},
	}, true)
}

func TestForwardPreservesRawQueryOnCurrentRoutes(t *testing.T) {
	var gotRequestURI string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRequestURI = r.RequestURI
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	f := newTestForwarder(readyStub(upstream.URL), 5*time.Second, 5*time.Second, 5*time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)
	tests := []struct {
		name           string
		inboundTarget  string
		ep             endpoint.HTTPForward
		fragment       string
		wantRequestURI string
	}{
		{
			name:           "Anthropic messages",
			inboundTarget:  "/anthropic/v1/messages?beta=true",
			ep:             endpoint.AnthropicMessages(),
			wantRequestURI: "/v1/messages?beta=true",
		},
		{
			name:           "Anthropic token counting keeps order duplicates escapes and value forms",
			inboundTarget:  "/anthropic/v1/messages/count_tokens?tag=first&tag=second&escaped=%2f%2F&flag&empty=",
			ep:             endpoint.AnthropicCountTokens(),
			wantRequestURI: "/v1/messages/count_tokens?tag=first&tag=second&escaped=%2f%2F&flag&empty=",
		},
		{
			name:           "OpenAI Responses",
			inboundTarget:  "/openai/v1/responses?include=output%2ftext&include=usage",
			ep:             endpoint.OpenAIResponsesHTTP(),
			wantRequestURI: "/responses?include=output%2ftext&include=usage",
		},
		{
			name:           "no query stays absent and fragment is omitted",
			inboundTarget:  "/openai/v1/responses",
			ep:             endpoint.OpenAIResponsesHTTP(),
			fragment:       "client-only",
			wantRequestURI: "/responses",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotRequestURI = ""
			req := httptest.NewRequest(http.MethodPost, tc.inboundTarget, strings.NewReader(`{}`))
			req.URL.Fragment = tc.fragment
			rec := newDeadlineRecorder()

			f.Handler(tc.ep)(rec, req)

			if rec.Code != http.StatusNoContent {
				t.Fatalf("status = %d, want upstream 204", rec.Code)
			}
			if gotRequestURI != tc.wantRequestURI {
				t.Errorf("upstream RequestURI = %q, want %q", gotRequestURI, tc.wantRequestURI)
			}
		})
	}
}

func TestForwardPreservesBareQueryMarker(t *testing.T) {
	var gotRequestURI string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRequestURI = r.RequestURI
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	f := newTestForwarder(readyStub(upstream.URL), 5*time.Second, 5*time.Second, 5*time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages?", strings.NewReader(`{}`))
	rec := newDeadlineRecorder()

	f.Handler(endpoint.AnthropicMessages())(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want upstream 204", rec.Code)
	}
	if gotRequestURI != "/v1/messages?" {
		t.Errorf("upstream RequestURI = %q, want %q", gotRequestURI, "/v1/messages?")
	}
}

func TestForwardRequestsIdentityEncodingOnCurrentRoutes(t *testing.T) {
	var gotAcceptEncoding []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAcceptEncoding = append([]string(nil), r.Header.Values("Accept-Encoding")...)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	f := newTestForwarder(readyStub(upstream.URL), 5*time.Second, 5*time.Second, 5*time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)
	tests := []struct {
		name          string
		inboundTarget string
		ep            endpoint.HTTPForward
		clientValues  []string
	}{
		{
			name:          "Anthropic messages replaces a mixed client value",
			inboundTarget: "/anthropic/v1/messages",
			ep:            endpoint.AnthropicMessages(),
			clientValues:  []string{"gzip, br"},
		},
		{
			name:          "Anthropic token counting replaces repeated client values",
			inboundTarget: "/anthropic/v1/messages/count_tokens",
			ep:            endpoint.AnthropicCountTokens(),
			clientValues:  []string{"gzip", "identity"},
		},
		{
			name:          "OpenAI Responses sets identity when client value is absent",
			inboundTarget: "/openai/v1/responses",
			ep:            endpoint.OpenAIResponsesHTTP(),
		},
		{
			name:          "client value is not parsed or rejected",
			inboundTarget: "/openai/v1/responses",
			ep:            endpoint.OpenAIResponsesHTTP(),
			clientValues:  []string{"definitely-not-a-content-coding"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotAcceptEncoding = nil
			req := httptest.NewRequest(http.MethodPost, tc.inboundTarget, strings.NewReader(`{}`))
			if tc.clientValues != nil {
				req.Header["Accept-Encoding"] = append([]string(nil), tc.clientValues...)
			}
			rec := newDeadlineRecorder()

			f.Handler(tc.ep)(rec, req)

			if rec.Code != http.StatusNoContent {
				t.Fatalf("status = %d, want upstream 204", rec.Code)
			}
			if len(gotAcceptEncoding) != 1 || gotAcceptEncoding[0] != "identity" {
				t.Errorf("upstream Accept-Encoding values = %q, want exactly [identity]", gotAcceptEncoding)
			}
		})
	}
}

// TestForwardVerbatimAndHeaderPolicy is the round-trip proof: the original body
// reaches the upstream unchanged, the denylist strips the inbound API key while
// setting the Copilot Authorization, impersonation, and correlation id, other
// client headers pass through, and the upstream response is copied back verbatim.
func TestForwardVerbatimAndHeaderPolicy(t *testing.T) {
	var gotHeaders http.Header
	var gotBody []byte
	var gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		gotBody, _ = io.ReadAll(r.Body)
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Upstream-Marker", "present")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"msg_1","ok":true}`)
	}))
	defer upstream.Close()

	f := newTestForwarder(readyStub(upstream.URL), 5*time.Second, 5*time.Second, 5*time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)

	const reqBody = `{"model":"claude-3-5-sonnet","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer inbound-api-key") // must be stripped
	req.Header.Set("X-Api-Key", "inbound-api-key")            // must be stripped
	req.Header.Set("X-Goog-Api-Key", "google-api-key")        // must be stripped
	req.Header.Set("Content-Type", "application/json")        // passthrough
	req.Header.Set("Anthropic-Version", "2023-06-01")         // passthrough
	req.Header.Set("Editor-Version", "client-supplied")       // replaced by impersonation
	req.Header.Set("Connection", "X-Drop-Me")                 // hop-by-hop listing
	req.Header.Set("X-Drop-Me", "should-not-cross")
	req = req.WithContext(logging.WithRequestID(req.Context(), "rid-fwd"))

	rec := newDeadlineRecorder()
	f.Handler(endpoint.AnthropicMessages())(rec, req)

	// Response copied back verbatim.
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Body.String(); got != `{"id":"msg_1","ok":true}` {
		t.Errorf("body = %q, want the upstream body verbatim", got)
	}
	if m := rec.Header().Get("X-Upstream-Marker"); m != "present" {
		t.Errorf("upstream response header not copied back: %q", m)
	}

	// Original bytes and path.
	if string(gotBody) != reqBody {
		t.Errorf("upstream body = %q, want the original bytes %q", gotBody, reqBody)
	}
	if gotPath != "/v1/messages" {
		t.Errorf("upstream path = %q, want /v1/messages", gotPath)
	}

	// Header policy.
	if auth := gotHeaders.Get("Authorization"); auth != "Bearer copilot-token" {
		t.Errorf("upstream Authorization = %q, want Bearer copilot-token", auth)
	}
	for _, name := range []string{"X-Api-Key", "X-Goog-Api-Key"} {
		if gotHeaders.Values(name) != nil {
			t.Errorf("%s leaked upstream", name)
		}
	}
	if v := gotHeaders.Get("Copilot-Integration-Id"); v != "vscode-chat" {
		t.Errorf("upstream Copilot-Integration-Id = %q, want vscode-chat", v)
	}
	if v := gotHeaders.Get("Editor-Version"); v != "vscode/1.104.1" {
		t.Errorf("upstream Editor-Version = %q, want the impersonation value", v)
	}
	if v := gotHeaders.Get("Anthropic-Version"); v != "2023-06-01" {
		t.Errorf("upstream Anthropic-Version = %q, want it passed through", v)
	}
	if v := gotHeaders.Get("X-Request-Id"); v != "rid-fwd" {
		t.Errorf("upstream X-Request-Id = %q, want rid-fwd", v)
	}
	if v := gotHeaders.Get("X-Drop-Me"); v != "" {
		t.Errorf("Connection-listed header leaked upstream: %q", v)
	}

	// The inbound API key must appear nowhere upstream.
	for name, vals := range gotHeaders {
		for _, v := range vals {
			if strings.Contains(v, "inbound-api-key") {
				t.Errorf("inbound API key leaked upstream in %s: %q", name, v)
			}
		}
	}
}

// TestForwardJSONErrorToStreamRequestUsesBufferedPath proves the response is
// ground truth: even when the request asks for streaming, an upstream JSON 502
// stays on the buffered path and is copied back rather than re-wrapped.
func TestForwardJSONErrorToStreamRequestUsesBufferedPath(t *testing.T) {
	const upstreamErr = `{"type":"error","error":{"type":"api_error","message":"upstream boom"}}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, upstreamErr)
	}))
	defer upstream.Close()

	f := newTestForwarder(readyStub(upstream.URL), 5*time.Second, 5*time.Second, 5*time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"stream":true}`))
	rec := newDeadlineRecorder()
	f.Handler(endpoint.AnthropicMessages())(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want upstream 502 verbatim", rec.Code)
	}
	if got := rec.Body.String(); got != upstreamErr {
		t.Errorf("body = %q, want the upstream error verbatim", got)
	}
}

func TestForwardSurfacePeek(t *testing.T) {
	var hits int
	var gotBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()
	f := newTestForwarder(readyStub(upstream.URL), 5*time.Second, 5*time.Second, 5*time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)

	forward := func(surface endpoint.Surface, body string) *deadlineRecorder {
		path := "/anthropic/v1/messages"
		var ep endpoint.HTTPForward = endpoint.AnthropicMessages()
		if surface == endpoint.OpenAI {
			path = "/openai/v1/responses"
			ep = endpoint.OpenAIResponsesHTTP()
		}
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		rec := newDeadlineRecorder()
		f.Handler(ep)(rec, req)
		return rec
	}

	t.Run("Anthropic stream true forwarded verbatim", func(t *testing.T) {
		hits = 0
		const body = `{"model":"claude-3-5-sonnet","stream":true}`
		rec := forward(endpoint.Anthropic, body)
		if rec.Code != http.StatusAccepted || hits != 1 {
			t.Errorf("status = %d, hits = %d; want upstream 202 and one hit", rec.Code, hits)
		}
		if string(gotBody) != body {
			t.Errorf("upstream body = %q, want original bytes %q", gotBody, body)
		}
	})

	t.Run("OpenAI stream true forwarded verbatim", func(t *testing.T) {
		hits = 0
		const body = `{"model":"gpt-4.1","stream":true}`
		rec := forward(endpoint.OpenAI, body)
		if rec.Code != http.StatusAccepted || hits != 1 {
			t.Errorf("status = %d, hits = %d; want upstream 202 and one hit", rec.Code, hits)
		}
		if string(gotBody) != body {
			t.Errorf("upstream body = %q, want original bytes %q", gotBody, body)
		}
	})

	t.Run("Anthropic background true forwarded without a peek", func(t *testing.T) {
		hits = 0
		rec := forward(endpoint.Anthropic, `{"background":true}`)
		if rec.Code != http.StatusAccepted || hits != 1 {
			t.Errorf("status = %d, hits = %d; want upstream 202 and one hit", rec.Code, hits)
		}
	})

	t.Run("OpenAI background true rejected", func(t *testing.T) {
		hits = 0
		rec := forward(endpoint.OpenAI, `{"background":true}`)
		if rec.Code != http.StatusBadRequest || hits != 0 || !strings.Contains(rec.Body.String(), `"message":"background responses are not supported"`) {
			t.Errorf("status = %d, hits = %d, body = %s; want OpenAI background rejection and no upstream hit", rec.Code, hits, rec.Body.String())
		}
	})

	t.Run("non-JSON OpenAI body forwarded for upstream validation", func(t *testing.T) {
		hits = 0
		rec := forward(endpoint.OpenAI, `not json at all`)
		if rec.Code != http.StatusAccepted || hits != 1 {
			t.Errorf("status = %d, hits = %d; want upstream 202 and one hit", rec.Code, hits)
		}
	})
}

func TestForwardBodyBounding(t *testing.T) {
	var hits int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	f := newTestForwarder(readyStub(upstream.URL), 5*time.Second, 5*time.Second, 5*time.Second, 90*time.Second, 15*time.Second, 8, 1<<20, nil) // 8-byte request cap
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"model":"way too long"}`))
	rec := newDeadlineRecorder()
	f.Handler(endpoint.AnthropicMessages())(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", rec.Code)
	}
	if hits != 0 {
		t.Errorf("upstream hit %d times, want 0 for an over-limit body", hits)
	}
}

func TestForwardProxyOriginErrors(t *testing.T) {
	t.Run("response header timeout yields 504", func(t *testing.T) {
		releaseUpstream := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Answer late rather than never, so a Caller without the configured
			// timeout fails on the relayed 200 instead of hanging the test.
			select {
			case <-releaseUpstream:
			case <-time.After(5 * time.Second):
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer upstream.Close()
		f := newTestForwarder(readyStub(upstream.URL), 50*time.Millisecond, 5*time.Second, 5*time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)
		req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{}`))
		rec := newDeadlineRecorder()
		f.Handler(endpoint.AnthropicMessages())(rec, req)
		close(releaseUpstream)
		if rec.Code != http.StatusGatewayTimeout {
			t.Errorf("status = %d, want 504", rec.Code)
		}
		if got := anthropicErrorType(t, rec.Body.Bytes()); got != "api_error" {
			t.Errorf("error.type = %q, want api_error", got)
		}
	})

	t.Run("unreachable upstream yields 502", func(t *testing.T) {
		transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("synthetic unreachable upstream")
		})
		f := newStubForwarder(readyStub("https://unreachable.invalid"), transport, 2*time.Second, 5*time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)
		req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{}`))
		rec := newDeadlineRecorder()
		f.Handler(endpoint.AnthropicMessages())(rec, req)
		if rec.Code != http.StatusBadGateway {
			t.Errorf("status = %d, want 502", rec.Code)
		}
	})

	t.Run("outbound timeout remains a buffered response backstop", func(t *testing.T) {
		upstreamCancelled := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(upstreamCancelled)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		}))
		defer upstream.Close()
		f := newTestForwarder(readyStub(upstream.URL), 5*time.Second, 50*time.Millisecond, 5*time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)
		req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{}`))
		rec := newDeadlineRecorder()
		f.Handler(endpoint.AnthropicMessages())(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("status = %d, want already-committed upstream 200", rec.Code)
		}
		select {
		case <-upstreamCancelled:
		case <-time.After(time.Second):
			t.Fatal("buffered response was not cancelled by its total backstop")
		}
	})
}

func TestOutboundTimeoutIsNotAppliedToEventStream(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		time.Sleep(150 * time.Millisecond)
		_, _ = io.WriteString(w, "event: response.completed\ndata: {}\n\n")
	}))
	defer upstream.Close()

	f := newTestForwarder(readyStub(upstream.URL), time.Second, 50*time.Millisecond, time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(`{}`))
	rec := newDeadlineRecorder()
	f.Handler(endpoint.OpenAIResponsesHTTP())(rec, req)

	if got := rec.Body.String(); got != "event: response.completed\ndata: {}\n\n" {
		t.Errorf("body = %q, want complete event after outbound timeout elapsed", got)
	}
}

// TestHTTPHandlersKeepClientCancelDuringCallSilent proves a client disconnect
// cancels each upstream call and neither handler writes any response bytes.
func TestHTTPHandlersKeepClientCancelDuringCallSilent(t *testing.T) {
	tests := []struct {
		name     string
		request  func() *http.Request
		endpoint func(*Forwarder) http.HandlerFunc
	}{
		{
			name:    "raw passthrough",
			request: func() *http.Request { return httptest.NewRequest(http.MethodGet, "/models", nil) },
			endpoint: func(f *Forwarder) http.HandlerFunc {
				return f.PassthroughHandler(endpoint.Models())
			},
		},
		{
			name: "inference",
			request: func() *http.Request {
				return httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{}`))
			},
			endpoint: func(f *Forwarder) http.HandlerFunc {
				return f.Handler(endpoint.AnthropicMessages())
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{})
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				close(started)
				<-r.Context().Done()
				return nil, r.Context().Err()
			})
			f := newStubForwarder(readyStub("https://upstream.invalid"), transport, time.Second, time.Second, time.Second, time.Second, 1<<20, 1<<20, nil)
			ctx, cancel := context.WithCancel(context.Background())
			request := tc.request().WithContext(ctx)
			writer := &failingResponseWriter{header: make(http.Header)}
			done := make(chan struct{})
			go func() {
				tc.endpoint(f)(writer, request)
				close(done)
			}()

			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("upstream call did not start")
			}
			cancel()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("handler did not return after client cancellation")
			}

			if writer.status != 0 || len(writer.written) != 0 {
				t.Errorf("client-cancel response = status %d body %q, want no write", writer.status, writer.written)
			}
		})
	}
}

func TestForwardClientCancelPropagatesToRealUpstreamServer(t *testing.T) {
	upstreamStarted := make(chan struct{})
	upstreamCancelled := make(chan struct{})
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// Drain the request so cancellation of the in-flight response wait is
		// observable by the real upstream server connection.
		_, _ = io.Copy(io.Discard, r.Body)
		close(upstreamStarted)
		select {
		case <-r.Context().Done():
			close(upstreamCancelled)
		case <-time.After(3 * time.Second):
		}
	}))
	defer upstreamServer.Close()

	f := newTestForwarder(readyStub(upstreamServer.URL), 5*time.Second, 5*time.Second, 5*time.Second, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)
	ctx, cancel := context.WithCancel(context.Background())
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{}`)).WithContext(ctx)
	writer := &failingResponseWriter{header: make(http.Header)}
	done := make(chan struct{})
	go func() {
		f.Handler(endpoint.AnthropicMessages())(writer, request)
		close(done)
	}()

	select {
	case <-upstreamStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream server did not receive the request")
	}
	cancel()
	select {
	case <-upstreamCancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream server did not observe client cancellation")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not return after client cancellation")
	}
	if writer.status != 0 || len(writer.written) != 0 {
		t.Errorf("client-cancel response = status %d body %q, want no write", writer.status, writer.written)
	}
}

func TestBufferedCopyAbortsWhenClientStopsDraining(t *testing.T) {
	upstreamCancelled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(upstreamCancelled)
		chunk := make([]byte, 32<<10)
		for {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			select {
			case <-r.Context().Done():
				return
			default:
			}
		}
	}))
	defer upstream.Close()

	f := newTestForwarder(readyStub(upstream.URL), 5*time.Second, 5*time.Second, 100*time.Millisecond, 90*time.Second, 15*time.Second, 1<<20, 1<<20, nil)
	handlerReturned := make(chan struct{})
	downstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerReturned)
		f.Handler(endpoint.AnthropicMessages())(w, r)
	}))
	downstream.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if state == http.StateNew {
			if tcp, ok := conn.(*net.TCPConn); ok {
				_ = tcp.SetWriteBuffer(1024)
			}
		}
	}
	downstream.Start()
	defer downstream.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(downstream.URL, "http://"))
	if err != nil {
		t.Fatalf("dial downstream: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetReadBuffer(1024)
	}
	if _, err := io.WriteString(conn, "POST /v1/messages HTTP/1.1\r\nHost: copilotd.test\r\nContent-Length: 2\r\n\r\n{}"); err != nil {
		t.Fatalf("write downstream request: %v", err)
	}

	select {
	case <-handlerReturned:
	case <-time.After(3 * time.Second):
		t.Fatal("buffered handler did not abort after its per-write deadline")
	}
	select {
	case <-upstreamCancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("buffered copy abort did not close the upstream response body")
	}
}
