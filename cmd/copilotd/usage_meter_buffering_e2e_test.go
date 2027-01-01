package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/config"
	"github.com/ningw42/copilotd/internal/protocol/messages"
	"github.com/ningw42/copilotd/internal/protocol/responses"
	"github.com/ningw42/copilotd/internal/shim"
	"github.com/ningw42/copilotd/internal/usage/sqlitestore"
)

type bufferedUsageSurfaceCase struct {
	name       string
	path       string
	protocol   string
	completion string
}

var bufferedUsageSurfaceCases = []bufferedUsageSurfaceCase{
	{
		name:       "OpenAI Responses",
		path:       "/openai/v1/responses",
		protocol:   "responses",
		completion: `{"id":"resp-composed-buffered","model":"reported-model","status":"completed","usage":{"input_tokens":12,"output_tokens":6}}`,
	},
	{
		name:       "Anthropic Messages",
		path:       "/anthropic/v1/messages",
		protocol:   "messages",
		completion: `{"id":"msg-composed-buffered","type":"message","model":"reported-model","stop_reason":"future-reason","usage":{"input_tokens":12,"output_tokens":6}}`,
	},
}

func performUsagePOST(ctx context.Context, baseURL, target, requestID, body string) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+target, strings.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req.Header.Set("X-Request-Id", requestID)
	// Keep unsupported upstream encodings opaque to this test client too.
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return resp, nil, err
	}
	responseBody, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		return resp, nil, readErr
	}
	return resp, responseBody, nil
}

func doUsagePOST(t *testing.T, ctx context.Context, baseURL, target, requestID, body string) (*http.Response, []byte) {
	t.Helper()
	resp, responseBody, err := performUsagePOST(ctx, baseURL, target, requestID, body)
	if err != nil {
		t.Fatalf("POST %s: %v", target, err)
	}
	return resp, responseBody
}

func externalUsageDB(t *testing.T, harness *usageMeterServeHarness) (*sql.DB, sqlitestore.Report) {
	t.Helper()
	if !harness.cfg.ShimUsageMeterEnabled {
		t.Fatal("externalUsageDB requires an enabled meter; assert file absence without opening SQLite when disabled")
	}
	report := harness.stopClean(t)
	db, err := sql.Open("sqlite", harness.cfg.UsageDBPath)
	if err != nil {
		t.Fatalf("open usage database for external query: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, report
}

func assertCleanUsageReport(t *testing.T, report sqlitestore.Report) {
	t.Helper()
	if report != (sqlitestore.Report{DriverCleanupCompleted: true}) {
		t.Fatalf("clean usage shutdown report = %+v", report)
	}
}

func queryUsageCount(t *testing.T, db *sql.DB, protocol, predicate string, args ...any) int {
	t.Helper()
	if protocol != "messages" && protocol != "responses" {
		t.Fatalf("unknown usage Protocol %q", protocol)
	}
	query := "SELECT count(*) FROM turn WHERE protocol=?"
	args = append([]any{protocol}, args...)
	if predicate != "" {
		query += " AND (" + predicate + ")"
	}
	var count int
	if err := db.QueryRow(query, args...).Scan(&count); err != nil {
		t.Fatalf("query %s row count: %v", protocol, err)
	}
	return count
}

func TestServeLifecycleUsageEligibilityDependsOnPayloadNotStatusOrContentType(t *testing.T) {
	for _, surface := range bufferedUsageSurfaceCases {
		t.Run(surface.name, func(t *testing.T) {
			responses := map[string]struct {
				status      int
				contentType string
				body        string
			}{
				"success":        {status: http.StatusOK, contentType: "application/json", body: surface.completion},
				"valid-on-error": {status: http.StatusTeapot, contentType: "text/plain", body: surface.completion},
				"error-object":   {status: http.StatusBadRequest, contentType: "application/json", body: `{"error":{"message":"upstream rejected the request"}}`},
				"non-json":       {status: http.StatusBadGateway, contentType: "text/plain", body: "upstream gateway failed"},
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				response, ok := responses[r.URL.Query().Get("case")]
				if !ok {
					http.Error(w, "unknown case", http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", response.contentType)
				w.WriteHeader(response.status)
				_, _ = io.WriteString(w, response.body)
			}))
			t.Cleanup(upstream.Close)
			harness := startUsageMeterServeHarness(t, upstream.URL, discardLogger(t), nil, nil)

			for name, want := range responses {
				resp, body := doUsagePOST(t, context.Background(), harness.baseURL, surface.path+"?case="+name, "payload-eligibility-"+name, `{}`)
				if resp.StatusCode != want.status || string(body) != want.body {
					t.Errorf("%s response = %d %q, want unchanged %d %q", name, resp.StatusCode, body, want.status, want.body)
				}
			}

			db, report := externalUsageDB(t, harness)
			assertCleanUsageReport(t, report)
			if got := queryUsageCount(t, db, surface.protocol, ""); got != 2 {
				t.Errorf("persisted rows = %d, want only the two qualifying payloads", got)
			}
			for _, requestID := range []string{"payload-eligibility-success", "payload-eligibility-valid-on-error"} {
				if got := queryUsageCount(t, db, surface.protocol, "request_id = ?", requestID); got != 1 {
					t.Errorf("rows for %q = %d, want one", requestID, got)
				}
			}
		})
	}
}

func TestServeLifecycleUsageMeterIdentityEncodingPredicateAndOpaqueBypass(t *testing.T) {
	encodingCases := []struct {
		name       string
		values     []string
		wantRecord bool
	}{
		{name: "absent", wantRecord: true},
		{name: "single-trimmed-case", values: []string{"  IdEnTiTy\t"}, wantRecord: true},
		{name: "explicit-empty", values: []string{""}},
		{name: "repeated", values: []string{"identity", "identity"}},
		{name: "list", values: []string{"identity, gzip"}},
		{name: "gzip", values: []string{"gzip"}},
	}
	for _, surface := range bufferedUsageSurfaceCases {
		t.Run(surface.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				index, err := strconv.Atoi(r.URL.Query().Get("case"))
				if err != nil || index < 0 || index >= len(encodingCases) {
					http.Error(w, "unknown case", http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				for _, value := range encodingCases[index].values {
					w.Header().Add("Content-Encoding", value)
				}
				_, _ = io.WriteString(w, surface.completion)
			}))
			t.Cleanup(upstream.Close)
			harness := startUsageMeterServeHarness(t, upstream.URL, discardLogger(t), nil, nil)

			for index, test := range encodingCases {
				resp, body := doUsagePOST(t, context.Background(), harness.baseURL, surface.path+"?case="+strconv.Itoa(index), "identity-"+test.name, `{}`)
				if resp.StatusCode != http.StatusOK || string(body) != surface.completion {
					t.Errorf("%s response = %d %q, want unchanged 200 %q", test.name, resp.StatusCode, body, surface.completion)
				}
			}

			db, report := externalUsageDB(t, harness)
			assertCleanUsageReport(t, report)
			if got := queryUsageCount(t, db, surface.protocol, ""); got != 2 {
				t.Errorf("persisted rows = %d, want absent and one identity encoding only", got)
			}
			for _, test := range encodingCases {
				want := 0
				if test.wantRecord {
					want = 1
				}
				if got := queryUsageCount(t, db, surface.protocol, "request_id = ?", "identity-"+test.name); got != want {
					t.Errorf("%s rows = %d, want %d", test.name, got, want)
				}
			}
		})
	}
}

func TestServeLifecycleUsageMeterAloneActivatesBoundedRead(t *testing.T) {
	for _, surface := range bufferedUsageSurfaceCases {
		for _, tc := range []struct {
			name                 string
			nop, override, meter bool
		}{
			{name: "disabled"},
			{name: "nop", nop: true},
			{name: "override", override: true},
			{name: "meter", meter: true},
			{name: "combined", override: true, meter: true},
		} {
			t.Run(surface.name+"/"+tc.name, func(t *testing.T) {
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					want := `{"model":"source"}`
					if tc.override {
						want = `{"model":"target"}`
					}
					if got, err := io.ReadAll(r.Body); err != nil || string(got) != want {
						t.Errorf("upstream request = %q, %v, want %q", got, err, want)
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusAccepted)
					w.(http.Flusher).Flush() // force honest chunked upstream framing
					_, _ = io.WriteString(w, surface.completion)
				}))
				t.Cleanup(upstream.Close)
				harness := startUsageMeterServeHarness(t, upstream.URL, discardLogger(t), func(cfg *config.ServeConfig) {
					cfg.ShimNopEnabled = tc.nop
					cfg.ShimModelOverrideEnabled = tc.override
					cfg.ModelOverrides = map[string]string{"source": "target"}
					cfg.ShimUsageMeterEnabled = tc.meter
					cfg.MaxBufferedResponseBytes = 8
				}, nil)

				resp, body := doUsagePOST(t, context.Background(), harness.baseURL, surface.path, "over-cap-"+tc.name, `{"model":"source"}`)
				if !tc.meter {
					if resp.StatusCode != http.StatusAccepted || string(body) != surface.completion {
						t.Errorf("meter off response = %d %q, want upstream passthrough", resp.StatusCode, body)
					}
					assertDisabledUsageStore(t, harness)
					return
				}
				if resp.StatusCode != http.StatusBadGateway || !bytes.Contains(body, []byte("exceeds the maximum allowed size")) {
					t.Errorf("meter on response = %d %q, want precommit 502", resp.StatusCode, body)
				}
				db, report := externalUsageDB(t, harness)
				assertCleanUsageReport(t, report)
				if got := queryUsageCount(t, db, surface.protocol, ""); got != 0 {
					t.Errorf("over-cap rows = %d, want none", got)
				}
			})
		}
	}
}

func TestServeLifecycleUsageMeterClassifiesBufferedReadFailures(t *testing.T) {
	for _, surface := range bufferedUsageSurfaceCases {
		t.Run(surface.name+"/read-failure", func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				conn, rw, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Errorf("hijack upstream response: %v", err)
					return
				}
				defer func() { _ = conn.Close() }()
				_, _ = fmt.Fprintf(rw, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nX-Upstream: hidden\r\nContent-Length: %d\r\n\r\n%s", len(surface.completion)+1, surface.completion)
				_ = rw.Flush()
			}))
			t.Cleanup(upstream.Close)
			harness := startUsageMeterServeHarness(t, upstream.URL, discardLogger(t), nil, nil)
			resp, body := doUsagePOST(t, context.Background(), harness.baseURL, surface.path, "buffered-read-failure", `{}`)
			if resp.StatusCode != http.StatusBadGateway || resp.Header.Get("X-Upstream") != "" || !bytes.Contains(body, []byte("could not read the upstream response")) {
				t.Errorf("read failure = %d %v %q, want native 502 without upstream headers", resp.StatusCode, resp.Header, body)
			}
			db, report := externalUsageDB(t, harness)
			assertCleanUsageReport(t, report)
			if got := queryUsageCount(t, db, surface.protocol, ""); got != 0 {
				t.Errorf("read-failure rows = %d, want none", got)
			}
		})

		t.Run(surface.name+"/timeout", func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			t.Cleanup(upstream.Close)
			harness := startUsageMeterServeHarness(t, upstream.URL, discardLogger(t), func(cfg *config.ServeConfig) {
				cfg.OutboundTimeout = 50 * time.Millisecond
			}, nil)
			resp, _ := doUsagePOST(t, context.Background(), harness.baseURL, surface.path, "buffered-read-timeout", `{}`)
			if resp.StatusCode != http.StatusGatewayTimeout {
				t.Errorf("read timeout status = %d, want 504", resp.StatusCode)
			}
			db, report := externalUsageDB(t, harness)
			assertCleanUsageReport(t, report)
			if got := queryUsageCount(t, db, surface.protocol, ""); got != 0 {
				t.Errorf("timeout rows = %d, want none", got)
			}
		})

		t.Run(surface.name+"/client-cancellation", func(t *testing.T) {
			const requestID = "buffered-client-cancel"
			upstreamStarted := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				close(upstreamStarted)
				<-r.Context().Done()
			}))
			t.Cleanup(upstream.Close)
			var logs bytes.Buffer
			harness := startUsageMeterServeHarness(t, upstream.URL, newPhase4Logger(t, &logs), nil, nil)
			requestCtx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, harness.baseURL+surface.path, strings.NewReader(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+testAPIKey)
			req.Header.Set("X-Request-Id", requestID)
			result := make(chan error, 1)
			go func() {
				resp, err := http.DefaultClient.Do(req)
				if resp != nil {
					_ = resp.Body.Close()
				}
				result <- err
			}()
			select {
			case <-upstreamStarted:
			case <-time.After(2 * time.Second):
				t.Fatal("buffered upstream response did not start")
			}
			cancel()
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("client cancellation error = %v, want context canceled without a response", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("client cancellation did not return promptly")
			}
			db, report := externalUsageDB(t, harness)
			assertCleanUsageReport(t, report)
			if got := queryUsageCount(t, db, surface.protocol, ""); got != 0 {
				t.Errorf("client-cancellation rows = %d, want none", got)
			}
			accessLines := phase4LogLinesContaining(logs.String(), "msg=access", "request_id="+requestID)
			if len(accessLines) != 1 {
				t.Fatalf("canceled request terminal access records = %d, want one:\n%s", len(accessLines), logs.String())
			}
			for _, want := range []string{"status=200", "bytes=0"} {
				if !strings.Contains(accessLines[0], want) {
					t.Errorf("canceled request access record missing no-output fact %q: %s", want, accessLines[0])
				}
			}
		})
	}
}

func TestServeLifecycleUsageMeterDelaysCommitAndRecomputesChunkedLength(t *testing.T) {
	for _, surface := range bufferedUsageSurfaceCases {
		for _, tc := range []struct {
			name     string
			meter    bool
			status   int
			payload  string
			wantRows int
		}{
			{name: "meter-off-control", status: http.StatusCreated, payload: surface.completion},
			{name: "meter-on", meter: true, status: http.StatusCreated, payload: surface.completion, wantRows: 1},
			{name: "meter-declines", meter: true, status: http.StatusBadRequest, payload: `{"error":"not a completion"}`},
		} {
			t.Run(surface.name+"/"+tc.name, func(t *testing.T) {
				payload := strings.TrimSuffix(tc.payload, "}") + `,"padding":"` + strings.Repeat("x", 16<<10) + `"}`
				firstChunkWritten := make(chan struct{})
				releaseRemainder := make(chan struct{})
				var releaseOnce sync.Once
				release := func() { releaseOnce.Do(func() { close(releaseRemainder) }) }
				midpoint := len(payload) / 2
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					w.(http.Flusher).Flush()
					_, _ = io.WriteString(w, payload[:midpoint])
					w.(http.Flusher).Flush()
					close(firstChunkWritten)
					<-releaseRemainder
					_, _ = io.WriteString(w, payload[midpoint:])
				}))
				t.Cleanup(upstream.Close)
				harness := startUsageMeterServeHarness(t, upstream.URL, discardLogger(t), func(cfg *config.ServeConfig) {
					cfg.ShimUsageMeterEnabled = tc.meter
				}, nil)
				// This cleanup is acquired after the harness so it runs first: a fatal
				// assertion must release the upstream before either server is joined.
				t.Cleanup(release)

				type responseResult struct {
					resp *http.Response
					body []byte
					err  error
				}
				requestID := "delayed-buffered-commit-" + tc.name
				req, err := http.NewRequest(http.MethodPost, harness.baseURL+surface.path, strings.NewReader(`{}`))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+testAPIKey)
				req.Header.Set("X-Request-Id", requestID)
				req.Header.Set("Accept-Encoding", "identity")
				headers := make(chan responseResult, 1)
				result := make(chan responseResult, 1)
				go func() {
					resp, err := http.DefaultClient.Do(req)
					headers <- responseResult{resp: resp, err: err}
					if err != nil {
						result <- responseResult{resp: resp, err: err}
						return
					}
					body, readErr := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					result <- responseResult{resp: resp, body: body, err: readErr}
				}()
				select {
				case <-firstChunkWritten:
				case <-time.After(2 * time.Second):
					t.Fatal("fake upstream did not flush its first chunk")
				}

				var headerResult responseResult
				if tc.meter {
					select {
					case <-headers:
						t.Fatal("downstream response headers arrived before the metered body was read in full")
					case <-time.After(75 * time.Millisecond):
					}
					release()
					select {
					case headerResult = <-headers:
					case <-time.After(2 * time.Second):
						t.Fatal("downstream response headers did not arrive after the metered body completed")
					}
				} else {
					select {
					case headerResult = <-headers:
					case <-time.After(2 * time.Second):
						t.Fatal("unbuffered control did not observe response headers while the body remained open")
					}
					select {
					case <-result:
						t.Fatal("unbuffered control unexpectedly read the open upstream body to EOF")
					case <-time.After(75 * time.Millisecond):
					}
					release()
				}
				if headerResult.err != nil {
					t.Fatalf("receive delayed response headers: %v", headerResult.err)
				}
				var got responseResult
				select {
				case got = <-result:
				case <-time.After(2 * time.Second):
					t.Fatal("downstream response body did not complete after upstream release")
				}
				if got.err != nil {
					t.Fatalf("read delayed buffered response: %v", got.err)
				}
				if got.resp != headerResult.resp {
					t.Error("header and body observations did not describe the same downstream response")
				}
				if got.resp.StatusCode != tc.status || !bytes.Equal(got.body, []byte(payload)) {
					t.Errorf("downstream response = status %d length %d, want unchanged %d-byte chunked upstream body", got.resp.StatusCode, len(got.body), len(payload))
				}
				if !tc.meter {
					if got.resp.ContentLength != -1 || got.resp.Header.Get("Content-Length") != "" {
						t.Errorf("direct copy advertised a length: %d, %v", got.resp.ContentLength, got.resp.Header)
					}
					assertDisabledUsageStore(t, harness)
					return
				}
				db, report := externalUsageDB(t, harness)
				assertCleanUsageReport(t, report)
				if got.resp.ContentLength != int64(len(payload)) || got.resp.Header.Get("Content-Length") != strconv.Itoa(len(payload)) || len(got.resp.TransferEncoding) != 0 {
					t.Errorf("downstream length = parsed:%d header:%q transfer:%v, want recomputed %d", got.resp.ContentLength, got.resp.Header.Get("Content-Length"), got.resp.TransferEncoding, len(payload))
				}
				if got := queryUsageCount(t, db, surface.protocol, "request_id = ?", requestID); got != tc.wantRows {
					t.Errorf("persisted rows = %d, want %d", got, tc.wantRows)
				}
			})
		}
	}
}

type heldComposedBufferedShim struct {
	entered         chan struct{}
	requestCanceled chan struct{}
	release         chan struct{}
	returned        chan struct{}
	enteredOnce     sync.Once
	cancelOnce      sync.Once
	releaseOnce     sync.Once
	returnOnce      sync.Once
}

func newHeldComposedBufferedShim() *heldComposedBufferedShim {
	return &heldComposedBufferedShim{
		entered:         make(chan struct{}),
		requestCanceled: make(chan struct{}),
		release:         make(chan struct{}),
		returned:        make(chan struct{}),
	}
}

// Pause only the test observer to force a disconnect after the real meter
// submits the Turn, but before the Forwarder can write the response.
func (s *heldComposedBufferedShim) hold(ctx context.Context) {
	s.enteredOnce.Do(func() { close(s.entered) })
	select {
	case <-ctx.Done():
		s.cancelOnce.Do(func() { close(s.requestCanceled) })
	case <-s.release:
	}
	<-s.release
	s.returnOnce.Do(func() { close(s.returned) })
}

func (s *heldComposedBufferedShim) Release() {
	s.releaseOnce.Do(func() { close(s.release) })
}

func (s *heldComposedBufferedShim) registration() shim.Registration {
	return shim.Registration{Name: "hold-buffered-after-usage", Enabled: true,
		Messages: func(ctx context.Context) messages.Hooks {
			return messages.Hooks{ObserveCompletion: func(messages.Completion) { s.hold(ctx) }}
		},
		ResponsesHTTP: func(ctx context.Context) responses.HTTPHooks {
			return responses.HTTPHooks{ObserveCompletion: func(responses.Completion) { s.hold(ctx) }}
		},
	}
}

func TestServeLifecycleRetainsBufferedUsageAfterDownstreamDisconnect(t *testing.T) {
	for _, surface := range bufferedUsageSurfaceCases {
		t.Run(surface.name+"/downstream-disconnect", func(t *testing.T) {
			const (
				requestID   = "buffered-downstream-disconnect"
				paddingSize = 768 << 10
			)
			completion := strings.TrimSuffix(surface.completion, "}") + `,"padding":"` + strings.Repeat("x", paddingSize) + `"}`
			if len(completion) >= 1<<20 {
				t.Fatalf("large completion fixture = %d bytes, want below configured 1 MiB buffer cap", len(completion))
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, completion)
			}))
			t.Cleanup(upstream.Close)
			held := newHeldComposedBufferedShim()
			var logs bytes.Buffer
			harness := startUsageMeterServeHarness(t, upstream.URL, newPhase4Logger(t, &logs), nil,
				withOuterShim(held.registration()))
			// Acquire the unblocker after the harness so fatal assertions release the
			// held request before the serve lifecycle and its upstream are joined.
			t.Cleanup(held.Release)

			conn, err := net.Dial("tcp", strings.TrimPrefix(harness.baseURL, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			tcpConn, ok := conn.(*net.TCPConn)
			if !ok {
				t.Fatalf("downstream connection type = %T, want *net.TCPConn", conn)
			}
			if err := tcpConn.SetLinger(0); err != nil {
				t.Fatalf("configure downstream RST close: %v", err)
			}
			request := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: usage.test\r\nAuthorization: Bearer %s\r\nX-Request-Id: %s\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}", surface.path, testAPIKey, requestID)
			if _, err := io.WriteString(tcpConn, request); err != nil {
				_ = tcpConn.Close()
				t.Fatal(err)
			}
			select {
			case <-held.entered:
			case <-time.After(2 * time.Second):
				_ = tcpConn.Close()
				t.Fatal("outer buffered Shim did not hold after usage observation")
			}
			if err := tcpConn.Close(); err != nil {
				t.Fatalf("RST-close downstream connection: %v", err)
			}
			select {
			case <-held.requestCanceled:
			case <-time.After(2 * time.Second):
				t.Fatal("held outer Shim did not observe downstream cancellation before release")
			}
			held.Release()
			select {
			case <-held.returned:
			case <-time.After(2 * time.Second):
				t.Fatal("held buffered Shim did not return")
			}

			db, report := externalUsageDB(t, harness)
			assertCleanUsageReport(t, report)
			accessLines := phase4LogLinesContaining(logs.String(), "msg=access", "request_id="+requestID)
			if len(accessLines) != 1 {
				t.Fatalf("downstream-failure terminal access records = %d, want one:\n%s", len(accessLines), logs.String())
			}
			writtenBytes := int64(-1)
			for _, field := range strings.Fields(accessLines[0]) {
				if value, ok := strings.CutPrefix(field, "bytes="); ok {
					writtenBytes, err = strconv.ParseInt(value, 10, 64)
					if err != nil {
						t.Fatalf("parse access byte count %q: %v", value, err)
					}
					break
				}
			}
			if writtenBytes < 0 || writtenBytes >= int64(len(completion)) {
				t.Fatalf("downstream access bytes = %d, want fewer than full %d-byte completion after confirmed cancellation: %s", writtenBytes, len(completion), accessLines[0])
			}

			if got := queryUsageCount(t, db, surface.protocol, "request_id = ?", requestID); got != 1 {
				t.Errorf("retained rows = %d, want one completion observed before confirmed downstream write failure", got)
			}
			wantID := "resp-composed-buffered"
			if surface.protocol == "messages" {
				wantID = "msg-composed-buffered"
			}
			var id, model string
			var inputTokens, outputTokens int64
			query := "SELECT completion_id,model,native_usage->>'input_tokens',native_usage->>'output_tokens' FROM turn WHERE protocol=? AND request_id=?"
			if err := db.QueryRow(query, surface.protocol, requestID).Scan(&id, &model, &inputTokens, &outputTokens); err != nil {
				t.Fatalf("query retained completion: %v", err)
			}
			if id != wantID || model != "reported-model" || inputTokens != 12 || outputTokens != 6 {
				t.Errorf("retained completion = id:%q model:%q usage:[%d %d], want %q reported-model [12 6]", id, model, inputTokens, outputTokens, wantID)
			}
		})
	}
}

func TestServeLifecycleSelectsUsageTransportFromEndpointAndUpstreamContentType(t *testing.T) {
	const (
		completedEvent = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-selected-sse\",\"model\":\"reported-sse\",\"status\":\"completed\",\"usage\":{\"input_tokens\":4,\"output_tokens\":7}}}\n\n"
		bufferedBody   = `{"id":"resp-selected-buffered","model":"reported-buffered","status":"completed","usage":{"input_tokens":8,"output_tokens":9}}`
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("transport") == "sse" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, completedEvent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, bufferedBody)
	}))
	t.Cleanup(upstream.Close)
	harness := startUsageMeterServeHarness(t, upstream.URL, discardLogger(t), nil, nil)
	resp, body := doUsagePOST(t, context.Background(), harness.baseURL, "/openai/v1/responses?transport=sse", "selected-sse", `{"stream":false}`)
	if resp.StatusCode != http.StatusOK || string(body) != completedEvent {
		t.Errorf("SSE-selected response = %d %q, want exact event stream", resp.StatusCode, body)
	}
	resp, body = doUsagePOST(t, context.Background(), harness.baseURL, "/openai/v1/responses?transport=buffered", "selected-buffered", `{"stream":true}`)
	if resp.StatusCode != http.StatusOK || string(body) != bufferedBody {
		t.Errorf("buffered-selected response = %d %q, want exact JSON", resp.StatusCode, body)
	}

	db, report := externalUsageDB(t, harness)
	assertCleanUsageReport(t, report)
	for _, want := range []struct {
		requestID string
		transport string
	}{
		{requestID: "selected-sse", transport: "sse"},
		{requestID: "selected-buffered", transport: "buffered"},
	} {
		var transport string
		if err := db.QueryRow("SELECT transport FROM turn WHERE protocol='responses' AND request_id = ?", want.requestID).Scan(&transport); err != nil {
			t.Fatalf("query %s transport: %v", want.requestID, err)
		}
		if transport != want.transport {
			t.Errorf("%s transport = %q, want %q", want.requestID, transport, want.transport)
		}
	}
}

func TestServeLifecycleRejectsUnsupportedSSEEncodingBeforeUsageHooks(t *testing.T) {
	streams := []struct {
		name     string
		path     string
		protocol string
		body     string
	}{
		{
			name: "OpenAI Responses", path: "/openai/v1/responses", protocol: "responses",
			body: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"encoded-openai\",\"model\":\"reported\",\"status\":\"completed\",\"usage\":{\"input_tokens\":1,\"output_tokens\":2}}}\n\n",
		},
		{
			name: "Anthropic Messages", path: "/anthropic/v1/messages", protocol: "messages",
			body: "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"encoded-anthropic\",\"model\":\"reported\",\"usage\":{\"input_tokens\":1,\"output_tokens\":2}}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		},
	}
	for _, stream := range streams {
		t.Run(stream.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Content-Encoding", "gzip")
				_, _ = io.WriteString(w, stream.body)
			}))
			t.Cleanup(upstream.Close)
			harness := startUsageMeterServeHarness(t, upstream.URL, discardLogger(t), nil, nil)
			resp, body := doUsagePOST(t, context.Background(), harness.baseURL, stream.path, "encoded-sse", `{"stream":true}`)
			if resp.StatusCode != http.StatusBadGateway || !bytes.Contains(body, []byte("unsupported Content-Encoding")) {
				t.Errorf("encoded SSE response = %d %q, want pre-hook 502", resp.StatusCode, body)
			}
			db, report := externalUsageDB(t, harness)
			assertCleanUsageReport(t, report)
			if got := queryUsageCount(t, db, stream.protocol, ""); got != 0 {
				t.Errorf("encoded SSE rows = %d, want none", got)
			}
		})
	}
}
