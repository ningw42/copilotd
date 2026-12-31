package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/ningw42/copilotd/internal/config"
	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/logging"
	"github.com/ningw42/copilotd/internal/protocol/responses"
	"github.com/ningw42/copilotd/internal/server"
	"github.com/ningw42/copilotd/internal/shim"
	"github.com/ningw42/copilotd/internal/shim/shimtest"
	"github.com/ningw42/copilotd/internal/sse"
	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/pricing"
	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/sqlitestore"
)

type panicOnOpenAICompletion struct{}

func (panicOnOpenAICompletion) TransformEvent(_ context.Context, frame sse.Frame) []sse.Frame {
	if frame.Type == "response.completed" {
		panic("outer shim failed after usage observation")
	}
	return []sse.Frame{frame}
}

type panicOnAnthropicStop struct{}

func (panicOnAnthropicStop) TransformEvent(_ context.Context, frame sse.Frame) []sse.Frame {
	if frame.Type == "message_stop" {
		panic("outer shim failed after usage observation")
	}
	return []sse.Frame{frame}
}

const (
	usageMeterFixtureShutdownTimeout = 10 * time.Second
	usageMeterHarnessStopWatchdog    = 15 * time.Second
)

// usageMeterServeHarness drives one in-process production serve lifecycle with
// the Usage meter enabled unless a test configures otherwise. The lifecycle
// owns the store: tests read its finalization Report from the stop result and
// reach the database only independently, through the configured path.
type usageMeterServeHarness struct {
	cfg     config.ServeConfig
	baseURL string
	run     *lifecycleRun
}

// An optional real listener lets slow-client fixtures bound kernel send buffers
// without replacing the production HTTP handler, encoder or connection writes.
func startUsageMeterServeHarness(t *testing.T, upstreamURL string, base *slog.Logger, configure func(*config.ServeConfig), decorate func(shim.Registry) shim.Registry, listeners ...net.Listener) *usageMeterServeHarness {
	t.Helper()
	return startUsageMeterServeHarnessWithEdges(t, upstreamURL, base, configure, decorate, nil, listeners...)
}

// usageMeterSyntheticPricing values the recorded gpt-5.6-sol completions below
// with fixed, synthetic rates. The model ID joins the inference evidence; the
// rates are independent of the moving embedded floor and are not a statement
// of current provider prices.
const usageMeterSyntheticPricing = `{
  "openai":{"id":"openai","models":{
    "gpt-5.6-sol":{"id":"gpt-5.6-sol",
      "cost":{"input":4,"output":20,"cache_read":0.4,"cache_write":5,
        "tiers":[{"input":8,"output":30,"cache_read":0.8,"cache_write":10,"tier":{"type":"context","size":272000}}]},
      "experimental":{"modes":{"fast":{"cost":{"input":8,"output":40,"cache_read":0.8,"cache_write":10},"provider":{"body":{"service_tier":"priority"}}}}}
    }
  }},
  "anthropic":{"id":"anthropic","models":{}},
  "google":{"id":"google","models":{}},
  "xai":{"id":"xai","models":{}}
}`

// startUsageMeterServeHarnessWithSyntheticPricing serves the synthetic rates
// through the pricing edge and returns once the lifecycle accepted exactly them.
func startUsageMeterServeHarnessWithSyntheticPricing(t *testing.T, upstreamURL string) *usageMeterServeHarness {
	t.Helper()
	prices := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, usageMeterSyntheticPricing)
	}))
	t.Cleanup(prices.Close)
	harness := startUsageMeterServeHarnessWithEdges(t, upstreamURL, discardLogger(t), func(cfg *config.ServeConfig) {
		cfg.UsagePricingRefreshInterval = time.Hour
	}, nil, func(edges *serveEdges) {
		edges.Pricing = pricing.NewRemote(prices.URL, prices.Client().Transport)
	})
	awaitCachedValue(t, harness.baseURL, "usage_prices", "fetched", usagePricingVersion(usageMeterSyntheticPricing))
	return harness
}

// usagePricingVersion is the content version the pricing cached value reports
// once it accepts artifact.
func usagePricingVersion(artifact string) string {
	sum := sha256.Sum256([]byte(artifact))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// startUsageMeterServeHarnessWithEdges starts the production lifecycle with the
// harness defaults. The GitHub exchange always reaches the harness's own stub,
// which mints a Copilot token whose API base is upstreamURL; every other edge
// refuses requests unless edges points it at a test stub. decorate is passed
// through the lifecycle's registry hook.
func startUsageMeterServeHarnessWithEdges(t *testing.T, upstreamURL string, base *slog.Logger, configure func(*config.ServeConfig), decorate func(shim.Registry) shim.Registry, edges func(*serveEdges), listeners ...net.Listener) *usageMeterServeHarness {
	t.Helper()
	cfg := e2eConfig("gho-usage-meter-serve-harness")
	// Ordinary fixture finalization uses the production shutdown budget. Tests
	// of bounded forced shutdown override it explicitly.
	cfg.ShutdownTimeout = usageMeterFixtureShutdownTimeout
	cfg.ImpersonationRefreshInterval = 0
	// Meter-enabled integration fixtures must never acquire a live pricing edge.
	cfg.UsagePricingRefreshInterval = 0
	cfg.WebSocketHandshakeTimeout = 5 * time.Second
	cfg.ShimUsageMeterEnabled = true
	cfg.UsageDBPath = filepath.Join(t.TempDir(), "usage", "usage.db")
	if configure != nil {
		configure(&cfg)
	}
	serveEdges := exchangeServeEdges(lifecycleExchangeStub(t, upstreamURL, make(chan http.Header, 1)))
	if edges != nil {
		edges(&serveEdges)
	}
	var ln net.Listener
	if len(listeners) != 0 {
		ln = listeners[0]
	} else {
		var err error
		if ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			t.Fatalf("listen: %v", err)
		}
	}
	harness := &usageMeterServeHarness{cfg: cfg, baseURL: "http://" + ln.Addr().String()}
	harness.run = startServeLifecycle(t, base, serveInput{
		Config:   cfg,
		Edges:    serveEdges,
		Listener: ln,
		DecorateRegistry: func(registry shim.Registry) shim.Registry {
			if name := registry[len(registry)-1].Name; name != "usage-meter" {
				t.Errorf("last registration = %q, want usage-meter innermost", name)
			}
			if decorate != nil {
				return decorate(registry)
			}
			return registry
		},
	})
	harness.run.awaitHealthy(t, harness.baseURL)
	return harness
}

// stop cancels the lifecycle and returns its result; repeated calls return the
// same result. A lifecycle still running after the fixture watchdog yields a
// zero Outcome carrying the timeout.
func (h *usageMeterServeHarness) stop() serveResult {
	h.run.cancel()
	select {
	case <-h.run.done:
		return h.run.result
	case <-time.After(usageMeterHarnessStopWatchdog):
		return serveResult{Err: errors.New("serve lifecycle did not stop within the fixture watchdog")}
	}
}

// stopClean stops the lifecycle, requires a clean outcome, and returns the
// Usage store's finalization Report.
func (h *usageMeterServeHarness) stopClean(t *testing.T) sqlitestore.Report {
	t.Helper()
	result := h.stop()
	if result.Outcome != serveClean || result.Err != nil {
		t.Fatalf("serve lifecycle stop = %v (%v), want clean", result.Outcome, result.Err)
	}
	return result.Report
}

// A Transport can retain a completed dial that no request used. Close this
// fixture's client-owned idle sockets before expecting a clean server drain.
// This does not bypass the production graceful/forced drain of active requests.
func (h *usageMeterServeHarness) stopAfterClient(t *testing.T, client *http.Client) sqlitestore.Report {
	t.Helper()
	client.CloseIdleConnections()
	return h.stopClean(t)
}

// seedUsageHistory persists turns at path through an independently opened
// store that is finalized before any serve lifecycle starts on path. Its
// records go to a discarded logger, apart from lifecycle log assertions.
func seedUsageHistory(t *testing.T, path string, turns ...usage.Turn) {
	t.Helper()
	store, err := sqlitestore.Open(path, logging.ForComponent(discardLogger(t), "internal/usage/sqlitestore"))
	if err != nil {
		t.Fatalf("open seed store: %v", err)
	}
	for _, turn := range turns {
		store.Record(turn)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if report := store.Close(ctx); report != (sqlitestore.Report{DriverCleanupCompleted: true}) {
		t.Fatalf("seed usage history report = %+v, want every seeded Turn persisted", report)
	}
}

func dialUsageMeterWebSocket(t *testing.T, baseURL, requestID string) *websocket.Conn {
	t.Helper()
	conn, response, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(baseURL, "http")+"/openai/v1/responses", &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": {"Bearer " + testAPIKey},
			"X-Request-Id":  {requestID},
		},
	})
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		t.Fatalf("dial WebSocket transport: %v", err)
	}
	return conn
}

func assertOpenAICostEventually(t *testing.T, endpoint string, wantTurns int64, wantAmount string) {
	t.Helper()
	now := time.Now().UTC()
	query := report.Query{
		Timezone: "UTC",
		Since:    now.AddDate(0, 0, -1).Format(time.DateOnly),
		Until:    now.AddDate(0, 0, 2).Format(time.DateOnly),
		Surface:  "openai",
	}
	got := waitForUsageReport(t, endpoint, query, func(got report.Report) bool {
		return got.OpenAI != nil && got.OpenAI.Total.Turns == wantTurns
	})
	cost := got.OpenAI.Total.Cost
	if cost.Amount == nil || cost.Amount.String() != wantAmount || cost.PricedTurns != wantTurns || cost.Unpriced != (report.UnpricedCoverage{}) {
		t.Fatalf("OpenAI service-tier cost = %+v, want %d priced Turns and amount %s", cost, wantTurns, wantAmount)
	}

	binary := usageAcceptanceBinary(t)
	output := usageExec(t, binary, nil, 0,
		"usage", "--endpoint", endpoint, "--timezone", "UTC", "--since", query.Since,
		"--until", query.Until, "--surface", "openai", "--json",
	)
	var wire usageCostExecutableWire
	if err := json.Unmarshal([]byte(output), &wire); err != nil {
		t.Fatal(err)
	}
	if wire.OpenAI.Total.Turns != strconv.FormatInt(wantTurns, 10) || wire.OpenAI.Total.Cost.Amount == nil || *wire.OpenAI.Total.Cost.Amount != wantAmount || wire.OpenAI.Total.Cost.PricedTurns != strconv.FormatInt(wantTurns, 10) {
		t.Fatalf("actual CLI service-tier total = %+v, want %d priced Turns and amount %s", wire.OpenAI.Total, wantTurns, wantAmount)
	}
}

func TestRunServeUsageStoreFailurePrecedesBindAndDisabledServeCreatesNothing(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })

	t.Run("requested invalid store fails before bind", func(t *testing.T) {
		root := t.TempDir()
		parent := filepath.Join(root, "not-a-directory")
		sentinel := []byte("preserve this regular file")
		if err := os.WriteFile(parent, sentinel, 0o600); err != nil {
			t.Fatal(err)
		}
		dbPath := filepath.Join(parent, "usage.db")
		logPath := filepath.Join(root, "serve.log")
		code := run([]string{
			"serve", "--apikey", testAPIKey, "--github-oauth-token", "gho-local",
			"--addr", held.Addr().String(), "--shim-usage-meter-enabled=true",
			"--usage-db-path", dbPath, "--log-file", logPath,
			"--impersonation-refresh-interval", "0", "--usage-pricing-refresh-interval", "0",
		}, noEnv(), io.Discard, io.Discard)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		logs, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(logs), "opening usage database failed") || strings.Contains(string(logs), "bind failed") {
			t.Errorf("startup logs do not prove store failure before bind:\n%s", logs)
		}
		// A regular file cannot contain the database on any supported OS; do
		// not require Unix's particular ENOTDIR error or permission semantics.
		if _, err := os.Stat(dbPath); err == nil {
			t.Error("invalid store path unexpectedly contains a database")
		}
		if got, err := os.ReadFile(parent); err != nil || !bytes.Equal(got, sentinel) {
			t.Errorf("invalid parent changed: got %q, %v; want %q", got, err, sentinel)
		}
	})

	t.Run("disabled store has no filesystem effects", func(t *testing.T) {
		root := t.TempDir()
		dbPath := filepath.Join(root, "absent", "usage.db")
		logPath := filepath.Join(root, "serve.log")
		code := run([]string{
			"serve", "--apikey", testAPIKey, "--github-oauth-token", "gho-local",
			"--addr", held.Addr().String(), "--usage-db-path", dbPath,
			"--log-file", logPath, "--impersonation-refresh-interval", "0",
		}, noEnv(), io.Discard, io.Discard)
		if code != 1 {
			t.Fatalf("exit code = %d, want occupied-bind failure", code)
		}
		logs, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(logs), "bind failed") || strings.Contains(string(logs), "usage store finalized") {
			t.Errorf("disabled startup logs = %s", logs)
		}
		if _, err := os.Stat(filepath.Dir(dbPath)); !os.IsNotExist(err) {
			t.Errorf("disabled meter created filesystem artifacts: %v", err)
		}
	})
}

func TestRunServeFinalizesOpenedUsageStoreOnBindFailure(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	root := t.TempDir()
	dbPath := filepath.Join(root, "private", "usage.db")
	logPath := filepath.Join(root, "serve.log")
	code := run([]string{
		"serve", "--apikey", testAPIKey, "--github-oauth-token", "gho-local",
		"--addr", held.Addr().String(), "--shim-usage-meter-enabled=true",
		"--usage-db-path", dbPath, "--log-file", logPath,
		"--impersonation-refresh-interval", "0", "--usage-pricing-refresh-interval", "0",
	}, noEnv(), io.Discard, io.Discard)
	if code != 1 {
		t.Fatalf("exit code = %d, want bind failure", code)
	}
	logs, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"bind failed", "usage store finalized", "driver_cleanup_completed=true"} {
		if !strings.Contains(string(logs), want) {
			t.Errorf("bind-failure logs missing %q:\n%s", want, logs)
		}
	}
	if _, err := os.Stat(dbPath); err != nil {
		t.Errorf("requested usage database not created before bind: %v", err)
	}
}

func TestServeLifecycleMetersBufferedOpenAIResponseWithoutChangingPayload(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("..", "..", "internal", "shim", "testdata", "usage", "openai-responses-buffered.recorded.json"))
	if err != nil {
		t.Fatalf("read recorded response fixture: %v", err)
	}
	// Keep the recorded capture untouched; this listener fixture deliberately
	// adds synthetic response evidence to the copied completion.
	fixture = bytes.Replace(fixture, []byte("  \"status\": \"completed\",\n"), []byte("  \"status\": \"completed\",\n  \"service_tier\": \"default\",\n"), 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(fixture)
	}))
	t.Cleanup(upstream.Close)
	harness := startUsageMeterServeHarnessWithSyntheticPricing(t, upstream.URL)

	req, err := http.NewRequest(http.MethodPost, harness.baseURL+"/openai/v1/responses", strings.NewReader(`{"model":"requested-model","service_tier":"priority"}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req.Header.Set("X-Request-Id", "meter-tracer-request")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("forward response: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read forwarded response: %v", err)
	}
	if string(body) != string(fixture) {
		t.Fatalf("forwarded body changed:\n got: %q\nwant: %q", body, fixture)
	}
	assertOpenAICostEventually(t, harness.baseURL, 1, "0.000168")

	db, report := externalUsageDB(t, harness)
	assertCleanUsageReport(t, report)
	var (
		atMS, inputTokens, cachedTokens, cacheWriteTokens    int64
		outputTokens, reasoningTokens, totalTokens           int64
		requestID, responseID, model, serviceTier, transport string
		turnIndex                                            int
	)
	err = db.QueryRow(`SELECT at_ms, request_id, response_id, turn_index, model, service_tier, transport,
		input_tokens, cached_tokens, cache_write_tokens, output_tokens, reasoning_tokens, total_tokens
		FROM openai_turn`).Scan(
		&atMS, &requestID, &responseID, &turnIndex, &model, &serviceTier, &transport,
		&inputTokens, &cachedTokens, &cacheWriteTokens, &outputTokens, &reasoningTokens, &totalTokens,
	)
	if err != nil {
		t.Fatalf("query buffered OpenAI usage: %v", err)
	}
	if atMS <= 0 || requestID != "meter-tracer-request" || responseID != "resp_redacted_recorded_buffered" ||
		turnIndex != 0 || model != "gpt-5.6-sol" || serviceTier != "default" || transport != "buffered" || inputTokens != 12 ||
		cachedTokens != 0 || cacheWriteTokens != 0 || outputTokens != 6 || reasoningTokens != 0 || totalTokens != 18 {
		t.Errorf("persisted row = at_ms:%d request:%q response:%q turn:%d model:%q transport:%q usage:[%d %d %d %d %d %d]",
			atMS, requestID, responseID, turnIndex, model, transport, inputTokens, cachedTokens, cacheWriteTokens, outputTokens, reasoningTokens, totalTokens)
	}
}

func TestServeLifecycleMetersOpenAISSECompletionWithoutChangingFrames(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("..", "..", "internal", "shim", "testdata", "usage", "openai-responses-sse.recorded.sse"))
	if err != nil {
		t.Fatalf("read recorded SSE fixture: %v", err)
	}
	// Add synthetic evidence only to this copied frame, not the recorded file.
	fixture = bytes.Replace(fixture, []byte(`"status":"completed",`), []byte(`"status":"completed","service_tier":"priority",`), 1)
	frameEnd := bytes.Index(fixture, []byte("\n\n"))
	if frameEnd < 0 {
		t.Fatal("recorded SSE fixture has no frame separator")
	}
	fixture = fixture[:frameEnd+2]
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(fixture)
	}))
	t.Cleanup(upstream.Close)
	harness := startUsageMeterServeHarnessWithSyntheticPricing(t, upstream.URL)

	req, err := http.NewRequest(http.MethodPost, harness.baseURL+"/openai/v1/responses", strings.NewReader(`{"model":"requested-model"}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req.Header.Set("X-Request-Id", "meter-sse-tracer-request")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("forward SSE response: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read forwarded SSE response: %v", err)
	}
	if !bytes.Equal(body, fixture) {
		t.Fatalf("forwarded SSE frames changed:\n got: %q\nwant: %q", body, fixture)
	}
	assertOpenAICostEventually(t, harness.baseURL, 1, "0.000896")

	db, report := externalUsageDB(t, harness)
	assertCleanUsageReport(t, report)
	var (
		atMS, inputTokens, cachedTokens, cacheWriteTokens    int64
		outputTokens, reasoningTokens, totalTokens           int64
		requestID, responseID, model, serviceTier, transport string
		turnIndex                                            int
	)
	err = db.QueryRow(`SELECT at_ms, request_id, response_id, turn_index, model, service_tier, transport,
		input_tokens, cached_tokens, cache_write_tokens, output_tokens, reasoning_tokens, total_tokens
		FROM openai_turn`).Scan(
		&atMS, &requestID, &responseID, &turnIndex, &model, &serviceTier, &transport,
		&inputTokens, &cachedTokens, &cacheWriteTokens, &outputTokens, &reasoningTokens, &totalTokens,
	)
	if err != nil {
		t.Fatalf("query OpenAI SSE usage: %v", err)
	}
	if atMS <= 0 || requestID != "meter-sse-tracer-request" || responseID != "resp_redacted_recorded_sse" ||
		turnIndex != 0 || model != "gpt-5.6-sol" || serviceTier != "priority" || transport != "sse" || inputTokens != 12 ||
		cachedTokens != 0 || cacheWriteTokens != 0 || outputTokens != 20 || reasoningTokens != 12 || totalTokens != 32 {
		t.Errorf("persisted row = at_ms:%d request:%q response:%q turn:%d model:%q transport:%q usage:[%d %d %d %d %d %d]",
			atMS, requestID, responseID, turnIndex, model, transport, inputTokens, cachedTokens, cacheWriteTokens, outputTokens, reasoningTokens, totalTokens)
	}
}

func TestServeLifecycleMetersResponsesSSEWithChangingItemIDs(t *testing.T) {
	const stream = "event: response.output_item.added\ndata: " + `{"type":"response.output_item.added","output_index":0,"item":{"id":"item-first"}}` + "\n\n" +
		"event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","output_index":0,"item_id":"item-delta","delta":"hello"}` + "\n\n" +
		"event: response.completed\ndata: " + `{"type":"response.completed","response":{"id":"response-native","model":"model-native","status":"completed","output":[{"id":"item-final"}],"usage":{"input_tokens":8012,"input_tokens_details":{"cached_tokens":6000,"cache_write_tokens":2000},"output_tokens":9,"output_tokens_details":{"reasoning_tokens":4},"total_tokens":8021}}}` + "\n\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
	}))
	t.Cleanup(upstream.Close)
	harness := startUsageMeterServeHarness(t, upstream.URL, discardLogger(t), nil, nil)
	resp, body := doUsagePOST(t, t.Context(), harness.baseURL, "/openai/v1/responses", "changing-item-ids", `{"model":"requested-model","stream":true}`)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("SSE response = %d %q: %s", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}
	if string(body) != stream {
		t.Errorf("forwarded SSE frames changed:\n got: %q\nwant: %q", body, stream)
	}

	db, report := externalUsageDB(t, harness)
	assertCleanUsageReport(t, report)
	if got := queryUsageCount(t, db, "openai_turn", ""); got != 1 {
		t.Fatalf("usage rows = %d, want one completion", got)
	}
	var requestID, responseID, model, transport string
	var turnIndex, input, cached, cacheWrite, output, reasoning, total int64
	err := db.QueryRow(`SELECT request_id, response_id, model, transport, turn_index,
		input_tokens, cached_tokens, cache_write_tokens, output_tokens, reasoning_tokens, total_tokens FROM openai_turn`).Scan(
		&requestID, &responseID, &model, &transport, &turnIndex, &input, &cached, &cacheWrite, &output, &reasoning, &total)
	if err != nil {
		t.Fatal(err)
	}
	if requestID != "changing-item-ids" || responseID != "response-native" || model != "model-native" || transport != "sse" || turnIndex != 0 ||
		input != 8012 || cached != 6000 || cacheWrite != 2000 || output != 9 || reasoning != 4 || total != 8021 {
		t.Errorf("persisted native completion = %q %q %q %q turn=%d counts=[%d %d %d %d %d %d]",
			requestID, responseID, model, transport, turnIndex, input, cached, cacheWrite, output, reasoning, total)
	}
}

type usageServerMessage struct {
	kind websocket.MessageType
	data []byte
}

func serveUsageMessages(t *testing.T, w http.ResponseWriter, r *http.Request, messages []usageServerMessage) {
	t.Helper()
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		t.Errorf("accept WebSocket: %v", err)
		return
	}
	defer conn.CloseNow()
	writeUsageMessages(t, t.Context(), conn, messages)
}

func writeUsageMessages(t *testing.T, ctx context.Context, conn *websocket.Conn, messages []usageServerMessage) {
	t.Helper()
	for i, msg := range messages {
		if err := conn.Write(ctx, msg.kind, msg.data); err != nil {
			t.Errorf("write upstream Message %d: %v", i, err)
			return
		}
	}
	_ = conn.Close(websocket.StatusNormalClosure, "completed")
}

func checkUsageMessages(t *testing.T, ctx context.Context, conn *websocket.Conn, messages []usageServerMessage) {
	t.Helper()
	for i, want := range messages {
		kind, data, err := conn.Read(ctx)
		if err != nil || kind != want.kind || !bytes.Equal(data, want.data) {
			t.Fatalf("Message %d = (%v, %q, %v), want (%v, %q)", i, kind, data, err, want.kind, want.data)
		}
	}
	if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Errorf("WebSocket close = %v, want normal completion", err)
	}
}

func TestServeLifecycleMetersOpenAIWebSocketCompletionsWithoutChangingMessages(t *testing.T) {
	recorded, err := os.ReadFile(filepath.Join("..", "..", "internal", "shim", "testdata", "usage", "openai-responses-websocket.recorded.jsonl"))
	if err != nil {
		t.Fatalf("read recorded WebSocket fixture: %v", err)
	}
	// The recorded WebSocket capture remains byte-unchanged; every other Message
	// and the buffered payload in this mixed sequence is explicitly synthetic.
	messages := []usageServerMessage{
		{kind: websocket.MessageText, data: []byte(`{"type":"response.failed","response":{"id":"failed","model":"not-recorded","status":"failed","usage":{"input_tokens":99,"output_tokens":99}}}`)},
		{kind: websocket.MessageBinary, data: []byte(`{"type":"response.completed","response":{"id":"incomplete","model":"not-recorded","status":"incomplete","usage":{"input_tokens":98,"output_tokens":98}}}`)},
		{kind: websocket.MessageText, data: []byte(`{"type":"response.output_item.added","output_index":0,"item":{"id":"item-first"}}`)},
		{kind: websocket.MessageBinary, data: []byte(`{"type":"response.output_text.delta","output_index":0,"item_id":"item-delta","delta":"hello"}`)},
		{kind: websocket.MessageText, data: []byte(`{"type":"response.completed","response":{"id":"resp-ws-a","model":"gpt-5.6-sol","status":"completed","service_tier":"priority","output":[{"id":"item-final"}],"usage":{"input_tokens":3,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens":5,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":8}}}`)},
		{kind: websocket.MessageBinary, data: []byte(`{"type":"response.completed","response":`)},
		{kind: websocket.MessageText, data: []byte(`{"type":"error","error":{"message":"session continues"}}`)},
		{kind: websocket.MessageText, data: bytes.TrimSuffix(recorded, []byte("\n"))},
		{kind: websocket.MessageBinary, data: []byte(`{"type":"response.incomplete","response":{"id":"incomplete-terminal","model":"not-recorded","status":"incomplete","usage":{"input_tokens":97,"output_tokens":97}}}`)},
		{kind: websocket.MessageBinary, data: []byte(`{"type":"response.completed","response":{"id":"resp-ws-b","model":"gpt-5.6-sol","status":"completed","service_tier":"fast","usage":{"input_tokens":7,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens":11,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":18}}}`)},
		{kind: websocket.MessageText, data: []byte(`{"type":"response.completed","response":{"id":"resp-ws-null","model":"gpt-5.6-sol","status":"completed","service_tier":null,"usage":{"input_tokens":1,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens":1,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":2}}}`)},
		{kind: websocket.MessageText, data: []byte(`{"type":"response.completed","response":{"id":"resp-ws-empty","model":"gpt-5.6-sol","status":"completed","service_tier":"","usage":{"input_tokens":1,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens":2,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":3}}}`)},
		{kind: websocket.MessageText, data: []byte(`{"type":"response.completed","response":{"id":"resp-ws-unknown","model":"gpt-5.6-sol","status":"completed","service_tier":"future","usage":{"input_tokens":2,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens":1,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":3}}}`)},
	}
	bufferedPayload := []byte(`{"id":"resp-shared-http","model":"gpt-5.6-sol","status":"completed","service_tier":"default","usage":{"input_tokens":2,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens":3,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":5}}`)
	clientMessage := []byte(`{"type":"response.create","model":"requested-model"}`)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(bufferedPayload)
			return
		}
		conn, acceptErr := websocket.Accept(w, r, nil)
		if acceptErr != nil {
			t.Errorf("accept upstream WebSocket: %v", acceptErr)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		kind, data, readErr := conn.Read(context.Background())
		if readErr != nil {
			t.Errorf("read upstream client Message: %v", readErr)
			return
		}
		if kind != websocket.MessageText || !bytes.Equal(data, clientMessage) {
			t.Errorf("upstream client Message = (%v, %q), want exact text %q", kind, data, clientMessage)
		}
		writeUsageMessages(t, context.Background(), conn, messages)
	}))
	t.Cleanup(upstream.Close)
	harness := startUsageMeterServeHarnessWithSyntheticPricing(t, upstream.URL)
	baseURL := harness.baseURL

	_, httpBody := doUsagePOST(t, t.Context(), baseURL, "/openai/v1/responses", "meter-shared-http-request", `{"model":"requested-http-model"}`)
	if !bytes.Equal(httpBody, bufferedPayload) {
		t.Fatalf("shared-sink HTTP body = %q, want exact %q", httpBody, bufferedPayload)
	}

	conn := dialUsageMeterWebSocket(t, baseURL, "meter-websocket-tracer-request")
	defer conn.CloseNow()
	wsCtx, wsCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer wsCancel()
	if err := conn.Write(wsCtx, websocket.MessageText, clientMessage); err != nil {
		t.Fatalf("write client Message: %v", err)
	}
	checkUsageMessages(t, wsCtx, conn, messages)
	assertOpenAICostEventually(t, harness.baseURL, 7, "0.001332")

	db, report := externalUsageDB(t, harness)
	assertCleanUsageReport(t, report)
	var attributedWebSocketRows int
	if err := db.QueryRow(`SELECT count(*) FROM openai_turn WHERE transport='websocket' AND requested_model IS NOT NULL`).Scan(&attributedWebSocketRows); err != nil || attributedWebSocketRows != 0 {
		t.Errorf("WebSocket requested-model rows = %d, %v; want zero", attributedWebSocketRows, err)
	}
	var httpRequestID, httpResponseID, httpModel, httpServiceTier, httpTransport string
	var httpTurnIndex int
	if err := db.QueryRow(`SELECT request_id, response_id, turn_index, model, service_tier, transport FROM openai_turn WHERE transport = 'buffered'`).Scan(
		&httpRequestID, &httpResponseID, &httpTurnIndex, &httpModel, &httpServiceTier, &httpTransport,
	); err != nil {
		t.Fatalf("query shared-sink HTTP usage: %v", err)
	}
	if httpRequestID != "meter-shared-http-request" || httpResponseID != "resp-shared-http" || httpTurnIndex != 0 ||
		httpModel != "gpt-5.6-sol" || httpServiceTier != "default" || httpTransport != "buffered" {
		t.Errorf("shared-sink HTTP row = request:%q response:%q turn:%d model:%q transport:%q",
			httpRequestID, httpResponseID, httpTurnIndex, httpModel, httpTransport)
	}

	rows, err := db.Query(`SELECT at_ms, request_id, response_id, turn_index, model, service_tier, transport,
		input_tokens, cached_tokens, cache_write_tokens, output_tokens, reasoning_tokens, total_tokens
		FROM openai_turn WHERE transport = 'websocket' ORDER BY id`)
	if err != nil {
		t.Fatalf("query OpenAI WebSocket usage: %v", err)
	}
	defer rows.Close()
	wantRows := []struct {
		responseID     string
		model          string
		input          int64
		output         int64
		optionals      [4]int64
		optionalsValid bool
		serviceTier    sql.NullString
	}{
		{responseID: "resp-ws-a", model: "gpt-5.6-sol", input: 3, output: 5, optionals: [4]int64{0, 0, 0, 8}, optionalsValid: true, serviceTier: sql.NullString{String: "priority", Valid: true}},
		{
			responseID: "resp_redacted_recorded_websocket", model: "gpt-5.6-sol", input: 12, output: 20,
			optionals: [4]int64{0, 0, 12, 32}, optionalsValid: true,
		},
		{responseID: "resp-ws-b", model: "gpt-5.6-sol", input: 7, output: 11, optionals: [4]int64{0, 0, 0, 18}, optionalsValid: true, serviceTier: sql.NullString{String: "fast", Valid: true}},
		{responseID: "resp-ws-null", model: "gpt-5.6-sol", input: 1, output: 1, optionals: [4]int64{0, 0, 0, 2}, optionalsValid: true},
		{responseID: "resp-ws-empty", model: "gpt-5.6-sol", input: 1, output: 2, optionals: [4]int64{0, 0, 0, 3}, optionalsValid: true, serviceTier: sql.NullString{String: "", Valid: true}},
		{responseID: "resp-ws-unknown", model: "gpt-5.6-sol", input: 2, output: 1, optionals: [4]int64{0, 0, 0, 3}, optionalsValid: true, serviceTier: sql.NullString{String: "future", Valid: true}},
	}
	for i, want := range wantRows {
		if !rows.Next() {
			t.Fatalf("persisted WebSocket rows ended at %d, want %d", i, len(wantRows))
		}
		var atMS, input, output int64
		var requestID, responseID, model, transport string
		var serviceTier sql.NullString
		var turnIndex int
		var optionals [4]sql.NullInt64
		if err := rows.Scan(&atMS, &requestID, &responseID, &turnIndex, &model, &serviceTier, &transport,
			&input, &optionals[0], &optionals[1], &output, &optionals[2], &optionals[3]); err != nil {
			t.Fatalf("scan OpenAI WebSocket row %d: %v", i, err)
		}
		if atMS <= 0 || requestID != "meter-websocket-tracer-request" || responseID != want.responseID ||
			turnIndex != i || model != want.model || serviceTier != want.serviceTier || transport != "websocket" || input != want.input || output != want.output {
			t.Errorf("persisted WebSocket row %d = at_ms:%d request:%q response:%q turn:%d model:%q transport:%q usage:[%d %d]",
				i, atMS, requestID, responseID, turnIndex, model, transport, input, output)
		}
		for field, got := range optionals {
			if got.Valid != want.optionalsValid || got.Valid && got.Int64 != want.optionals[field] {
				t.Errorf("persisted WebSocket row %d optional %d = %+v, want valid=%t value=%d",
					i, field, got, want.optionalsValid, want.optionals[field])
			}
		}
	}
	if rows.Next() {
		t.Fatal("persisted more OpenAI WebSocket rows than expected")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate OpenAI WebSocket rows: %v", err)
	}
}

func TestServeLifecycleResponsesTierEvidenceAcrossTransports(t *testing.T) {
	for _, tc := range []struct {
		name, members string
		want          sql.NullString
	}{
		{"empty", `"service_tier":""`, sql.NullString{Valid: true}},
		{"duplicate", `"service_tier":"priority","service_tier":"default"`, sql.NullString{}},
		{"invalid", `"service_tier":42`, sql.NullString{}},
		{"unrelated", `"service_tier":"priority","other":"\uD800"`, sql.NullString{String: "priority", Valid: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := `{"id":"r","model":"reported","status":"completed",` + tc.members + `,"usage":{"input_tokens":7,"output_tokens":3}}`
			event := `{"type":"response.completed","response":` + response + `}`
			stream := "event: response.completed\ndata: " + event + "\n\n"
			messages := []usageServerMessage{{websocket.MessageText, []byte(event)}}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.EqualFold(r.Header.Get("Upgrade"), "websocket"):
					serveUsageMessages(t, w, r, messages)
				case r.URL.Query().Get("mode") == "sse":
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, stream)
				default:
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, response)
				}
			}))
			t.Cleanup(upstream.Close)
			h := startUsageMeterServeHarness(t, upstream.URL, discardLogger(t), nil, nil)
			for transport, want := range map[string]string{"buffered": response, "sse": stream} {
				resp, body := doUsagePOST(t, t.Context(), h.baseURL, "/openai/v1/responses?mode="+transport, transport, `{"model":"requested","service_tier":"flex"}`)
				if resp.StatusCode != http.StatusOK || string(body) != want {
					t.Fatalf("%s response = %d %q, want 200 %q", transport, resp.StatusCode, body, want)
				}
			}
			conn := dialUsageMeterWebSocket(t, h.baseURL, "websocket")
			defer conn.CloseNow()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			checkUsageMessages(t, ctx, conn, messages)

			db, report := externalUsageDB(t, h)
			assertCleanUsageReport(t, report)
			if n := queryUsageCount(t, db, "openai_turn", ""); n != 3 {
				t.Fatalf("got %d Turns, want one per transport", n)
			}
			for _, transport := range []string{"buffered", "sse", "websocket"} {
				var tier sql.NullString
				err := db.QueryRow(`SELECT service_tier FROM openai_turn
					WHERE transport=? AND response_id='r' AND model='reported' AND input_tokens=7 AND output_tokens=3`, transport).Scan(&tier)
				if err != nil || tier != tc.want {
					t.Errorf("%s Turn: service_tier=%+v, err=%v, want %+v", transport, tier, err, tc.want)
				}
			}
		})
	}
}

func TestServeLifecycleResponsesUsageIsLocalToEachWebSocketSession(t *testing.T) {
	// B starts first. Neither its provisional evidence nor the malformed
	// completion can supply fields to a later event. A repeats verbatim.
	const duplicateTier = `{"type":"response.completed","response":{"id":"a","model":"reported-a","status":"completed","service_tier":"priority","service_tier":"default","usage":{"input_tokens":1,"output_tokens":2}}}`
	const emptyTier = `{"type":"response.completed","response":{"id":"b","model":"reported-b","status":"completed","service_tier":"","unrelated":"\uD800","usage":{"input_tokens":3,"output_tokens":4}}}`
	messages := []usageServerMessage{
		{websocket.MessageText, []byte(`{"type":"response.created","response":{"id":"b","model":"early","service_tier":"priority"}}`)},
		{websocket.MessageBinary, []byte(duplicateTier)},
		{websocket.MessageText, []byte(`{"type":"response.completed","response":`)},
		{websocket.MessageBinary, []byte(`{"type":"response.completed","response":{"id":"b","status":"completed","usage":{"input_tokens":5,"output_tokens":6}}}`)},
		{websocket.MessageText, []byte(emptyTier)},
		{websocket.MessageText, []byte(duplicateTier)},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveUsageMessages(t, w, r, messages)
	}))
	t.Cleanup(upstream.Close)
	h := startUsageMeterServeHarness(t, upstream.URL, discardLogger(t), nil, nil)
	sessions := []string{"first-handshake", "second-handshake"}
	for _, id := range sessions {
		conn := dialUsageMeterWebSocket(t, h.baseURL, id)
		defer conn.CloseNow()
		checkUsageMessages(t, ctx, conn, messages)
	}

	db, report := externalUsageDB(t, h)
	assertCleanUsageReport(t, report)
	want := []struct {
		responseID, model string
		tier              sql.NullString
		input, output     int
	}{
		{"a", "reported-a", sql.NullString{}, 1, 2},
		{"b", "reported-b", sql.NullString{Valid: true}, 3, 4},
		{"a", "reported-a", sql.NullString{}, 1, 2},
	}
	if n := queryUsageCount(t, db, "openai_turn", ""); n != len(sessions)*len(want) {
		t.Fatalf("got %d Turns, want three per session", n)
	}
	for _, id := range sessions {
		for index, turn := range want {
			var model string
			var tier, requested sql.NullString
			var input, output int
			err := db.QueryRow(`SELECT model, service_tier, requested_model, input_tokens, output_tokens
				FROM openai_turn WHERE transport='websocket' AND request_id=? AND turn_index=? AND response_id=?`,
				id, index, turn.responseID).Scan(&model, &tier, &requested, &input, &output)
			if err != nil || model != turn.model || requested.Valid || tier != turn.tier || input != turn.input || output != turn.output {
				t.Errorf("%s Turn %d: model=%q tier=%+v requested=%+v counts=%d/%d err=%v, want %+v and no Requested model", id, index, model, tier, requested, input, output, err, turn)
			}
		}
	}
}

func TestServeLifecycleRetainsOpenAIWebSocketUsageWhenSessionLaterFails(t *testing.T) {
	completion := []byte(`{"type":"response.completed","response":{"id":"resp-before-session-error","model":"reported-before-session-error","status":"completed","usage":{"input_tokens":5,"output_tokens":8}}}`)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept upstream WebSocket: %v", err)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		if _, _, err := conn.Read(context.Background()); err != nil {
			return
		}
		if err := conn.Write(context.Background(), websocket.MessageText, completion); err != nil {
			t.Errorf("write completion before session failure: %v", err)
			return
		}
		_ = conn.CloseNow()
	}))
	t.Cleanup(upstream.Close)

	var logs bytes.Buffer
	base := newPhase4Logger(t, &logs)
	harness := startUsageMeterServeHarness(t, upstream.URL, base, nil, nil)
	conn := dialUsageMeterWebSocket(t, harness.baseURL, "websocket-later-session-error")
	wsCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Write(wsCtx, websocket.MessageText, []byte(`{"type":"response.create"}`)); err != nil {
		t.Fatalf("write client Message: %v", err)
	}
	kind, data, err := conn.Read(wsCtx)
	if err != nil || kind != websocket.MessageText || !bytes.Equal(data, completion) {
		t.Fatalf("completion before session failure = kind:%v data:%q err:%v", kind, data, err)
	}
	if _, _, err := conn.Read(wsCtx); websocket.CloseStatus(err) != websocket.StatusInternalError {
		t.Fatalf("session close = %v, want 1011 after upstream failure", err)
	}
	_ = conn.CloseNow()

	db, report := externalUsageDB(t, harness)
	assertCleanUsageReport(t, report)
	var requestID, responseID, model, transport string
	var inputTokens, outputTokens int64
	if err := db.QueryRow(`SELECT request_id, response_id, model, transport, input_tokens, output_tokens FROM openai_turn`).Scan(
		&requestID, &responseID, &model, &transport, &inputTokens, &outputTokens,
	); err != nil {
		t.Fatalf("query retained WebSocket usage: %v", err)
	}
	if requestID != "websocket-later-session-error" || responseID != "resp-before-session-error" ||
		model != "reported-before-session-error" || transport != "websocket" || inputTokens != 5 || outputTokens != 8 {
		t.Errorf("retained WebSocket row = request:%q response:%q model:%q transport:%q usage:[%d %d]",
			requestID, responseID, model, transport, inputTokens, outputTokens)
	}
	logText := logs.String()
	accessLines := phase4LogLinesContaining(logText, "msg=access", "request_id=websocket-later-session-error")
	if len(accessLines) != 1 {
		t.Fatalf("terminal access records = %d, want one after handler completion:\n%s", len(accessLines), logText)
	}
	for _, want := range []string{"terminal_reason=error", "close_code=1011", "msgs_u2c=1", "hook_overruns=0"} {
		if !strings.Contains(accessLines[0], want) {
			t.Errorf("session-error access record missing %q: %s", want, accessLines[0])
		}
	}
}

type downstreamWriteFailureListener struct {
	net.Listener
	armed      chan struct{}
	failed     chan struct{}
	armOnce    sync.Once
	failedOnce sync.Once
}

func newDownstreamWriteFailureListener(t *testing.T) *downstreamWriteFailureListener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return &downstreamWriteFailureListener{
		Listener: listener,
		armed:    make(chan struct{}),
		failed:   make(chan struct{}),
	}
}

func (l *downstreamWriteFailureListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &downstreamWriteFailureConn{Conn: conn, listener: l}, nil
}

func (l *downstreamWriteFailureListener) Arm() {
	l.armOnce.Do(func() { close(l.armed) })
}

type downstreamWriteFailureConn struct {
	net.Conn
	listener *downstreamWriteFailureListener
}

func (c *downstreamWriteFailureConn) Write(payload []byte) (int, error) {
	select {
	case <-c.listener.armed:
		c.listener.failedOnce.Do(func() { close(c.listener.failed) })
		return 0, errors.New("forced downstream write failure")
	default:
		return c.Conn.Write(payload)
	}
}

type heldServerMessageShim struct {
	entered     chan struct{}
	release     chan struct{}
	enteredOnce sync.Once
	releaseOnce sync.Once
}

func newHeldServerMessageShim() *heldServerMessageShim {
	return &heldServerMessageShim{entered: make(chan struct{}), release: make(chan struct{})}
}

func (s *heldServerMessageShim) TransformServerMessage(_ context.Context, _ *shim.Message) bool {
	s.enteredOnce.Do(func() { close(s.entered) })
	<-s.release
	return true
}

func (s *heldServerMessageShim) Release() {
	s.releaseOnce.Do(func() { close(s.release) })
}

func withHeldServerMessageShim(held *heldServerMessageShim) func(shim.Registry) shim.Registry {
	return withOuterShim(shimtest.WS("hold-after-usage-observation", func(context.Context) any { return held }))
}

func TestServeLifecycleRetainsOpenAIWebSocketUsageObservedBeforeDownstreamWriteFailure(t *testing.T) {
	completion := []byte(`{"type":"response.completed","response":{"id":"resp-before-write-failure","model":"reported-before-write-failure","status":"completed","usage":{"input_tokens":13,"output_tokens":21}}}`)
	upstreamClosed := make(chan websocket.StatusCode, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept upstream WebSocket: %v", err)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		if _, _, err := conn.Read(context.Background()); err != nil {
			return
		}
		if err := conn.Write(context.Background(), websocket.MessageText, completion); err != nil {
			t.Errorf("write completion before downstream failure: %v", err)
			return
		}
		_, _, err = conn.Read(context.Background())
		upstreamClosed <- websocket.CloseStatus(err)
	}))
	t.Cleanup(upstream.Close)

	held := newHeldServerMessageShim()
	t.Cleanup(held.Release)
	listener := newDownstreamWriteFailureListener(t)
	var logs bytes.Buffer
	base := newPhase4Logger(t, &logs)
	harness := startUsageMeterServeHarness(t, upstream.URL, base, nil, withHeldServerMessageShim(held), listener)
	conn := dialUsageMeterWebSocket(t, harness.baseURL, "websocket-downstream-write-failure")
	t.Cleanup(func() { _ = conn.CloseNow() })
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"response.create"}`)); err != nil {
		t.Fatalf("write client Message: %v", err)
	}
	select {
	case <-held.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("outer Shim did not hold the Message after the Usage meter observed it")
	}
	// The WebSocket handshake and usage observation are complete. The next
	// downstream transport write is therefore the released completion itself.
	listener.Arm()
	held.Release()
	select {
	case <-listener.failed:
	case <-time.After(2 * time.Second):
		t.Fatal("proxy did not attempt the forced downstream write")
	}
	select {
	case got := <-upstreamClosed:
		if got != websocket.StatusInternalError {
			t.Fatalf("upstream close status = %v, want 1011 after forced downstream write failure", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("proxy did not process the forced downstream write failure")
	}

	db, report := externalUsageDB(t, harness)
	assertCleanUsageReport(t, report)
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM openai_turn WHERE request_id = 'websocket-downstream-write-failure' AND response_id = 'resp-before-write-failure' AND transport = 'websocket'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Errorf("retained rows = %d, want completion observed before failed downstream write", count)
	}
	logText := logs.String()
	accessLines := phase4LogLinesContaining(logText, "msg=access", "request_id=websocket-downstream-write-failure")
	if len(accessLines) != 1 {
		t.Fatalf("terminal access records = %d, want sole after-handler summary:\n%s", len(accessLines), logText)
	}
	if !strings.Contains(accessLines[0], "msgs_u2c=0") || !strings.Contains(accessLines[0], "bytes_u2c=0") {
		t.Errorf("downstream-failure access record counted an unwritten completion: %s", accessLines[0])
	}
}

// holdUsageRuntimeFailure preserves queued observations by blocking the writer's
// first real failure record, not an earlier queue-pressure-only record. Callers
// defer Release so a failed assertion cannot leave lifecycle cleanup log-blocked.
func holdUsageRuntimeFailure(t *testing.T) *recordSink {
	t.Helper()
	hold := newRecordHold(t, "usage observations lost")
	hold.matches = func(record capturedRecord) bool {
		return record.attrs[logging.ComponentKey].String() == "internal/usage/sqlitestore" &&
			record.attrs[logging.RuntimeWriteLossesKey].Uint64() > 0 &&
			record.attrs[logging.FailureClassKey].String() == "transient"
	}
	return &recordSink{hold: hold}
}

// recoverUsageAfterContention runs only once the initial producers are quiescent.
// A recovery record proves a new nonempty batch was dequeued after the held
// failure, leaving room for the recovery observation; it need not drain the queue.
func recoverUsageAfterContention(t *testing.T, sink *recordSink, locker *sql.DB) {
	t.Helper()
	select {
	case <-sink.hold.reached:
	case <-time.After(10 * time.Second):
		t.Fatal("usage writer did not report a real runtime failure under contention")
	}
	if _, err := locker.Exec("ROLLBACK"); err != nil {
		t.Fatalf("release usage database lock: %v", err)
	}
	sink.hold.Release()
	recovered := sink.await(t, "usage storage recovered")
	if recovered.attrs[logging.ComponentKey].String() != "internal/usage/sqlitestore" ||
		recovered.attrs[logging.FailureClassKey].String() != "recovered" ||
		recovered.attrs[logging.RuntimeWriteLossesKey].Uint64() == 0 {
		t.Fatalf("unexpected storage recovery record: %+v", recovered)
	}
}

func TestServeLifecycleOpenAIWebSocketStaysResponsiveWhileRealStoreIsFullAndFailing(t *testing.T) {
	const submissions = 1153
	completion := []byte(`{"type":"response.completed","response":{"id":"resp-duplicate-under-lock","model":"reported-under-lock","status":"completed","usage":{"input_tokens":1,"output_tokens":2}}}`)
	recovery := []byte(`{"type":"response.completed","response":{"id":"resp-after-lock","model":"reported-after-lock","status":"completed","usage":{"input_tokens":3,"output_tokens":5}}}`)
	sendRecovery := make(chan struct{})
	var sendRecoveryOnce sync.Once
	releaseRecovery := func() { sendRecoveryOnce.Do(func() { close(sendRecovery) }) }
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept upstream WebSocket: %v", err)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		if _, _, err := conn.Read(context.Background()); err != nil {
			return
		}
		for range submissions {
			if err := conn.Write(context.Background(), websocket.MessageText, completion); err != nil {
				return
			}
		}
		<-sendRecovery
		if err := conn.Write(context.Background(), websocket.MessageBinary, recovery); err != nil {
			return
		}
		_ = conn.Close(websocket.StatusNormalClosure, "done")
	}))
	t.Cleanup(upstream.Close)
	t.Cleanup(releaseRecovery)

	sink := holdUsageRuntimeFailure(t)
	defer sink.hold.Release()
	base := slog.New(capturingHandler{sink: sink})
	harness := startUsageMeterServeHarness(t, upstream.URL, base, nil, nil)
	locker, err := sql.Open("sqlite", harness.cfg.UsageDBPath)
	if err != nil {
		t.Fatalf("open external SQLite locker: %v", err)
	}
	defer locker.Close()
	locker.SetMaxOpenConns(1)
	if _, err := locker.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("lock usage database: %v", err)
	}
	locked := true
	defer func() {
		if locked {
			_, _ = locker.Exec("ROLLBACK")
		}
	}()

	conn := dialUsageMeterWebSocket(t, harness.baseURL, "websocket-while-store-locked")
	readCtx, readCancel := context.WithTimeout(context.Background(), 4*time.Second)
	if err := conn.Write(readCtx, websocket.MessageText, []byte(`{"type":"response.create"}`)); err != nil {
		readCancel()
		t.Fatalf("write client Message: %v", err)
	}
	started := time.Now()
	for index := range submissions {
		kind, data, err := conn.Read(readCtx)
		if err != nil {
			readCancel()
			t.Fatalf("read locked-store Message %d: %v", index, err)
		}
		if kind != websocket.MessageText || !bytes.Equal(data, completion) {
			readCancel()
			t.Fatalf("locked-store Message %d changed: kind=%v data=%q", index, kind, data)
		}
	}
	elapsed := time.Since(started)
	readCancel()
	if elapsed >= 4*time.Second {
		t.Fatalf("WebSocket pump took %s while SQLite writer was blocked, want prompt nonblocking forwarding", elapsed)
	}

	// Observe the native write failure, then actual writer progress after unlock
	// before releasing the sole remaining producer at the WebSocket edge.
	recoverUsageAfterContention(t, sink, locker)
	locked = false
	releaseRecovery()
	recoveryCtx, recoveryCancel := context.WithTimeout(context.Background(), 2*time.Second)
	kind, data, err := conn.Read(recoveryCtx)
	if err != nil || kind != websocket.MessageBinary || !bytes.Equal(data, recovery) {
		recoveryCancel()
		t.Fatalf("recovery Message = kind:%v data:%q err:%v", kind, data, err)
	}
	if _, _, err := conn.Read(recoveryCtx); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Errorf("recovered WebSocket close = %v, want normal", err)
	}
	recoveryCancel()
	_ = conn.CloseNow()

	report := harness.stopClean(t)
	if report.QueueFullDrops == 0 || report.RuntimeWriteLosses == 0 || report.LateAfterCutoffDrops != 0 ||
		report.FinalFlushLosses != 0 || !report.DriverCleanupCompleted {
		t.Fatalf("locked/failing-store shutdown report = %+v", report)
	}
	db, err := sql.Open("sqlite", harness.cfg.UsageDBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var rows, distinctOrdinals, recoveryRows int
	var maxOrdinal int
	if err := db.QueryRow(`SELECT count(*), count(DISTINCT turn_index), max(turn_index),
		count(*) FILTER (WHERE response_id = 'resp-after-lock') FROM openai_turn WHERE transport = 'websocket'`).Scan(
		&rows, &distinctOrdinals, &maxOrdinal, &recoveryRows,
	); err != nil {
		t.Fatalf("query locked-store WebSocket usage: %v", err)
	}
	attempts := submissions + 1
	if rows+int(report.QueueFullDrops)+int(report.RuntimeWriteLosses) != attempts {
		t.Errorf("persisted %d + queue drops %d + runtime losses %d = %d, want %d submission attempts",
			rows, report.QueueFullDrops, report.RuntimeWriteLosses,
			rows+int(report.QueueFullDrops)+int(report.RuntimeWriteLosses), attempts)
	}
	if distinctOrdinals != rows || recoveryRows != 1 || maxOrdinal != submissions {
		t.Errorf("persisted ordinals/recovery = distinct:%d rows:%d max:%d recovery:%d", distinctOrdinals, rows, maxOrdinal, recoveryRows)
	}
}

func TestServeLifecycleFinalizesPendingUsageWithAFreshBudgetAfterForcedDrain(t *testing.T) {
	const shutdownTimeout = 500 * time.Millisecond
	completion := []byte(`{"type":"response.completed","response":{"id":"resp-pending-at-forced-drain","model":"reported-pending-at-forced-drain","status":"completed","usage":{"input_tokens":1,"output_tokens":2}}}`)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept upstream WebSocket: %v", err)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		if _, _, err := conn.Read(context.Background()); err != nil {
			return
		}
		_ = conn.Write(context.Background(), websocket.MessageText, completion)
	}))
	t.Cleanup(upstream.Close)

	held := newHeldServerMessageShim()
	t.Cleanup(held.Release)
	logState := &blockingForcedDrainWarnState{entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(logState.Release)
	base := slog.New(blockingForcedDrainWarnHandler{
		inner: slog.NewTextHandler(io.Discard, nil),
		state: logState,
	})
	harness := startUsageMeterServeHarness(t, upstream.URL, base, func(cfg *config.ServeConfig) {
		cfg.ShutdownTimeout = shutdownTimeout
		seedLargeUsageReport(t, cfg.UsageDBPath)
	}, withHeldServerMessageShim(held), usageBackpressureListener(t))
	slowReport := startSlowUsageResponse(t, harness, "report-during-forced-ws-drain")

	// Hold SQLite's write lock from before the observation until inside the fresh
	// finalization budget, so no flush can persist the completion any earlier.
	locker, err := sql.Open("sqlite", harness.cfg.UsageDBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer locker.Close()
	locker.SetMaxOpenConns(1)
	if _, err := locker.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	locked := true
	unlock := func() {
		if locked {
			locked = false
			if _, err := locker.Exec("ROLLBACK"); err != nil {
				t.Errorf("release usage database lock: %v", err)
			}
		}
	}
	defer unlock()

	conn := dialUsageMeterWebSocket(t, harness.baseURL, "websocket-forced-drain")
	t.Cleanup(func() { _ = conn.CloseNow() })
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"response.create"}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-held.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("outer Shim did not hold the Message after usage observation")
	}

	results := make(chan serveResult, 1)
	stopStarted := time.Now()
	go func() { results <- harness.stop() }()
	select {
	case <-logState.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("forced drain did not reach the synchronous forced-drain warning")
	}
	if drained := time.Since(stopStarted); drained < shutdownTimeout || drained > shutdownTimeout+time.Second {
		t.Errorf("forced drain took %s, want one %s shutdown interval", drained, shutdownTimeout)
	}
	assertTruncatedUsageResponseClosed(t, slowReport)

	// Hold the warning past ShutdownTimeout, so any finalization budget derived
	// before it has expired. The known observation is still pending meanwhile.
	time.Sleep(shutdownTimeout + shutdownTimeout/5)
	reader, err := sql.Open("sqlite", harness.cfg.UsageDBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	if rows := queryUsageCount(t, reader, "openai_turn", "response_id = 'resp-pending-at-forced-drain'"); rows != 0 {
		t.Fatalf("observation persisted %d rows before finalization, want it pending", rows)
	}

	logState.Release()
	finalizeStarted := time.Now()
	// Release the contention inside the fresh budget that starts after the warning.
	time.Sleep(shutdownTimeout / 4)
	unlock()
	var result serveResult
	select {
	case result = <-results:
	case <-time.After(5 * time.Second):
		t.Fatal("serve lifecycle did not finalize after the forced-drain warning")
	}
	finalized := time.Since(finalizeStarted)
	if result.Outcome != serveForcedDrain || !errors.Is(result.Err, server.ErrForcedDrain) || !errors.Is(result.Err, context.DeadlineExceeded) {
		t.Fatalf("serve lifecycle = %v (%v), want a forced drain wrapping deadline exceeded", result.Outcome, result.Err)
	}
	if want := (sqlitestore.Report{DriverCleanupCompleted: true}); result.Report != want {
		t.Fatalf("finalization report = %+v, want the pending observation persisted and cleanup completed (%+v)", result.Report, want)
	}
	if finalized < shutdownTimeout/4 {
		t.Errorf("finalization returned after %s, before the contention was released inside its budget", finalized)
	}
	if rows := queryUsageCount(t, reader, "openai_turn", "response_id = 'resp-pending-at-forced-drain'"); rows != 1 {
		t.Errorf("pending observation persisted %d rows, want 1", rows)
	}
	held.Release()
}

type blockingForcedDrainWarnState struct {
	entered     chan struct{}
	release     chan struct{}
	enteredOnce sync.Once
	releaseOnce sync.Once
}

func (s *blockingForcedDrainWarnState) Release() {
	s.releaseOnce.Do(func() { close(s.release) })
}

// blockingForcedDrainWarnHandler blocks on the forced-drain warning, which it
// identifies structurally: Warn level, the cmd/copilotd component attached by
// logging.ForComponent, and an error attribute matching server.ErrForcedDrain.
type blockingForcedDrainWarnHandler struct {
	inner     slog.Handler
	state     *blockingForcedDrainWarnState
	component string
}

func (h blockingForcedDrainWarnHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h blockingForcedDrainWarnHandler) Handle(ctx context.Context, record slog.Record) error {
	if h.isForcedDrainWarning(record) {
		h.state.enteredOnce.Do(func() { close(h.state.entered) })
		<-h.state.release
	}
	return h.inner.Handle(ctx, record)
}

func (h blockingForcedDrainWarnHandler) isForcedDrainWarning(record slog.Record) bool {
	if record.Level != slog.LevelWarn || h.component != "cmd/copilotd" {
		return false
	}
	forced := false
	record.Attrs(func(attr slog.Attr) bool {
		if attr.Key == logging.ErrorKey {
			err, ok := attr.Value.Any().(error)
			forced = ok && errors.Is(err, server.ErrForcedDrain)
			return false
		}
		return true
	})
	return forced
}

func (h blockingForcedDrainWarnHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	component := h.component
	for _, attr := range attrs {
		if attr.Key == logging.ComponentKey {
			component = attr.Value.String()
		}
	}
	return blockingForcedDrainWarnHandler{inner: h.inner.WithAttrs(attrs), state: h.state, component: component}
}

func (h blockingForcedDrainWarnHandler) WithGroup(name string) slog.Handler {
	return blockingForcedDrainWarnHandler{inner: h.inner.WithGroup(name), state: h.state, component: h.component}
}

// usageMeterHold holds the server Message carrying marker before the real usage
// meter observes it; observed closes once that observation has returned.
type usageMeterHold struct {
	marker       string
	entered      chan struct{}
	release      chan struct{}
	observed     chan struct{}
	enteredOnce  sync.Once
	releaseOnce  sync.Once
	observedOnce sync.Once
}

func newUsageMeterHold(marker string) *usageMeterHold {
	return &usageMeterHold{marker: marker, entered: make(chan struct{}), release: make(chan struct{}), observed: make(chan struct{})}
}

func (h *usageMeterHold) Release() { h.releaseOnce.Do(func() { close(h.release) }) }

// Two completion probes bracket the real meter in reverse (server) order.
// Neither probe needs access to the meter factory or raw Message.
func holdBeforeUsageMeter(hold *usageMeterHold) func(shim.Registry) shim.Registry {
	probe := func(name string, onMatch func()) shim.Registration {
		return shim.Registration{Name: name, Enabled: true, ResponsesWS: func(context.Context) responses.WSHooks {
			return responses.WSHooks{ObserveCompletion: func(c responses.Completion) {
				if c.ResponseID == hold.marker {
					onMatch()
				}
			}}
		}}
	}
	return func(registry shim.Registry) shim.Registry {
		before := probe("before-meter", func() {
			hold.enteredOnce.Do(func() { close(hold.entered) })
			<-hold.release
		})
		after := probe("after-meter", func() { hold.observedOnce.Do(func() { close(hold.observed) }) })
		return append(append(shim.Registry{after}, registry...), before)
	}
}

func TestServeLifecycleStopsUsageAdmissionBeforeWarningForcedDrain(t *testing.T) {
	observed := []byte(`{"type":"response.completed","response":{"id":"resp-before-forced-drain-log","model":"reported-before-forced-drain-log","status":"completed","usage":{"input_tokens":1,"output_tokens":2}}}`)
	late := []byte(`{"type":"response.completed","response":{"id":"must-be-late-after-cutoff","model":"reported-too-late","status":"completed","usage":{"input_tokens":3,"output_tokens":5}}}`)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept upstream WebSocket: %v", err)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		if _, _, err := conn.Read(context.Background()); err != nil {
			return
		}
		for _, message := range [][]byte{observed, late} {
			if err := conn.Write(context.Background(), websocket.MessageText, message); err != nil {
				return
			}
		}
		_, _, _ = conn.Read(context.Background())
	}))
	t.Cleanup(upstream.Close)

	hold := newUsageMeterHold("must-be-late-after-cutoff")
	t.Cleanup(hold.Release)
	logState := &blockingForcedDrainWarnState{entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(logState.Release)
	base := slog.New(blockingForcedDrainWarnHandler{
		inner: slog.NewTextHandler(io.Discard, nil),
		state: logState,
	})
	harness := startUsageMeterServeHarness(t, upstream.URL, base, func(cfg *config.ServeConfig) {
		// This test proves admission and warning order, not the minimum native
		// SQLite cleanup latency. Keep forced drain short while leaving its fresh
		// finalization budget viable under full-race load and on Windows/arm64.
		cfg.ShutdownTimeout = time.Second
		seedLargeUsageReport(t, cfg.UsageDBPath)
	}, holdBeforeUsageMeter(hold), usageBackpressureListener(t))
	slowReport := startSlowUsageResponse(t, harness, "report-before-forced-drain-log")
	conn := dialUsageMeterWebSocket(t, harness.baseURL, "forced-drain-error-log-order")
	t.Cleanup(func() { _ = conn.CloseNow() })
	wsCtx, wsCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer wsCancel()
	if err := conn.Write(wsCtx, websocket.MessageText, []byte(`{"type":"response.create"}`)); err != nil {
		t.Fatal(err)
	}
	if _, data, err := conn.Read(wsCtx); err != nil || !bytes.Equal(data, observed) {
		t.Fatalf("first completion = %q (%v), want the observed completion delivered", data, err)
	}
	select {
	case <-hold.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the late completion was not held before the usage meter")
	}

	results := make(chan serveResult, 1)
	go func() { results <- harness.stop() }()
	select {
	case <-logState.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("forced drain did not reach the synchronous forced-drain warning")
	}

	assertTruncatedUsageResponseClosed(t, slowReport)

	// Model a producer that was already in flight when the forced drain returned:
	// only now does the real configured meter observe the held completion. The
	// production lifecycle, not the test, must already have cut off admission
	// before entering the synchronous forced-drain warning.
	hold.Release()
	select {
	case <-hold.observed:
	case <-time.After(2 * time.Second):
		t.Fatal("the usage meter did not observe the released completion")
	}
	logState.Release()
	var result serveResult
	select {
	case result = <-results:
	case <-time.After(5 * time.Second):
		t.Fatal("serve lifecycle did not return after the forced-drain warning")
	}
	if result.Outcome != serveForcedDrain || !errors.Is(result.Err, server.ErrForcedDrain) || !errors.Is(result.Err, context.DeadlineExceeded) {
		t.Fatalf("serve lifecycle = %v (%v), want a forced drain wrapping deadline exceeded", result.Outcome, result.Err)
	}

	wantReport := sqlitestore.Report{LateAfterCutoffDrops: 1, DriverCleanupCompleted: true}
	if result.Report != wantReport {
		t.Fatalf("usage shutdown report = %+v, want one producer rejected before the forced-drain warning and otherwise clean %+v", result.Report, wantReport)
	}
	db, err := sql.Open("sqlite", harness.cfg.UsageDBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var observedRows, lateRows int
	if err := db.QueryRow(`SELECT
		count(*) FILTER (WHERE response_id = 'resp-before-forced-drain-log'),
		count(*) FILTER (WHERE response_id = 'must-be-late-after-cutoff')
		FROM openai_turn`).Scan(&observedRows, &lateRows); err != nil {
		t.Fatal(err)
	}
	if observedRows != 1 {
		t.Errorf("completion observed before forced drain persisted %d rows, want one", observedRows)
	}
	if lateRows != 0 {
		t.Errorf("late producer persisted %d rows while the forced-drain warning was blocked, want none", lateRows)
	}
}

func TestServeLifecycleDeliversCleanOpenAINoncompletionTerminalsWithoutUsageRows(t *testing.T) {
	terminals := []string{
		"event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"failed\",\"model\":\"reported\",\"status\":\"failed\",\"usage\":{\"input_tokens\":1,\"output_tokens\":2}}}\n\n",
		"event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"incomplete\",\"model\":\"reported\",\"status\":\"incomplete\",\"usage\":{\"input_tokens\":3,\"output_tokens\":4}}}\n\n",
		"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"upstream terminal\"}}\n\n",
	}
	var responseIndex atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		index := int(responseIndex.Add(1) - 1)
		if index >= len(terminals) {
			http.Error(w, "unexpected request", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, terminals[index])
	}))
	t.Cleanup(upstream.Close)
	var logs bytes.Buffer
	base := newPhase4Logger(t, &logs)
	harness := startUsageMeterServeHarness(t, upstream.URL, base, nil, nil)

	for i, want := range terminals {
		req, err := http.NewRequest(http.MethodPost, harness.baseURL+"/openai/v1/responses", strings.NewReader(`{"stream":true}`))
		if err != nil {
			t.Fatalf("build request %d: %v", i, err)
		}
		req.Header.Set("Authorization", "Bearer "+testAPIKey)
		req.Header.Set("X-Request-Id", fmt.Sprintf("noncompletion-%d", i))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("forward terminal %d: %v", i, err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("read terminal %d: %v", i, err)
		}
		if string(body) != want {
			t.Errorf("terminal %d body = %q, want byte-identical %q", i, body, want)
		}
	}

	db, report := externalUsageDB(t, harness)
	assertCleanUsageReport(t, report)
	var rows int
	if err := db.QueryRow("SELECT count(*) FROM openai_turn").Scan(&rows); err != nil {
		t.Fatalf("query OpenAI usage row count: %v", err)
	}
	if rows != 0 {
		t.Errorf("OpenAI usage rows = %d, want none for clean noncompletion terminals", rows)
	}
	logText := logs.String()
	for i := range terminals {
		requestID := fmt.Sprintf("noncompletion-%d", i)
		accessLines := phase4LogLinesContaining(logText, "msg=access", "request_id="+requestID, "outcome=clean")
		if len(accessLines) != 1 {
			t.Errorf("clean terminal access records for %q = %d, want one:\n%s", requestID, len(accessLines), logText)
		}
	}
	if accessLines := phase4LogLinesContaining(logText, "msg=access"); len(accessLines) != len(terminals) {
		t.Errorf("total terminal access records = %d, want %d:\n%s", len(accessLines), len(terminals), logText)
	}
}

func TestServeLifecycleDisconnectBeforeOpenAICompletionProducesNoUsageRow(t *testing.T) {
	const firstFrame = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n"
	upstreamCanceled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, firstFrame)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	t.Cleanup(upstream.Close)
	var logs bytes.Buffer
	base := newPhase4Logger(t, &logs)
	harness := startUsageMeterServeHarness(t, upstream.URL, base, nil, nil)

	req, err := http.NewRequest(http.MethodPost, harness.baseURL+"/openai/v1/responses", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req.Header.Set("X-Request-Id", "disconnect-before-completion")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("forward response: %v", err)
	}
	got := make([]byte, len(firstFrame))
	if _, err := io.ReadFull(resp.Body, got); err != nil {
		t.Fatalf("read first frame: %v", err)
	}
	if string(got) != firstFrame {
		t.Fatalf("first frame = %q, want %q", got, firstFrame)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("disconnect downstream: %v", err)
	}
	select {
	case <-upstreamCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("downstream disconnect did not cancel the upstream stream")
	}

	db, report := externalUsageDB(t, harness)
	assertCleanUsageReport(t, report)
	var rows int
	if err := db.QueryRow("SELECT count(*) FROM openai_turn").Scan(&rows); err != nil {
		t.Fatalf("query OpenAI usage row count: %v", err)
	}
	if rows != 0 {
		t.Errorf("OpenAI usage rows = %d, want none before completion was observed", rows)
	}
	logText := logs.String()
	accessLines := phase4LogLinesContaining(logText, "msg=access", "request_id=disconnect-before-completion", "outcome=client_cancel")
	if len(accessLines) != 1 {
		t.Errorf("disconnect terminal access records = %d, want one:\n%s", len(accessLines), logText)
	}
}

func TestServeLifecycleRetainsOpenAIUsageObservedBeforeOuterShimPanic(t *testing.T) {
	const completion = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-before-panic\",\"model\":\"reported-before-panic\",\"status\":\"completed\",\"usage\":{\"input_tokens\":5,\"output_tokens\":8}}}\n\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, completion)
	}))
	t.Cleanup(upstream.Close)
	var logs bytes.Buffer
	base := newPhase4Logger(t, &logs)
	probe := shimtest.HTTP("outer-panic-after-usage", func(context.Context) any {
		return panicOnOpenAICompletion{}
	}, endpoint.OpenAIResponsesHTTP())
	harness := startUsageMeterServeHarness(t, upstream.URL, base, nil, withOuterShim(probe))

	req, err := http.NewRequest(http.MethodPost, harness.baseURL+"/openai/v1/responses", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req.Header.Set("X-Request-Id", "completion-before-outer-panic")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("forward response: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if bytes.Equal(body, []byte(completion)) || bytes.Contains(body, []byte("resp-before-panic")) || !bytes.Contains(body, []byte("shim failed")) {
		t.Errorf("post-panic body = %q, want only the existing native shim-failure terminal", body)
	}

	db, report := externalUsageDB(t, harness)
	assertCleanUsageReport(t, report)
	var requestID, responseID, model, transport string
	var inputTokens, outputTokens int64
	if err := db.QueryRow(`SELECT request_id, response_id, model, transport, input_tokens, output_tokens FROM openai_turn`).Scan(
		&requestID, &responseID, &model, &transport, &inputTokens, &outputTokens,
	); err != nil {
		t.Fatalf("query retained OpenAI usage: %v", err)
	}
	if requestID != "completion-before-outer-panic" || responseID != "resp-before-panic" || model != "reported-before-panic" ||
		transport != "sse" || inputTokens != 5 || outputTokens != 8 {
		t.Errorf("retained row = request:%q response:%q model:%q transport:%q input:%d output:%d",
			requestID, responseID, model, transport, inputTokens, outputTokens)
	}
	logText := logs.String()
	accessLines := phase4LogLinesContaining(logText, "msg=access", "request_id=completion-before-outer-panic", "outcome=shim_error")
	if len(accessLines) != 1 {
		t.Errorf("outer-panic terminal access records = %d, want one:\n%s", len(accessLines), logText)
	}
}

func TestServeLifecycleOpenAISSEStaysResponsiveWhileSQLiteLockFillsQueue(t *testing.T) {
	const (
		submissions = 1153
		completion  = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-duplicate-under-lock\",\"model\":\"reported-under-lock\",\"status\":\"completed\",\"usage\":{\"input_tokens\":1,\"output_tokens\":2}}}\n\n"
	)
	stream := strings.Repeat(completion, submissions)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
	}))
	t.Cleanup(upstream.Close)
	var logs bytes.Buffer
	base := newPhase4Logger(t, &logs)
	harness := startUsageMeterServeHarness(t, upstream.URL, base, nil, nil)
	locker, err := sql.Open("sqlite", harness.cfg.UsageDBPath)
	if err != nil {
		t.Fatalf("open external SQLite locker: %v", err)
	}
	defer locker.Close()
	locker.SetMaxOpenConns(1)
	if _, err := locker.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("lock usage database: %v", err)
	}
	locked := true
	t.Cleanup(func() {
		if locked {
			_, _ = locker.Exec("ROLLBACK")
		}
	})

	req, err := http.NewRequest(http.MethodPost, harness.baseURL+"/openai/v1/responses", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req.Header.Set("X-Request-Id", "sse-while-store-locked")
	client := &http.Client{Timeout: 3 * time.Second}
	started := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("forward SSE while SQLite writer waits: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("read SSE while SQLite writer waits: %v", err)
	}
	if !bytes.Equal(body, []byte(stream)) {
		t.Fatalf("locked-store SSE bytes changed: got %d bytes, want %d", len(body), len(stream))
	}
	if elapsed >= 2*time.Second {
		t.Errorf("SSE hook took %s while SQLite writer was locked, want prompt nonblocking response", elapsed)
	}

	if _, err := locker.Exec("ROLLBACK"); err != nil {
		t.Fatalf("release usage database lock: %v", err)
	}
	locked = false
	db, report := externalUsageDB(t, harness)
	if report.QueueFullDrops == 0 {
		t.Fatalf("locked writer queue_full_drops = 0, want bounded queue pressure from %d submissions", submissions)
	}
	if report.RuntimeWriteLosses != 0 || report.LateAfterCutoffDrops != 0 || report.FinalFlushLosses != 0 || !report.DriverCleanupCompleted {
		t.Fatalf("locked-store shutdown report = %+v", report)
	}

	var rows, distinctOrdinals int
	if err := db.QueryRow("SELECT count(*), count(DISTINCT turn_index) FROM openai_turn").Scan(&rows, &distinctOrdinals); err != nil {
		t.Fatalf("query locked-store OpenAI usage: %v", err)
	}
	if rows+int(report.QueueFullDrops) != submissions {
		t.Errorf("persisted rows %d + queue drops %d = %d, want all %d submission attempts accounted", rows, report.QueueFullDrops, rows+int(report.QueueFullDrops), submissions)
	}
	if distinctOrdinals != rows {
		t.Errorf("distinct persisted ordinals = %d, want one per %d duplicate observations", distinctOrdinals, rows)
	}
	logText := logs.String()
	accessLines := phase4LogLinesContaining(logText, "msg=access", "request_id=sse-while-store-locked", "outcome=clean")
	if len(accessLines) != 1 {
		t.Errorf("locked-store terminal access records = %d, want one:\n%s", len(accessLines), logText)
	}
	if !strings.Contains(logText, "msg=\"usage store finalized\"") || !strings.Contains(logText, "queue_full_drops=") || !strings.Contains(logText, "driver_cleanup_completed=true") {
		t.Errorf("locked-store final loss report missing:\n%s", logText)
	}
}

func TestServeLifecycleAnthropicMalformedErrorAndPrematureStreamsProduceNoUsageRows(t *testing.T) {
	const start = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg-noncompletion\",\"model\":\"reported\",\"usage\":{\"input_tokens\":3,\"output_tokens\":0}}}\n\n"
	responses := []string{
		start + "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":\"bad\"}}\n\n" +
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		start + "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"upstream terminal\"}}\n\n",
		start + "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":5}}\n\n",
	}
	var responseIndex atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		index := int(responseIndex.Add(1) - 1)
		if index >= len(responses) {
			http.Error(w, "unexpected request", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, responses[index])
	}))
	t.Cleanup(upstream.Close)
	var logs bytes.Buffer
	base := newPhase4Logger(t, &logs)
	harness := startUsageMeterServeHarness(t, upstream.URL, base, nil, nil)
	for index, upstreamBody := range responses {
		req, err := http.NewRequest(http.MethodPost, harness.baseURL+"/anthropic/v1/messages", strings.NewReader(`{"stream":true}`))
		if err != nil {
			t.Fatal(err)
		}
		requestID := fmt.Sprintf("anthropic-noncompletion-%d", index)
		req.Header.Set("Authorization", "Bearer "+testAPIKey)
		req.Header.Set("X-Request-Id", requestID)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("forward stream %d: %v", index, err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("read stream %d: %v", index, err)
		}
		if index < 2 && !bytes.Equal(body, []byte(upstreamBody)) {
			t.Errorf("terminal stream %d changed: got %q want %q", index, body, upstreamBody)
		}
		if index == 2 && (!bytes.HasPrefix(body, []byte(upstreamBody)) ||
			!bytes.Contains(body[len(upstreamBody):], []byte("event: error")) ||
			!bytes.Contains(body[len(upstreamBody):], []byte("copilotd:"))) {
			t.Errorf("premature stream body = %q, want upstream prefix plus synthesized Anthropic error", body)
		}
	}
	db, report := externalUsageDB(t, harness)
	assertCleanUsageReport(t, report)
	var rows int
	if err := db.QueryRow("SELECT count(*) FROM anthropic_turn").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("Anthropic usage rows = %d, want none for malformed, error, or premature streams", rows)
	}
	logText := logs.String()
	for index := range responses {
		requestID := fmt.Sprintf("anthropic-noncompletion-%d", index)
		if lines := phase4LogLinesContaining(logText, "msg=access", "request_id="+requestID); len(lines) != 1 {
			t.Errorf("terminal access records for %q = %d, want one after handler return:\n%s", requestID, len(lines), logText)
		}
	}
	if lines := phase4LogLinesContaining(logText, "msg=access"); len(lines) != len(responses) {
		t.Errorf("total terminal access records = %d, want %d:\n%s", len(lines), len(responses), logText)
	}
}

func TestServeLifecycleDisconnectBeforeAnthropicStopProducesNoUsageRow(t *testing.T) {
	t.Run("while serving", func(t *testing.T) { checkInterruptedAnthropicStream(t, false) })
	t.Run("during shutdown", func(t *testing.T) { checkInterruptedAnthropicStream(t, true) })
}

func checkInterruptedAnthropicStream(t *testing.T, duringShutdown bool) {
	const partial = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg-interrupted\",\"model\":\"reported\",\"usage\":{\"input_tokens\":5,\"output_tokens\":0}}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"partial\"}}\n\n"
	upstreamCanceled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, partial)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	t.Cleanup(upstream.Close)
	logs := newUsageReportLogs()
	base := newPhase4Logger(t, logs)
	harness := startUsageMeterServeHarness(t, upstream.URL, base, nil, nil)
	req, err := http.NewRequest(http.MethodPost, harness.baseURL+"/anthropic/v1/messages", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req.Header.Set("X-Request-Id", "disconnect-before-anthropic-stop")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("forward response: %v", err)
	}
	defer resp.Body.Close()
	got := make([]byte, len(partial))
	if _, err := io.ReadFull(resp.Body, got); err != nil {
		t.Fatalf("read partial stream: %v", err)
	}
	if !bytes.Equal(got, []byte(partial)) {
		t.Fatalf("partial stream = %q, want %q", got, partial)
	}
	if duringShutdown {
		// The observer has both required counts, but no message_stop.
		harness.run.cancel()
		logs.await(t, `msg="shutting down"`)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("disconnect downstream: %v", err)
	}
	select {
	case <-upstreamCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("downstream disconnect did not cancel the upstream Anthropic stream")
	}
	db, report := externalUsageDB(t, harness)
	assertCleanUsageReport(t, report)
	var rows int
	if err := db.QueryRow("SELECT count(*) FROM anthropic_turn").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("Anthropic usage rows = %d, want none before message_stop observation", rows)
	}
	logText := logs.String()
	accessLines := phase4LogLinesContaining(logText, "msg=access", "request_id=disconnect-before-anthropic-stop", "outcome=client_cancel")
	if len(accessLines) != 1 {
		t.Errorf("disconnect terminal access records = %d, want one after handler return:\n%s", len(accessLines), logText)
	}
}

func TestServeLifecycleRetainsAnthropicSSEUsageObservedBeforeOuterShimPanic(t *testing.T) {
	const stream = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg-before-panic\",\"model\":\"reported-before-panic\",\"usage\":{\"input_tokens\":5,\"output_tokens\":0}}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":8}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
	}))
	t.Cleanup(upstream.Close)
	var logs bytes.Buffer
	base := newPhase4Logger(t, &logs)
	probe := shimtest.HTTP("outer-panic-after-anthropic-usage", func(context.Context) any {
		return panicOnAnthropicStop{}
	}, endpoint.AnthropicMessages())
	harness := startUsageMeterServeHarness(t, upstream.URL, base, nil, withOuterShim(probe))
	req, err := http.NewRequest(http.MethodPost, harness.baseURL+"/anthropic/v1/messages", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req.Header.Set("X-Request-Id", "anthropic-completion-before-outer-panic")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("forward response: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if bytes.Contains(body, []byte("event: message_stop")) || !bytes.Contains(body, []byte("shim failed")) {
		t.Errorf("post-panic body = %q, want pre-stop frames followed by existing shim-failure terminal", body)
	}
	db, report := externalUsageDB(t, harness)
	assertCleanUsageReport(t, report)
	var requestID, messageID, model, transport string
	var inputTokens, outputTokens int64
	if err := db.QueryRow(`SELECT request_id, message_id, model, transport, input_tokens, output_tokens FROM anthropic_turn`).Scan(
		&requestID, &messageID, &model, &transport, &inputTokens, &outputTokens,
	); err != nil {
		t.Fatalf("query retained Anthropic usage: %v", err)
	}
	if requestID != "anthropic-completion-before-outer-panic" || messageID != "msg-before-panic" ||
		model != "reported-before-panic" || transport != "sse" || inputTokens != 5 || outputTokens != 8 {
		t.Errorf("retained row = request:%q message:%q model:%q transport:%q input:%d output:%d",
			requestID, messageID, model, transport, inputTokens, outputTokens)
	}
	logText := logs.String()
	accessLines := phase4LogLinesContaining(logText, "msg=access", "request_id=anthropic-completion-before-outer-panic", "outcome=shim_error")
	if len(accessLines) != 1 {
		t.Errorf("outer-panic terminal access records = %d, want one after handler return:\n%s", len(accessLines), logText)
	}
}

func TestServeLifecycleAnthropicSSEStaysResponsiveThroughFullFailingStoreAndRecovers(t *testing.T) {
	const (
		submissions = 1153
		workers     = 32
		completion  = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg-duplicate-under-lock\",\"model\":\"reported-under-lock\",\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n" +
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":2}}\n\n" +
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
		recovery = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg-after-lock\",\"model\":\"reported-after-lock\",\"usage\":{\"input_tokens\":3,\"output_tokens\":0}}}\n\n" +
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":5}}\n\n" +
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	)
	var responseIndex atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if responseIndex.Add(1) <= submissions {
			_, _ = io.WriteString(w, completion)
			return
		}
		_, _ = io.WriteString(w, recovery)
	}))
	t.Cleanup(upstream.Close)

	sink := holdUsageRuntimeFailure(t)
	defer sink.hold.Release()
	base := slog.New(capturingHandler{sink: sink})
	harness := startUsageMeterServeHarness(t, upstream.URL, base, nil, nil)
	locker, err := sql.Open("sqlite", harness.cfg.UsageDBPath)
	if err != nil {
		t.Fatalf("open external SQLite locker: %v", err)
	}
	defer locker.Close()
	locker.SetMaxOpenConns(1)
	if _, err := locker.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("lock usage database: %v", err)
	}
	locked := true
	defer func() {
		if locked {
			_, _ = locker.Exec("ROLLBACK")
		}
	}()

	client := &http.Client{Transport: &http.Transport{MaxIdleConns: workers, MaxIdleConnsPerHost: workers}}
	t.Cleanup(client.CloseIdleConnections)
	jobs := make(chan int)
	errs := make(chan error, submissions)
	var group sync.WaitGroup
	for range workers {
		group.Add(1)
		go func() {
			defer group.Done()
			for index := range jobs {
				requestCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, harness.baseURL+"/anthropic/v1/messages", strings.NewReader(`{"stream":true}`))
				if err == nil {
					req.Header.Set("Authorization", "Bearer "+testAPIKey)
					req.Header.Set("X-Request-Id", fmt.Sprintf("anthropic-sse-lock-%d", index))
					var resp *http.Response
					resp, err = client.Do(req)
					if err == nil {
						var body []byte
						body, err = io.ReadAll(resp.Body)
						_ = resp.Body.Close()
						if err == nil && !bytes.Equal(body, []byte(completion)) {
							err = fmt.Errorf("request %d body changed: got %q want %q", index, body, completion)
						}
					}
				}
				cancel()
				if err != nil {
					errs <- fmt.Errorf("request %d: %w", index, err)
				}
			}
		}()
	}
	started := time.Now()
	for index := range submissions {
		jobs <- index
	}
	close(jobs)
	group.Wait()
	close(errs)
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(started)
	if elapsed >= 4*time.Second {
		t.Fatalf("%d Anthropic SSE requests took %s while SQLite writer was blocked", submissions, elapsed)
	}

	// The initial wave is quiescent. Observe failure and subsequent writer
	// recovery before submitting the one remaining observation.
	recoverUsageAfterContention(t, sink, locker)
	locked = false

	req, err := http.NewRequest(http.MethodPost, harness.baseURL+"/anthropic/v1/messages", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req.Header.Set("X-Request-Id", "anthropic-sse-after-store-recovery")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("forward recovery request: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || !bytes.Equal(body, []byte(recovery)) {
		t.Fatalf("recovery SSE = %q err:%v, want exact %q", body, err, recovery)
	}

	report := harness.stopClean(t)
	if report.QueueFullDrops == 0 || report.RuntimeWriteLosses == 0 || report.LateAfterCutoffDrops != 0 ||
		report.FinalFlushLosses != 0 || !report.DriverCleanupCompleted {
		t.Fatalf("locked/failing-store shutdown report = %+v", report)
	}
	db, err := sql.Open("sqlite", harness.cfg.UsageDBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var rows, nonzeroOrdinals, recoveryRows int
	if err := db.QueryRow(`SELECT count(*), count(*) FILTER (WHERE turn_index != 0),
		count(*) FILTER (WHERE message_id = 'msg-after-lock') FROM anthropic_turn WHERE transport = 'sse'`).Scan(
		&rows, &nonzeroOrdinals, &recoveryRows,
	); err != nil {
		t.Fatalf("query locked-store Anthropic SSE usage: %v", err)
	}
	attempts := submissions + 1
	if rows+int(report.QueueFullDrops)+int(report.RuntimeWriteLosses) != attempts {
		t.Errorf("persisted %d + queue drops %d + runtime losses %d = %d, want %d submission attempts",
			rows, report.QueueFullDrops, report.RuntimeWriteLosses,
			rows+int(report.QueueFullDrops)+int(report.RuntimeWriteLosses), attempts)
	}
	if nonzeroOrdinals != 0 || recoveryRows != 1 {
		t.Errorf("per-request ordinals/recovery = nonzero:%d recovery:%d", nonzeroOrdinals, recoveryRows)
	}
}

func TestServeLifecycleMetersAnthropicSSECompletionWithoutChangingFrames(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("..", "..", "internal", "shim", "testdata", "usage", "anthropic-messages-sse-cumulative.synthetic.sse"))
	if err != nil {
		t.Fatalf("read generated SSE fixture: %v", err)
	}
	if suffix := bytes.Index(fixture, []byte("\n\n: end of synthetic contract stream")); suffix >= 0 {
		fixture = fixture[:suffix+2]
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(fixture)
	}))
	t.Cleanup(upstream.Close)

	base := discardLogger(t)
	harness := startUsageMeterServeHarness(t, upstream.URL, base, nil, nil)
	req, err := http.NewRequest(http.MethodPost, harness.baseURL+"/anthropic/v1/messages", strings.NewReader(`{"model":"requested-model","stream":true}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req.Header.Set("X-Request-Id", "anthropic-sse-tracer-request")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("forward Anthropic SSE response: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read Anthropic SSE response: %v", err)
	}
	if !bytes.Equal(body, fixture) {
		t.Fatalf("forwarded Anthropic SSE frames changed:\n got: %q\nwant: %q", body, fixture)
	}

	db, report := externalUsageDB(t, harness)
	assertCleanUsageReport(t, report)
	var (
		atMS, inputTokens, outputTokens                              int64
		cacheCreation, cacheRead, ephemeral5m, ephemeral1h, thinking int64
		requestID, messageID, model, transport                       string
		turnIndex                                                    int
	)
	err = db.QueryRow(`SELECT at_ms, request_id, message_id, turn_index, model, transport,
		input_tokens, output_tokens, cache_creation_input_tokens, cache_read_input_tokens,
		ephemeral_5m_input_tokens, ephemeral_1h_input_tokens, thinking_tokens
		FROM anthropic_turn`).Scan(
		&atMS, &requestID, &messageID, &turnIndex, &model, &transport,
		&inputTokens, &outputTokens, &cacheCreation, &cacheRead, &ephemeral5m, &ephemeral1h, &thinking,
	)
	if err != nil {
		t.Fatalf("query Anthropic SSE usage: %v", err)
	}
	if atMS <= 0 || requestID != "anthropic-sse-tracer-request" ||
		messageID != "msg_redacted_synthetic_cumulative" || turnIndex != 0 ||
		model != "claude-synthetic" || transport != "sse" || inputTokens != 12 || outputTokens != 9 ||
		cacheCreation != 2000 || cacheRead != 6000 || ephemeral5m != 750 || ephemeral1h != 1250 || thinking != 4 {
		t.Errorf("persisted Anthropic SSE row = at_ms:%d request:%q message:%q turn:%d model:%q transport:%q usage:[%d %d %d %d %d %d %d]",
			atMS, requestID, messageID, turnIndex, model, transport, inputTokens, outputTokens,
			cacheCreation, cacheRead, ephemeral5m, ephemeral1h, thinking)
	}
}

func TestServeLifecycleAnthropicSSEKeepsOnlyTurnsBeforeInvalidation(t *testing.T) {
	// Synthetic lifecycle: late counts, a malformed update on the next
	// candidate, then a complete candidate that must stay disqualified.
	const transcript = `event: message_start
data: {"type":"message_start","message":{"id":"accepted","model":"reported"}}

event: content_block_delta
data: not JSON

event: message_delta
data: {"type":"message_delta","usage":{"input_tokens":8,"output_tokens":9,"cache_read_input_tokens":4}}

event: message_delta
data: {"type":"message_delta","usage":{"input_tokens":null,"output_tokens":3,"cache_read_input_tokens":0}}

event: message_stop
data: {"type":"message_stop"}

event: message_start
data: {"type":"message_start","message":{"id":"invalid","model":"other","usage":{"input_tokens":1,"output_tokens":2}}}

event: message_delta
data: {"type":"message_delta","usage":{"output_tokens":-1}}

event: message_stop
data: {"type":"message_stop"}

event: message_start
data: {"type":"message_start","message":{"id":"suppressed","model":"other","usage":{"input_tokens":5,"output_tokens":6}}}

event: message_stop
data: {"type":"message_stop"}

`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, transcript)
	}))
	t.Cleanup(upstream.Close)
	harness := startUsageMeterServeHarness(t, upstream.URL, discardLogger(t), nil, nil)
	resp, body := doUsagePOST(t, t.Context(), harness.baseURL, "/anthropic/v1/messages", "invalidation", `{"model":"requested","stream":true}`)
	if resp.StatusCode != http.StatusOK || string(body) != transcript {
		t.Fatalf("Messages SSE = %d %q, want unchanged transcript", resp.StatusCode, body)
	}

	db, report := externalUsageDB(t, harness)
	assertCleanUsageReport(t, report)
	if got := queryUsageCount(t, db, "anthropic_turn", ""); got != 1 {
		t.Fatalf("persisted %d Turns, want only the completion before invalidation", got)
	}
	if queryUsageCount(t, db, "anthropic_turn", `request_id = 'invalidation' AND message_id = 'accepted' AND turn_index = 0
		AND transport = 'sse' AND requested_model = 'requested' AND model = 'reported'
		AND input_tokens = 8 AND output_tokens = 3 AND cache_read_input_tokens = 0
		AND cache_creation_input_tokens IS NULL AND ephemeral_5m_input_tokens IS NULL
		AND ephemeral_1h_input_tokens IS NULL AND thinking_tokens IS NULL`) != 1 {
		t.Error("persisted Turn did not retain the accepted candidate's last numeric reports")
	}
}

func TestServeLifecycleMetersBufferedAnthropicMessageWithoutChangingPayload(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("..", "..", "internal", "shim", "testdata", "usage", "anthropic-messages-buffered.synthetic.json"))
	if err != nil {
		t.Fatalf("read generated response fixture: %v", err)
	}
	responses := [][]byte{
		fixture,
		[]byte(`{"id":"msg_redacted_synthetic_buffered","type":"message","model":"claude-null","stop_reason":"max_tokens","usage":{"input_tokens":0,"output_tokens":0,"cache_creation_input_tokens":null,"cache_creation":null,"output_tokens_details":{"thinking_tokens":null}}}`),
		[]byte(`{"id":"msg_redacted_synthetic_buffered","type":"message","model":"claude-zero","stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":2,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0},"output_tokens_details":{"thinking_tokens":0}}}`),
		[]byte(`{"id":"msg-incomplete","type":"message","model":"reported","stop_reason":"","usage":{"input_tokens":1,"output_tokens":2}}`),
	}
	var responseIndex atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		index := int(responseIndex.Add(1) - 1)
		if index >= len(responses) {
			http.Error(w, "unexpected request", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(responses[index])
	}))
	t.Cleanup(upstream.Close)
	var logs bytes.Buffer
	base := newPhase4Logger(t, &logs)
	harness := startUsageMeterServeHarness(t, upstream.URL, base, nil, nil)

	for i, wantBody := range responses {
		req, err := http.NewRequest(http.MethodPost, harness.baseURL+"/anthropic/v1/messages", strings.NewReader(`{"model":"requested-model"}`))
		if err != nil {
			t.Fatalf("build request %d: %v", i, err)
		}
		req.Header.Set("Authorization", "Bearer "+testAPIKey)
		req.Header.Set("X-Request-Id", fmt.Sprintf("anthropic-meter-request-%d", i))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("forward response %d: %v", i, err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("read forwarded response %d: %v", i, err)
		}
		if string(body) != string(wantBody) {
			t.Fatalf("forwarded body %d changed:\n got: %q\nwant: %q", i, body, wantBody)
		}
	}
	db, report := externalUsageDB(t, harness)
	assertCleanUsageReport(t, report)
	logText := logs.String()
	for i := range responses {
		requestID := fmt.Sprintf("anthropic-meter-request-%d", i)
		accessLines := phase4LogLinesContaining(logText, "msg=access", "request_id="+requestID)
		if len(accessLines) != 1 {
			t.Errorf("terminal access records for %q = %d, want one:\n%s", requestID, len(accessLines), logText)
		}
	}
	if accessLines := phase4LogLinesContaining(logText, "msg=access"); len(accessLines) != len(responses) {
		t.Errorf("total terminal access records = %d, want %d:\n%s", len(accessLines), len(responses), logText)
	}

	rows, err := db.Query(`SELECT at_ms, request_id, message_id, turn_index, model, transport,
		input_tokens, output_tokens, cache_creation_input_tokens, cache_read_input_tokens,
		ephemeral_5m_input_tokens, ephemeral_1h_input_tokens, thinking_tokens
		FROM anthropic_turn ORDER BY id`)
	if err != nil {
		t.Fatalf("query buffered Anthropic usage: %v", err)
	}
	defer rows.Close()

	wantRows := []struct {
		model          string
		input, output  int64
		optionalValid  bool
		optionalValues [5]int64
	}{
		{model: "claude-synthetic", input: 12, output: 9, optionalValid: true, optionalValues: [5]int64{2000, 6000, 750, 1250, 4}},
		{model: "claude-null", input: 0, output: 0},
		{model: "claude-zero", input: 1, output: 2, optionalValid: true},
	}
	for i, want := range wantRows {
		if !rows.Next() {
			t.Fatalf("persisted Anthropic rows ended at %d, want %d", i, len(wantRows))
		}
		var (
			atMS, inputTokens, outputTokens int64
			requestID, messageID            string
			model, transport                string
			turnIndex                       int
			optionals                       [5]sql.NullInt64
		)
		if err := rows.Scan(&atMS, &requestID, &messageID, &turnIndex, &model, &transport,
			&inputTokens, &outputTokens, &optionals[0], &optionals[1], &optionals[2], &optionals[3], &optionals[4]); err != nil {
			t.Fatalf("scan buffered Anthropic row %d: %v", i, err)
		}
		if atMS <= 0 || requestID != fmt.Sprintf("anthropic-meter-request-%d", i) ||
			messageID != "msg_redacted_synthetic_buffered" || turnIndex != 0 || model != want.model ||
			transport != "buffered" || inputTokens != want.input || outputTokens != want.output {
			t.Errorf("persisted row %d envelope/core = at_ms:%d request:%q message:%q turn:%d model:%q transport:%q usage:[%d %d]",
				i, atMS, requestID, messageID, turnIndex, model, transport, inputTokens, outputTokens)
		}
		for field, got := range optionals {
			if got.Valid != want.optionalValid || got.Valid && got.Int64 != want.optionalValues[field] {
				t.Errorf("persisted row %d optional %d = %+v, want valid=%t value=%d", i, field, got, want.optionalValid, want.optionalValues[field])
			}
		}
	}
	if rows.Next() {
		t.Fatal("persisted more Anthropic rows than expected")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate buffered Anthropic rows: %v", err)
	}
}
