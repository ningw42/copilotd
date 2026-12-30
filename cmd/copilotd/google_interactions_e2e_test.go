package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/config"
	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/shim"
	"github.com/ningw42/copilotd/internal/sse"
	"github.com/ningw42/copilotd/internal/usage/report"
)

const (
	googleV1              = "/google/v1/interactions"
	googleBeta            = "/google/v1beta/interactions"
	googleQuota           = googleBeta + ":createPerUserQuota"
	googleBackgroundError = `{"error":{"code":"invalid_request","message":"background interactions are not supported"}}`
)

func googleOverrideConfig() config.ServeConfig {
	cfg := lifecycleConfig("fixture-oauth")
	cfg.ShimModelOverrideEnabled = true
	cfg.ModelOverrides = map[string]string{"gemini-4-neon": "gemini-4-neon-target"}
	return cfg
}

func checkGoogleRequestBody(t *testing.T, r *http.Request, want string) {
	t.Helper()
	if r.ContentLength != int64(len(want)) {
		t.Errorf("Content-Length = %d, want %d", r.ContentLength, len(want))
	}
	if got, err := io.ReadAll(r.Body); err != nil || string(got) != want {
		t.Errorf("upstream body = %q, %v; want %q", got, err, want)
	}
}

func TestGoogleInteractionsHTTPForward(t *testing.T) {
	const steps = `{"type":"thought","signature":"signed+/=="},{"type":"function_call","id":"call_42","name":"read","arguments":{"file":"a"}}`
	const upstreamError = `{ "error":{"code":400,"message":"not supported","details":[{"vendor":1.00}]} }`
	for _, tc := range []struct {
		name, path, query, revision string
		request, reply, contentType string
		status                      int
		overrideDisabled            bool
		wantOverride                bool
		wantStream                  bool
	}{
		{
			name: "signed steps without an interaction ID", path: googleV1, query: "?alt=sse", revision: "2026-05-20", wantOverride: true,
			request: `{ "model":"gemini-4-neon", "input":"hello", "store":false, "tools":[{"type":"function","name":"read"}], "generation_config":{"temperature":1.00}, "unknown":true }`,
			reply:   `{"model":"gemini-4-neon-target","status":"requires_action","steps":[` + steps + `],"unknown":1.00}`, status: 200,
		},
		{
			name: "stateless tool replay", path: googleBeta, query: "?", wantOverride: true,
			request: `{"model":"gemini-4-neon", "store":false,"previous_interaction_id":"old","generation_config":{"temperature":1.00e-1},"input":[{"type":"user_input","content":"hello"},` + steps + `,{"type":"function_result","call_id":"call_42","result":{"model":"gemini-4-neon","agent":null}},{"type":"model_output","content":"done"}]}`,
			reply:   `{"id":"","status":"completed","steps":[{"type":"model_output","content":"ok"}]}`, status: 200,
		},
		{
			name: "Pi quota suffix", path: googleQuota, query: "?z=%2f&a=one+two&a=%41", wantOverride: true,
			request: `{"model":"gemini-4-neon","input":"hello","metadata":{"background":true},"Background":true}`,
			reply:   `{"status":"incomplete","steps":[]}`, status: 200,
		},
		// Synthetic @google/genai 3.6.1 and Pi 1.12.0 wire examples, not live captures.
		// The Pi request replays the signed thought and function call from the first stream.
		{
			name: "genai streaming function call", path: googleV1, revision: "2026-05-20", wantOverride: true,
			request: `{"model":"gemini-4-neon","store":false,"stream":true,"input":"read a","tools":[{"type":"function","name":"read","parameters":{"type":"object","properties":{"file":{"type":"string"}}}}]}`,
			reply: "event: interaction.created\ndata: " + `{"event_type":"interaction.created","interaction":{"id":"","model":"gemini-4-neon-target","status":"in_progress"}}` + "\n\n" +
				"event: step.start\ndata: " + `{"event_type":"step.start","index":0,"step":{"type":"thought"}}` + "\n\n" +
				"event: step.delta\ndata: " + `{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"signed+/=="}}` + "\n\n" +
				"event: step.stop\ndata: " + `{"event_type":"step.stop","index":0}` + "\n\n" +
				"event: step.start\ndata: " + `{"event_type":"step.start","index":1,"step":{"type":"function_call","id":"call_42","name":"read"}}` + "\n\n" +
				"event: step.delta\ndata: " + `{"event_type":"step.delta","index":1,"delta":{"type":"arguments_delta","arguments":"{\"file\":\"a\"}"}}` + "\n\n" +
				"event: step.stop\ndata: " + `{"event_type":"step.stop","index":1}` + "\n\n" +
				"event: interaction.completed\ndata: " + `{"event_type":"interaction.completed","interaction":{"id":"","status":"requires_action"}}` + "\n\nevent: done\ndata: [DONE]\n\n",
			contentType: "text/event-stream", status: http.StatusCreated, wantStream: true,
		},
		{
			name: "Pi stateless tool replay", path: googleQuota, query: "?alt=sse&extra=%2F", wantOverride: true,
			request: `{"model":"gemini-4-neon","store":false,"stream":true,"tools":[{"type":"function","name":"read","description":"read file","parameters":{"type":"object","properties":{"file":{"type":"string"}}}}],"input":[{"type":"user_input","content":[{"type":"text","text":"read a"}]},` + steps + `,{"type":"function_result","call_id":"call_42","name":"read","result":"ok"}]}`,
			reply: "event: step.start\ndata: " + `{"event_type":"step.start","index":0,"step":{"type":"model_output"}}` + "\n\n" +
				"event: step.delta\ndata: " + `{"event_type":"step.delta","index":0,"delta":{"type":"text","text":"ok"},"unknown":1.00}` + "\n\n" +
				"event: step.stop\ndata: " + `{"event_type":"step.stop","index":0}` + "\n\n" +
				"event: interaction.completed\ndata: " + `{"event_type":"interaction.completed","interaction":{"status":"completed"}}` + "\n\n",
			contentType: "text/event-stream", status: 200, wantStream: true,
		},
		{name: "override disabled", path: googleV1, overrideDisabled: true, request: `{ "model":"gemini-4-neon", "input":"hello" }`, reply: `{"status":"completed"}`, status: 200},
		{name: "agent only", path: googleV1, request: `{ "agent":"gemini-4-neon" }`, reply: `{"status":"completed"}`, status: 200},
		{name: "agent and model", path: googleBeta, request: `{"model":"gemini-4-neon", "agent":null}`, reply: upstreamError, status: 400},
		{name: "target rejected", path: googleV1, request: `{"model":"gemini-4-neon"}`, wantOverride: true, reply: upstreamError, status: 400},
		{name: "target rejected with mislabeled error", path: googleQuota, request: `{"model":"gemini-4-neon","stream":true}`, wantOverride: true, reply: upstreamError, contentType: "text/event-stream", status: 400},
		{name: "upstream rejects storage", path: googleV1, request: `{ "store": true }`, reply: upstreamError, status: 400},
		{name: "upstream rejects state with mislabeled error", path: googleBeta, request: `{"previous_interaction_id":"old"}`, reply: upstreamError, contentType: "text/event-stream", status: 400},
		{name: "malformed JSON", path: googleV1, request: `{"background":true,`, reply: upstreamError, status: 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.contentType == "" {
				tc.contentType = "application/json"
			}
			want := tc.request
			if tc.wantOverride {
				// The top-level model comes first in these fixtures; nested IDs stay put.
				want = strings.Replace(want, `"model":"gemini-4-neon"`, `"model":"gemini-4-neon-target"`, 1)
				if want == tc.request {
					t.Fatal("missing mapped model in override fixture")
				}
			}
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != "POST" || r.RequestURI != "/interactions"+tc.query {
					t.Errorf("upstream request = %s %s", r.Method, r.RequestURI)
				}
				if r.Header.Get("Authorization") != "Bearer "+phase4CopilotToken || r.Header.Values("X-Goog-Api-Key") != nil || r.Header.Values("X-Api-Key") != nil {
					t.Error("expected only the Copilot token upstream")
				}
				if got := r.Header.Get("Api-Revision"); got != tc.revision {
					t.Errorf("Api-Revision = %q, want %q", got, tc.revision)
				}
				checkGoogleRequestBody(t, r, want)
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.reply)
			}))
			t.Cleanup(upstream.Close)
			cfg := googleOverrideConfig()
			cfg.MaxBufferedResponseBytes = 1 // No Buffered hook: direct copy must bypass the cap.
			cfg.ShimModelOverrideEnabled = !tc.overrideDisabled
			logs := newUsageReportLogs()
			base := startPhase4Lifecycle(t, cfg, newPhase4ExchangeStub(t, upstream.URL), newPhase4Logger(t, logs))
			resp, body := doPhase4Request(t, nil, "POST", base+tc.path+tc.query, strings.NewReader(tc.request), func(r *http.Request) {
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Api-Key", "unrelated-key")
				if tc.path == googleQuota {
					r.Header.Set("Authorization", "bEaReR "+testAPIKey)
					r.Header.Set("X-Goog-Api-Key", "wrong")
				} else {
					r.Header.Set("X-Goog-Api-Key", testAPIKey)
				}
				if tc.revision != "" {
					r.Header.Set("Api-Revision", tc.revision)
				}
			})
			if got := calls.Load(); got != 1 {
				t.Errorf("upstream calls = %d, want exactly one", got)
			}
			if resp.StatusCode != tc.status || string(body) != tc.reply || resp.Header.Get("Content-Type") != tc.contentType {
				t.Fatalf("got %d %s %q, want %d %s %q", resp.StatusCode, resp.Header.Get("Content-Type"), body, tc.status, tc.contentType, tc.reply)
			}
			line := logs.await(t, "msg=access", "surface=google", `inbound="POST `+tc.path+`"`)
			if strings.Contains(line, "outcome=") != tc.wantStream || tc.wantStream && !strings.Contains(line, "outcome=clean") {
				t.Errorf("unexpected streaming classification: %s", line)
			}
		})
	}
}

func openGoogleStream(t *testing.T, url string) io.Reader {
	t.Helper()
	client := &http.Client{Timeout: 3 * time.Second}
	req, err := http.NewRequestWithContext(t.Context(), "POST", url, strings.NewReader(`{"model":"gemini-4-neon","stream":true,"input":"hello"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Goog-Api-Key", testAPIKey)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp.Body
}

// The upstream withholds the next event until the client observes the first flush.
func TestGoogleInteractionsFlushesBeforeCompletion(t *testing.T) {
	const first = "event: interaction.status_update\r\ndata: " + `{"event_type":"interaction.status_update","status":"in_progress"}` + "\r\n\r\n"
	const last = "data: " + `{"event_type":"interaction.completed","interaction":{"status":"incomplete"}}` + "\n\n"
	next := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkGoogleRequestBody(t, r, `{"model":"gemini-4-neon-target","stream":true,"input":"hello"}`)
		if r.RequestURI != "/interactions?alt=sse" {
			t.Errorf("unexpected upstream URI: %s", r.RequestURI)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, first)
		w.(http.Flusher).Flush()
		select {
		case <-next:
			_, _ = io.WriteString(w, last)
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(upstream.Close)
	logs := newUsageReportLogs()
	base := startPhase4Lifecycle(t, googleOverrideConfig(), newPhase4ExchangeStub(t, upstream.URL), newPhase4Logger(t, logs))
	body := openGoogleStream(t, base+googleBeta+"?alt=sse")
	got := make([]byte, len(first))
	if _, err := io.ReadFull(body, got); err != nil || string(got) != first {
		t.Fatalf("first flush = %q, %v", got, err)
	}
	close(next)
	if tail, err := io.ReadAll(body); err != nil || string(tail) != last {
		t.Fatalf("stream tail = %q, %v", tail, err)
	}
	logs.await(t, "msg=access", "surface=google", `inbound="POST /google/v1beta/interactions"`, "outcome=clean", "frames=2", "fallbacks=1")
}

// The client must see a clean HTTP EOF even if Copilot leaves the response
// open past the last frame's downstream write deadline.
func TestGoogleInteractionsDelayedEOF(t *testing.T) {
	const terminal = "event: interaction.completed\ndata: {}\n\n"
	finish := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, terminal)
		w.(http.Flusher).Flush()
		select {
		case <-finish:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(upstream.Close)
	cfg := lifecycleConfig("fixture-oauth")
	cfg.WriteTimeout = 100 * time.Millisecond
	base := startPhase4Lifecycle(t, cfg, newPhase4ExchangeStub(t, upstream.URL), discardLogger(t))
	body := openGoogleStream(t, base+googleV1)
	time.Sleep(2 * cfg.WriteTimeout)
	close(finish)
	if got, err := io.ReadAll(body); err != nil || string(got) != terminal {
		t.Fatalf("expected terminal and clean EOF, got %q, %v", got, err)
	}
}

func TestGoogleInteractionsAdmission(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("rejected request reached Copilot")
	}))
	t.Cleanup(upstream.Close)
	logs := newUsageReportLogs()
	base := startPhase4Lifecycle(t, googleOverrideConfig(), newPhase4ExchangeStub(t, upstream.URL), newPhase4Logger(t, logs))
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", googleV1, 405},
		{"DELETE", googleBeta, 405},
		{"GET", googleV1 + "/id", 404},
		{"DELETE", googleBeta + "/id", 404},
		{"POST", googleV1 + "/id:cancel", 404},
		{"POST", googleV1 + ":createPerUserQuota", 404},
	} {
		resp, _ := doPhase4Request(t, nil, tc.method, base+tc.path, nil, nil)
		if resp.StatusCode != tc.status {
			t.Errorf("%s %s: got %d, want %d", tc.method, tc.path, resp.StatusCode, tc.status)
		}
	}
	for _, tc := range []struct {
		name, query, body string
		header            http.Header
		status            int
		want              string
	}{
		{"query only", "?key=" + testAPIKey, "{}", nil, 401, `"code":"authentication"`},
		{"wrong header", "", "{}", http.Header{"X-Api-Key": {testAPIKey}}, 401, `"code":"authentication"`},
		{"wrong Bearer", "", "{}", http.Header{"X-Goog-Api-Key": {testAPIKey}, "Authorization": {"Bearer wrong"}}, 401, `"code":"authentication"`},
		{"encoded query key", "?alt=sse;%6bEY=query-secret", "{}", http.Header{"X-Goog-Api-Key": {testAPIKey}}, 400, `"code":"invalid_request"`},
		{"malformed name", "?a%zz=query-secret", "{}", http.Header{"Authorization": {"Bearer " + testAPIKey}}, 400, `"code":"invalid_request"`},
		{"mapped background", "", `{"model":"gemini-4-neon","background":true}`, http.Header{"X-Goog-Api-Key": {testAPIKey}}, 400, googleBackgroundError},
		{"background", "", `{"background":true}`, http.Header{"X-Goog-Api-Key": {testAPIKey}}, 400, googleBackgroundError},
		{"case variant does not override background", "", `{"background":true,"Background":false}`, http.Header{"X-Goog-Api-Key": {testAPIKey}}, 400, googleBackgroundError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := doPhase4Request(t, nil, "POST", base+googleV1+tc.query, strings.NewReader(tc.body), func(r *http.Request) { r.Header = tc.header.Clone() })
			if resp.StatusCode != tc.status || !strings.Contains(string(body), tc.want) {
				t.Errorf("got %d %s, want %d with %s", resp.StatusCode, body, tc.status, tc.want)
			}
			logs.await(t, "msg=access", "request_id="+resp.Header.Get("X-Request-Id"))
			for _, secret := range []string{testAPIKey, "query-secret"} {
				if strings.Contains(string(body), secret) || strings.Contains(logs.String(), secret) {
					t.Error("API key or query value appeared in response or logs")
				}
			}
		})
	}
}

// Responses and Interactions only reject a final boolean true. Everything
// else, including malformed JSON, must reach Copilot byte-for-byte.
func TestForegroundOnlyRequests(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.Copy(w, r.Body)
	}))
	t.Cleanup(upstream.Close)
	base := startPhase4Lifecycle(t, lifecycleConfig("fixture-oauth"), newPhase4ExchangeStub(t, upstream.URL), discardLogger(t))
	for _, ep := range []struct {
		path, message string
	}{
		{googleV1, "background interactions are not supported"},
		{"/openai/v1/responses", "background responses are not supported"},
	} {
		for _, tc := range []struct {
			name, body string
			reject     bool
		}{
			{"last value true", `{"background":"off","background": true }`, true},
			{"last value non-boolean", `{"background":true,"background":"off"}`, false},
			{"quoted true", `{"background":"true"}`, false},
			{"invalid UTF-8", `{"input":"` + "\xff" + `","background":true}`, false},
			{"escaped lone surrogate", `{"input":"\uD800","background":true}`, true},
			{"case variant", `{"Background":true}`, ep.path == "/openai/v1/responses"},
		} {
			t.Run(strings.TrimPrefix(ep.path, "/")+"/"+tc.name, func(t *testing.T) {
				resp, body := doPhase4Request(t, nil, "POST", base+ep.path, strings.NewReader(tc.body), func(r *http.Request) {
					r.Header.Set("Authorization", "Bearer "+testAPIKey)
				})
				if tc.reject {
					if resp.StatusCode != 400 || !strings.Contains(string(body), `"message":"`+ep.message+`"`) {
						t.Errorf("got %d %q, want 400 with %q", resp.StatusCode, body, ep.message)
					}
				} else if resp.StatusCode != 200 || string(body) != tc.body {
					t.Errorf("got %d %q, want 200 with verbatim %q", resp.StatusCode, body, tc.body)
				}
			})
		}
	}
}

// The inner probe holds a terminal for Finalize. Both probes mark hook order
// on the wire, including the outer transform of the released terminal.
type interactionProbe struct {
	name    string
	release <-chan struct{}
	held    []sse.Frame
}

var (
	_ shim.RequestTransformer  = interactionProbe{}
	_ shim.PreludeTransformer  = interactionProbe{}
	_ shim.BufferedTransformer = interactionProbe{}
	_ shim.EventTransformer    = (*interactionProbe)(nil)
	_ shim.StreamFinalizer     = (*interactionProbe)(nil)
)

func (p interactionProbe) TransformRequest(_ context.Context, req *shim.Request) error {
	req.Header.Set("X-Request-Order", req.Header.Get("X-Request-Order")+p.name)
	req.Header["x-GOOG-api-key"] = []string{"shim-secret"}
	if req.Header.Get("X-Background") == "yes" {
		req.Body = []byte(`{"background":true}`)
	}
	return nil
}

func (p interactionProbe) TransformPrelude(_ context.Context, prelude *shim.Prelude) error {
	prelude.Header.Set("X-Prelude-Order", prelude.Header.Get("X-Prelude-Order")+p.name)
	return nil
}

func (p interactionProbe) TransformBuffered(_ context.Context, body *shim.Body) error {
	body.Bytes = []byte(`{"` + p.name + `":` + string(body.Bytes) + `}`)
	return nil
}

func (p *interactionProbe) waitForRelease(ctx context.Context) {
	select {
	case <-p.release:
	case <-ctx.Done():
	}
}

func (p *interactionProbe) TransformEvent(ctx context.Context, frame sse.Frame) []sse.Frame {
	frame.Raw = append([]byte(": transform "+p.name+"\n"), frame.Raw...)
	if p.name == "outer" {
		return []sse.Frame{frame}
	}
	p.waitForRelease(ctx)
	p.held = []sse.Frame{frame}
	return nil
}

func (p *interactionProbe) Finalize(ctx context.Context) []sse.Frame {
	if len(p.held) == 0 {
		return nil
	}
	p.waitForRelease(ctx)
	p.held[0].Raw = append([]byte(": finalize "+p.name+"\n"), p.held[0].Raw...)
	return p.held
}

func TestGoogleInteractionsShims(t *testing.T) {
	const terminal = "event: interaction.completed\ndata: " + `{"event_type":"interaction.completed","interaction":{"status":"completed"}}` + "\n\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Request-Order") != "outerinner" || r.Header.Values("X-Goog-Api-Key") != nil {
			t.Error("expected outer then inner Request hooks and no reintroduced API key")
		}
		if r.Header.Get("X-Background") != "" {
			t.Error("background request reached Copilot")
		}
		if r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, terminal)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(upstream.Close)
	release := make(chan struct{}, 1)
	defer close(release)
	probe := func(name string) shim.Registration {
		return shim.Registration{
			Name: name, Enabled: true,
			Scope: func(s endpoint.Surface, r endpoint.Route) bool {
				return s == endpoint.Google && r == endpoint.RouteGoogleInteractions
			},
			New: func(context.Context, endpoint.Surface, endpoint.Route) any {
				return &interactionProbe{name: name, release: release}
			},
		}
	}
	cfg := lifecycleConfig("fixture-oauth")
	cfg.ShimHookOverrunThreshold = 100 * time.Millisecond
	logs := newUsageReportLogs()
	base := startServedLifecycle(t, newPhase4Logger(t, logs), serveInput{
		Config: cfg,
		Edges:  exchangeServeEdges(newPhase4ExchangeStub(t, upstream.URL)),
		DecorateRegistry: func(registry shim.Registry) shim.Registry {
			return append(registry, probe("outer"), probe("inner"))
		},
	})
	resp, body := doPhase4Request(t, nil, "POST", base+googleBeta, strings.NewReader("{}"), func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+testAPIKey)
	})
	if resp.StatusCode != 200 || resp.Header.Get("X-Prelude-Order") != "innerouter" || string(body) != `{"outer":{"inner":{"ok":true}}}` {
		t.Errorf("response hooks out of order: %d %v %s", resp.StatusCode, resp.Header, body)
	}
	resp, body = doPhase4Request(t, nil, "POST", base+googleBeta, strings.NewReader("{}"), func(r *http.Request) {
		r.Header.Set("X-Goog-Api-Key", testAPIKey)
		r.Header.Set("X-Background", "yes")
	})
	if resp.StatusCode != 400 || string(body) != googleBackgroundError {
		t.Errorf("background added by Request Shim: got %d %s", resp.StatusCode, body)
	}

	// Release each held hook only after its watchdog publishes the crossing.
	done := make(chan struct{})
	var err error
	go func() {
		defer close(done)
		resp, body, err = performPhase4Request(nil, "POST", base+googleQuota, strings.NewReader(`{"stream":true}`), func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+testAPIKey)
			r.Header.Set("Accept", "text/event-stream")
		})
	}()
	for _, hook := range []string{"event_transform", "stream_finalize"} {
		logs.await(t, `msg="shim hook overrun"`, "shim=inner", "hook="+hook, "hook_state=in_flight", "surface=google")
		release <- struct{}{}
		logs.await(t, `msg="shim hook overrun"`, "shim=inner", "hook="+hook, "hook_state=returned", "surface=google")
	}
	<-done
	if err != nil {
		t.Fatal(err)
	}
	const want = ": transform outer\n: finalize inner\n: transform inner\n" + terminal
	if resp.StatusCode != 200 || resp.Header.Get("X-Prelude-Order") != "innerouter" || string(body) != want {
		t.Errorf("stream hooks out of order: %d %v %s", resp.StatusCode, resp.Header, body)
	}
	logs.await(t, "msg=access", "request_id="+resp.Header.Get("X-Request-Id"), "surface=google", "outcome=clean", "hook_overruns=2")
}

func TestGoogleInteractionsUnmetered(t *testing.T) {
	// Even a qualifying Responses payload must not produce a Turn on Google.
	const google = `{"id":"interaction","status":"completed","model":"gemini-4-neon","steps":[],"usage":{"input_tokens":7,"output_tokens":3}}`
	const googleStream = "event: response.completed\ndata: " + `{"type":"response.completed","response":` + google + `}` + "\n\n" +
		"event: interaction.completed\ndata: " + `{"event_type":"interaction.completed","interaction":` + google + `}` + "\n\n"
	const control = `{"id":"response","status":"completed","model":"meter-control","usage":{"input_tokens":8,"output_tokens":2}}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/responses" {
			_, _ = io.WriteString(w, control)
			return
		}
		if r.URL.RawQuery == "alt=sse" {
			checkGoogleRequestBody(t, r, `{"model":"gemini-4-neon","stream":true}`)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, googleStream)
			return
		}
		checkGoogleRequestBody(t, r, `{"model":"gemini-4-neon","input":"hello"}`)
		_, _ = io.WriteString(w, google)
	}))
	t.Cleanup(upstream.Close)
	cfg := meteredLifecycleConfig(t, "fixture-oauth")
	cfg.ShimModelOverrideEnabled = true
	cfg.ModelOverrides = map[string]string{"gemini-source": "gemini-4-neon"}
	base := startPhase4Lifecycle(t, cfg, newPhase4ExchangeStub(t, upstream.URL), discardLogger(t))
	for _, tc := range []struct{ path, body, reply string }{
		{googleV1, `{"model":"gemini-source","input":"hello"}`, google},
		{googleBeta + "?alt=sse", `{"model":"gemini-source","stream":true}`, googleStream},
		{"/openai/v1/responses", `{"model":"meter-control"}`, control},
	} {
		resp, body := doUsagePOST(t, t.Context(), base, tc.path, "", tc.body)
		if resp.StatusCode != 200 || string(body) != tc.reply {
			t.Fatalf("%s: got %d %s, want 200 %s", tc.path, resp.StatusCode, body, tc.reply)
		}
	}
	// Wait for the later control Turn, not a transient empty report.
	got := waitForUsageReport(t, base, report.Query{Surface: "all", Timezone: "UTC"}, hasMeterControl)
	if got.OpenAI.Total.Turns != 1 || got.Anthropic == nil || got.Anthropic.Total.Turns != 0 {
		t.Errorf("expected only the control Turn, got %+v", got)
	}
}
