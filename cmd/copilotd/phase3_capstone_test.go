package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/config"
	"github.com/ningw42/copilotd/internal/protocol/messages"
	"github.com/ningw42/copilotd/internal/protocol/responses"
	"github.com/ningw42/copilotd/internal/shim"
)

const (
	phase3RequestBody  = "{\n  \"model\": \"claude-3-5-sonnet\",\n  \"stream\": false,\n  \"messages\": [{\"role\":\"user\",\"content\":\"preserve me\"}]\n}"
	phase3BufferedBody = "{\n  \"id\": \"msg_phase3\",\n  \"content\": [{\"text\":\"unchanged\"}]\n}\n"
	phase3Start        = "event: message_start\ndata: " + `{"type":"message_start","message":{"id":"msg_phase3","model":"reported","usage":{"input_tokens":1,"output_tokens":2}}}` + "\n\n"
	phase3FirstFrame   = ": vendor heartbeat\r\nid: 7\r\nevent: vendor.unknown\r\ndata: {\"opaque\":true}\r\ndata: second-line\r\n\r\n"
	phase3Terminal     = "event: message_stop\ndata: {\"type\":\"message_stop\",\"opaque\":\"terminal\"}\n\n"
)

// phase3CopilotToken is the Copilot token lifecycleExchangeStub mints.
const phase3CopilotToken = "copilot-lifecycle-token"

// startPhase3Lifecycle serves cfg through the production lifecycle against
// upstreamURL, with discovery disabled. decorate, when non-nil, adds the test's
// Shim registrations to the configured ones through the registry hook.
func startPhase3Lifecycle(t *testing.T, cfg config.ServeConfig, upstreamURL string, logger *slog.Logger, decorate func(shim.Registry) shim.Registry) string {
	t.Helper()
	cfg.ImpersonationRefreshInterval = 0
	github := lifecycleExchangeStub(t, upstreamURL, make(chan http.Header, 1))
	return startServedLifecycle(t, logger, serveInput{Config: cfg, Edges: exchangeServeEdges(github), DecorateRegistry: decorate})
}

// withOuterShim places registration outside every configured registration.
func withOuterShim(registration shim.Registration) func(shim.Registry) shim.Registry {
	return func(registry shim.Registry) shim.Registry {
		return append(shim.Registry{registration}, registry...)
	}
}

type phase3BufferedTranscript struct {
	requestBody  string
	status       int
	contentType  string
	proofHeader  string
	responseBody string
}

func runPhase3Buffered(t *testing.T, cfg config.ServeConfig, decorate func(shim.Registry) shim.Registry) phase3BufferedTranscript {
	t.Helper()
	requestBodies := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requestBodies <- string(body)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("X-Upstream-Proof", "phase-3-buffered")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, phase3BufferedBody)
	}))
	t.Cleanup(upstream.Close)

	base := startPhase3Lifecycle(t, cfg, upstream.URL, discardLogger(t), decorate)
	req, err := http.NewRequest(http.MethodPost, base+"/anthropic/v1/messages?beta=verbatim", http.NoBody)
	if err != nil {
		t.Fatalf("build buffered request: %v", err)
	}
	req.Body = io.NopCloser(strings.NewReader(phase3RequestBody))
	req.ContentLength = int64(len(phase3RequestBody))
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-Id", "phase3-buffered-request")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("buffered request: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read buffered response: %v", err)
	}

	return phase3BufferedTranscript{
		requestBody:  awaitPhase3RequestBody(t, requestBodies, resp.StatusCode),
		status:       resp.StatusCode,
		contentType:  resp.Header.Get("Content-Type"),
		proofHeader:  resp.Header.Get("X-Upstream-Proof"),
		responseBody: string(body),
	}
}

// awaitPhase3RequestBody returns the body the upstream stub received, failing
// instead of hanging when the request never reached it.
func awaitPhase3RequestBody(t *testing.T, requestBodies <-chan string, status int) string {
	t.Helper()
	select {
	case body := <-requestBodies:
		return body
	case <-time.After(5 * time.Second):
		t.Fatalf("request never reached the upstream stub; downstream status = %d", status)
		return ""
	}
}

type phase3StreamTranscript struct {
	requestBody  string
	status       int
	contentType  string
	firstRead    string
	responseBody string
}

func runPhase3Stream(t *testing.T, cfg config.ServeConfig, decorate func(shim.Registry) shim.Registry) phase3StreamTranscript {
	t.Helper()
	requestBodies := make(chan string, 1)
	releaseTerminal := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseTerminal) }) }
	t.Cleanup(release)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requestBodies <- string(body)
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, phase3FirstFrame)
		_ = http.NewResponseController(w).Flush()
		select {
		case <-releaseTerminal:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, phase3Start+phase3Terminal)
		_ = http.NewResponseController(w).Flush()
	}))
	t.Cleanup(upstream.Close)

	base := startPhase3Lifecycle(t, cfg, upstream.URL, discardLogger(t), decorate)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/anthropic/v1/messages", strings.NewReader(`{"stream":true,"opaque":"request-bytes"}`))
	if err != nil {
		t.Fatalf("build stream request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-Id", "phase3-stream-request")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("stream request before terminal release: %v", err)
	}
	defer resp.Body.Close()

	first := make([]byte, len(phase3FirstFrame))
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatalf("read first frame before terminal release: %v", err)
	}
	release()
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read streamed response: %v", err)
	}

	return phase3StreamTranscript{
		requestBody:  awaitPhase3RequestBody(t, requestBodies, resp.StatusCode),
		status:       resp.StatusCode,
		contentType:  resp.Header.Get("Content-Type"),
		firstRead:    string(first),
		responseBody: string(first) + string(rest),
	}
}

func TestPhase3EnabledNopMatchesEmptyChainBufferedEndToEnd(t *testing.T) {
	emptyCfg := e2eConfig("gho-phase3")
	emptyCfg.ShimNopEnabled = false
	enabledCfg := emptyCfg
	enabledCfg.ShimNopEnabled = true

	empty := runPhase3Buffered(t, emptyCfg, nil)
	enabledNop := runPhase3Buffered(t, enabledCfg, nil)
	if enabledNop != empty {
		t.Fatalf("enabled canonical NopShim transcript = %#v, want empty-chain transcript %#v", enabledNop, empty)
	}
	want := phase3BufferedTranscript{
		requestBody:  phase3RequestBody,
		status:       http.StatusCreated,
		contentType:  "application/json; charset=utf-8",
		proofHeader:  "phase-3-buffered",
		responseBody: phase3BufferedBody,
	}
	if enabledNop != want {
		t.Errorf("buffered passthrough transcript = %#v, want exact bytes %#v", enabledNop, want)
	}
}

func TestServedEmptyAndNopBypassBufferingAndReportOnlyConstructedChains(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, phase3BufferedBody)
	}))
	t.Cleanup(upstream.Close)
	for _, nop := range []bool{false, true} {
		cfg := e2eConfig("gho-phase3")
		cfg.ShimNopEnabled = nop
		cfg.MaxBufferedResponseBytes = 1
		cfg.MaxRequestBytes = 2
		logs := newUsageReportLogs()
		base := startPhase3Lifecycle(t, cfg, upstream.URL, newPhase4Logger(t, logs), nil)
		call := func(body, id string) (int, string, string) {
			resp, data := doPhase4Request(t, nil, http.MethodPost, base+"/openai/v1/responses", strings.NewReader(body), func(r *http.Request) {
				r.Header.Set("Authorization", "Bearer "+testAPIKey)
				r.Header.Set("X-Request-Id", id)
			})
			return resp.StatusCode, string(data), logs.await(t, "msg=access", "request_id="+id)
		}
		if status, body, line := call("{}", "accepted"); status != 200 || body != phase3BufferedBody || !strings.Contains(line, "hook_overruns=0") {
			t.Errorf("nop=%v: %d %q %s", nop, status, body, line)
		}
		if status, _, line := call("too large", "oversize"); status != 413 || strings.Contains(line, "hook_overruns=") {
			t.Errorf("nop=%v: rejected before chain: %d %s", nop, status, line)
		}
	}
}

func TestPhase3EnabledNopMatchesEmptyChainStreamingEndToEnd(t *testing.T) {
	emptyCfg := e2eConfig("gho-phase3")
	emptyCfg.ShimNopEnabled = false
	enabledCfg := emptyCfg
	enabledCfg.ShimNopEnabled = true

	empty := runPhase3Stream(t, emptyCfg, nil)
	enabledNop := runPhase3Stream(t, enabledCfg, nil)
	if enabledNop != empty {
		t.Fatalf("enabled canonical NopShim transcript = %#v, want empty-chain transcript %#v", enabledNop, empty)
	}
	assertPhase3Stream(t, enabledNop)
}

func assertPhase3Stream(t *testing.T, got phase3StreamTranscript) {
	t.Helper()
	want := phase3StreamTranscript{
		requestBody:  `{"stream":true,"opaque":"request-bytes"}`,
		status:       http.StatusOK,
		contentType:  "text/event-stream; charset=utf-8",
		firstRead:    phase3FirstFrame,
		responseBody: phase3FirstFrame + phase3Start + phase3Terminal,
	}
	if got != want {
		t.Errorf("stream passthrough transcript = %#v, want exact frame and flush fidelity %#v", got, want)
	}
}

func TestPhase3DecliningHooksPreserveBufferedRequestAndResponseEndToEnd(t *testing.T) {
	var constructed, request, completions atomic.Int64
	probe := shim.Registration{Name: "decline", Enabled: true, Messages: func(context.Context) messages.Hooks {
		constructed.Add(1)
		return messages.Hooks{
			RewriteRequestModel: func(string) (string, bool) { request.Add(1); return "", false },
			ObserveCompletion:   func(messages.Completion) { completions.Add(1) },
		}
	}}
	got := runPhase3Buffered(t, e2eConfig("gho-phase3"), withOuterShim(probe))
	want := phase3BufferedTranscript{
		requestBody:  phase3RequestBody,
		status:       http.StatusCreated,
		contentType:  "application/json; charset=utf-8",
		proofHeader:  "phase-3-buffered",
		responseBody: phase3BufferedBody,
	}
	if got != want {
		t.Errorf("declining Shim buffered transcript = %#v, want byte-exact %#v", got, want)
	}
	if constructed.Load() != 1 || request.Load() != 1 || completions.Load() != 0 {
		t.Errorf("constructed:%d request:%d completions:%d, want 1,1,0", constructed.Load(), request.Load(), completions.Load())
	}
}

func TestPhase3ObserverPreservesStreamFramesAndFlushEndToEnd(t *testing.T) {
	var constructed, completions atomic.Int64
	probe := shim.Registration{Name: "observer", Enabled: true, Messages: func(context.Context) messages.Hooks {
		constructed.Add(1)
		return messages.Hooks{ObserveCompletion: func(c messages.Completion) {
			if c.ResponseID != "msg_phase3" || c.Model != "reported" {
				t.Errorf("unexpected completion: %+v", c)
			}
			completions.Add(1)
		}}
	}}
	got := runPhase3Stream(t, e2eConfig("gho-phase3"), withOuterShim(probe))
	assertPhase3Stream(t, got)
	if constructed.Load() != 1 || completions.Load() != 1 {
		t.Errorf("constructed:%d completions:%d, want 1,1", constructed.Load(), completions.Load())
	}
}

func TestServedSSEObserverOverrun(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, phase3Start+phase3Terminal)
	}))
	t.Cleanup(upstream.Close)
	cfg := e2eConfig("gho-phase3")
	cfg.ShimHookOverrunThreshold = 100 * time.Millisecond
	logs := newUsageReportLogs()
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	probe := shim.Registration{Name: "slow-observer", Enabled: true, Messages: func(context.Context) messages.Hooks {
		return messages.Hooks{ObserveCompletion: func(messages.Completion) { <-release }}
	}}
	base := startPhase3Lifecycle(t, cfg, upstream.URL, newPhase4Logger(t, logs), withOuterShim(probe))
	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, body, err := performPhase4Request(nil, "POST", base+"/anthropic/v1/messages", strings.NewReader(`{"stream":true}`), func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+testAPIKey)
			r.Header.Set("X-Request-Id", "slow-sse")
		})
		if err != nil || resp.StatusCode != 200 || string(body) != phase3Start+phase3Terminal {
			t.Errorf("observed stream = %v %q %v", resp, body, err)
		}
	}()
	// The watchdog reports the crossing before the observer returns.
	logs.await(t, `msg="shim hook overrun"`, "shim=slow-observer", "hook=event_transform", "hook_state=in_flight", "surface=anthropic")
	unblock()
	<-done
	logs.await(t, `msg="shim hook overrun"`, "shim=slow-observer", "hook=event_transform", "hook_state=returned", "surface=anthropic")
	logs.await(t, "msg=access", "request_id=slow-sse", "outcome=clean", "frames=2", "hook_overruns=1")
}

func TestPhase3PostCommitShimPanicStaysOnStreamAndIsWarnedAndRedacted(t *testing.T) {
	const (
		requestSecret = "phase3-private-panic-request"
		frameSecret   = "phase3-private-panic-frame"
		panicSecret   = "phase3-private-panic-value"
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, phase3Start+"event: message_stop\ndata: {\"type\":\"message_stop\",\"secret\":\""+frameSecret+"\"}\n\n")
	}))
	t.Cleanup(upstream.Close)

	logOutput := newUsageReportLogs()
	probe := shim.Registration{Name: "phase3-panicking-event", Enabled: true, Messages: func(context.Context) messages.Hooks {
		return messages.Hooks{ObserveCompletion: func(messages.Completion) { panic(panicSecret) }}
	}}
	base := startPhase3Lifecycle(t, e2eConfig("gho-phase3"), upstream.URL, newPhase4Logger(t, logOutput), withOuterShim(probe))

	req, err := http.NewRequest(http.MethodPost, base+"/anthropic/v1/messages", strings.NewReader(requestSecret))
	if err != nil {
		t.Fatalf("build post-commit panic request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-Id", "phase3-shim-panic")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post-commit panic request: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read post-commit panic response: %v", err)
	}

	const wantBody = phase3Start + "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"copilotd: shim failed\"}}\n\n"
	if resp.StatusCode != http.StatusOK || string(body) != wantBody {
		t.Errorf("post-commit response = status %d body %q, want committed 200 and start followed by native shim terminal %q", resp.StatusCode, body, wantBody)
	}
	logOutput.await(t, "msg=access", "request_id=phase3-shim-panic", "level=WARN", "outcome=shim_error", "frames=1")
	logs := logOutput.String()
	for _, secret := range []string{requestSecret, frameSecret, panicSecret, testAPIKey, phase3CopilotToken} {
		if strings.Contains(logs, secret) {
			t.Errorf("post-commit logs leaked %q:\n%s", secret, logs)
		}
	}
}

func TestPhase3PostTerminalShimPanicIsSuppressedAndRedacted(t *testing.T) {
	const (
		requestSecret  = "phase3-private-suppressed-request"
		trailingSecret = "phase3-private-trailing-frame"
		panicSecret    = "phase3-private-suppressed-panic"
		terminal       = "event: response.failed\ndata: {\"type\":\"response.failed\",\"opaque\":\"safe-wire-value\"}\n\n"
		trailing       = "event: response.completed\ndata: " + `{"type":"response.completed","response":{"id":"` + trailingSecret + `","status":"completed","model":"m","usage":{"input_tokens":1,"output_tokens":2}}}` + "\n\n"
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, terminal+trailing)
	}))
	t.Cleanup(upstream.Close)

	logOutput := newUsageReportLogs()
	probe := shim.Registration{Name: "phase3-post-terminal-panic", Enabled: true, ResponsesHTTP: func(context.Context) responses.HTTPHooks {
		return responses.HTTPHooks{ObserveCompletion: func(responses.Completion) { panic(panicSecret) }}
	}}
	base := startPhase3Lifecycle(t, e2eConfig("gho-phase3"), upstream.URL, newPhase4Logger(t, logOutput), withOuterShim(probe))

	req, err := http.NewRequest(http.MethodPost, base+"/openai/v1/responses", strings.NewReader(requestSecret))
	if err != nil {
		t.Fatalf("build suppressed panic request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-Id", "phase3-suppressed-shim-panic")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("suppressed panic request: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read suppressed panic response: %v", err)
	}

	if resp.StatusCode != http.StatusOK || string(body) != terminal {
		t.Errorf("suppressed panic response = status %d body %q, want only upstream terminal %q", resp.StatusCode, body, terminal)
	}
	logOutput.await(t, "msg=access", "request_id=phase3-suppressed-shim-panic", "outcome=clean", "frames=1")
	logs := logOutput.String()
	warningLines := phase4LogLinesContaining(logs, "level=WARN", "suppressed post-terminal shim error", "stage=transform", "component=internal/sse")
	if len(warningLines) != 1 {
		t.Errorf("SSE-owned suppression warnings = %d, want one:\n%s", len(warningLines), logs)
	}
	accessLines := phase4LogLinesContaining(logs, "msg=access", "outcome=clean", "component=internal/server")
	if len(accessLines) != 1 {
		t.Errorf("server-owned clean access records = %d, want one:\n%s", len(accessLines), logs)
	}
	for _, secret := range []string{requestSecret, trailingSecret, panicSecret, testAPIKey, phase3CopilotToken} {
		if strings.Contains(logs, secret) {
			t.Errorf("suppression logs leaked %q:\n%s", secret, logs)
		}
	}
}
