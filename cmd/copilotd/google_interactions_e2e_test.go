package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/shim"
	"github.com/ningw42/copilotd/internal/usage/report"
)

const (
	googleV1              = "/google/v1/interactions"
	googleBeta            = "/google/v1beta/interactions"
	googleQuota           = googleBeta + ":createPerUserQuota"
	googleBackgroundError = `{"error":{"code":"invalid_request","message":"background interactions are not supported"}}`
)

func TestGoogleInteractionsHTTPForward(t *testing.T) {
	const steps = `{"type":"thought","signature":"signed+/=="},{"type":"function_call","id":"call_42","name":"read","arguments":{"file":"a"}}`
	const upstreamError = `{ "error":{"code":400,"message":"not supported","details":[{"vendor":1.00}]} }`
	for _, tc := range []struct {
		name, path, query, revision string
		request, reply, contentType string
		status                      int
	}{
		{
			name: "signed steps without an interaction ID", path: googleV1, query: "?alt=sse", revision: "2026-05-20",
			request: `{ "model":"gemini-4-neon", "input":"hello", "store":false, "tools":[{"type":"function","name":"read"}], "generation_config":{"temperature":1.00}, "unknown":true }`,
			reply:   `{"status":"requires_action","steps":[` + steps + `],"unknown":1.00}`, status: 200,
		},
		{
			name: "stateless tool replay", path: googleBeta, query: "?",
			request: `{"model":"gemini-4-neon","input":[{"type":"user_input","content":"hello"},` + steps + `,{"type":"function_result","call_id":"call_42","result":"ok"},{"type":"model_output","content":"done"}]}`,
			reply:   `{"id":"","status":"completed","steps":[{"type":"model_output","content":"ok"}]}`, status: 200,
		},
		{
			name: "Pi quota suffix", path: googleQuota, query: "?z=%2f&a=one+two&a=%41",
			request: `{"model":"gemini-4-neon","input":"hello","metadata":{"background":true},"Background":true}`,
			reply:   `{"status":"incomplete","steps":[]}`, status: 200,
		},
		{name: "upstream rejects storage", path: googleV1, request: `{ "store": true }`, reply: upstreamError, status: 400},
		{name: "upstream rejects state with mislabeled error", path: googleBeta, request: `{"previous_interaction_id":"old"}`, reply: upstreamError, contentType: "text/event-stream", status: 400},
		{name: "malformed JSON", path: googleV1, request: `{"background":true,`, reply: upstreamError, status: 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.contentType == "" {
				tc.contentType = "application/json"
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.RequestURI != "/interactions"+tc.query {
					t.Errorf("upstream request = %s %s", r.Method, r.RequestURI)
				}
				if r.Header.Get("Authorization") != "Bearer "+phase4CopilotToken || r.Header.Values("X-Goog-Api-Key") != nil || r.Header.Values("X-Api-Key") != nil {
					t.Error("expected only the Copilot token upstream")
				}
				if got := r.Header.Get("Api-Revision"); got != tc.revision {
					t.Errorf("Api-Revision = %q, want %q", got, tc.revision)
				}
				if got, err := io.ReadAll(r.Body); err != nil || string(got) != tc.request {
					t.Errorf("upstream body = %q, %v; want %q", got, err, tc.request)
				}
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.reply)
			}))
			t.Cleanup(upstream.Close)
			cfg := lifecycleConfig("fixture-oauth")
			cfg.MaxBufferedResponseBytes = 1 // No Buffered hook: direct copy must bypass the cap.
			cfg.ShimModelOverrideEnabled = true
			cfg.ModelOverrides = map[string]string{"gemini-4-neon": "another-model"}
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
			if resp.StatusCode != tc.status || string(body) != tc.reply || resp.Header.Get("Content-Type") != tc.contentType {
				t.Fatalf("got %d %s %q, want %d %s %q", resp.StatusCode, resp.Header.Get("Content-Type"), body, tc.status, tc.contentType, tc.reply)
			}
			logs.await(t, "msg=access", "surface=google", `inbound="POST `+tc.path+`"`)
		})
	}
}

func TestGoogleInteractionsAdmission(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("rejected request reached Copilot")
	}))
	t.Cleanup(upstream.Close)
	logs := newUsageReportLogs()
	cfg := lifecycleConfig("fixture-oauth")
	base := startPhase4Lifecycle(t, cfg, newPhase4ExchangeStub(t, upstream.URL), newPhase4Logger(t, logs))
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

// Each hook leaves its order on the wire, so the test needs no shared
// recorder or access to the live registry.
type interactionProbe struct{ name string }

var (
	_ shim.RequestTransformer  = interactionProbe{}
	_ shim.PreludeTransformer  = interactionProbe{}
	_ shim.BufferedTransformer = interactionProbe{}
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

func TestGoogleInteractionsPrecommitShims(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Request-Order") != "outerinner" || r.Header.Values("X-Goog-Api-Key") != nil {
			t.Error("expected outer then inner Request hooks and no reintroduced API key")
		}
		if r.Header.Get("X-Background") != "" {
			t.Error("background request reached Copilot")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(upstream.Close)
	probe := func(name string) shim.Registration {
		return shim.Registration{
			Name: name, Enabled: true,
			Scope: func(s endpoint.Surface, r endpoint.Route) bool {
				return s == endpoint.Google && r == endpoint.RouteGoogleInteractions
			},
			New: func(context.Context, endpoint.Surface, endpoint.Route) any { return interactionProbe{name} },
		}
	}
	base := startServedLifecycle(t, discardLogger(t), serveInput{
		Config: lifecycleConfig("fixture-oauth"),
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
}

func TestGoogleInteractionsUnmetered(t *testing.T) {
	// Even a qualifying Responses payload must not produce a Turn on Google.
	const google = `{"id":"interaction","status":"completed","model":"gemini-4-neon","steps":[],"usage":{"input_tokens":7,"output_tokens":3}}`
	const control = `{"id":"response","status":"completed","model":"meter-control","usage":{"input_tokens":8,"output_tokens":2}}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/responses" {
			_, _ = io.WriteString(w, control)
			return
		}
		_, _ = io.WriteString(w, google)
	}))
	t.Cleanup(upstream.Close)
	cfg := meteredLifecycleConfig(t, "fixture-oauth")
	base := startPhase4Lifecycle(t, cfg, newPhase4ExchangeStub(t, upstream.URL), discardLogger(t))
	for _, tc := range []struct{ path, body, reply string }{
		{googleV1, `{"model":"gemini-4-neon","input":"hello"}`, google},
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
