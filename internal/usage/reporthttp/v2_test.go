package reporthttp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/pricing"
	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/reporthttp"
	"github.com/ningw42/copilotd/internal/usage/reporttest"
)

const v2Path = "/usage/v2/report"
const v2Range = "?timezone=UTC&since=2026-09-01&until=2026-09-03"

func unifiedHandler(t *testing.T) http.Handler {
	t.Helper()
	at := time.Date(2026, 9, 1, 1, 0, 0, 0, time.UTC)
	history := reporttest.History(
		usage.Turn{At: at, Model: "m", Transport: usage.TransportSSE, Usage: usage.MessagesUsage{InputTokens: 4, OutputTokens: 1}},
		usage.Turn{At: at, Model: "m", Transport: usage.TransportBuffered, RequestID: "private-id", CompletionID: "private-completion", RequestedModel: new("private-request"), Evidence: usage.Evidence{ServiceTier: new("priority")}, Usage: usage.ResponsesUsage{InputTokens: 9007199254740993, OutputTokens: 5, CachedTokens: new(int64(1)), CacheWriteTokens: new(int64(0))}},
	)
	source := reporttest.Prices(t, `{"m":{"id":"m","cost":{"input":1,"output":2,"cache_read":0.5}}}`, pricing.SnapshotStatus{Version: "sha256:" + strings.Repeat("a", 64), Source: "fallback"})
	return reporthttp.Handler(report.New(history, source).Query)
}

func TestV2HandlerContract(t *testing.T) {
	handler := unifiedHandler(t)
	for _, tc := range []struct {
		query  string
		status int
		want   string
	}{
		{v2Range, 200, `"protocol":"all"`},
		{v2Range + "&protocol=responses", 200, `"amount":"9007199254.7410025"`},
		{v2Range + "&protocol=messages", 200, `"input":{"sum":null,"covered_turns":"0"}`},
		{v2Range + "&protocol=all&model=absent", 200, `"amount":"0"`},
		{v2Range + "&surface=openai", 400, "invalid_query"}, {v2Range + "&surface=", 400, "invalid_query"},
		{v2Range + "&protocol=openai", 400, "invalid_query"}, {v2Range + "&protocol=all&protocol=all", 400, "invalid_query"},
		{v2Range + "&protocol=", 400, "invalid_query"}, {"?period=day", 400, "invalid_query"},
		{v2Range + "&model=" + strings.Repeat("x", 16384), 400, "invalid_query"},
	} {
		for _, method := range []string{"GET", "HEAD"} {
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, httptest.NewRequest(method, v2Path+tc.query, nil))
			body := rr.Body.String()
			if rr.Code != tc.status || rr.Header().Get("Cache-Control") != "no-store" || rr.Header().Get("X-Content-Type-Options") != "nosniff" || rr.Header().Get("Content-Type") != "application/json" {
				t.Fatalf("%s status=%d headers=%v body=%s", method, rr.Code, rr.Header(), body)
			}
			if method == "HEAD" {
				if len(body) > 0 {
					t.Fatal("HEAD body")
				}
				continue
			}
			if !strings.Contains(body, `"schema_version":2`) || !strings.Contains(body, tc.want) {
				t.Fatalf("want %s in %s", tc.want, body)
			}
			for _, secret := range []string{"request_id", "completion_id", "requested_model", "service_tier", "priority", "private-", `"surface"`, `"anthropic"`, `"openai":`} {
				if strings.Contains(body, secret) {
					t.Fatalf("leaked %q in %s", secret, body)
				}
			}
		}
	}
	rr := httptest.NewRecorder()
	reporthttp.Handler(nil).ServeHTTP(rr, httptest.NewRequest("GET", v2Path, nil))
	if rr.Code != 503 || !strings.Contains(rr.Body.String(), `"schema_version":2,"error":{"code":"usage_meter_disabled"`) {
		t.Fatalf("disabled: %d %s", rr.Code, rr.Body.String())
	}
}

func TestV2ClientFetchesValidatedBytesAndPeriodTotals(t *testing.T) {
	body := bytes.Replace([]byte(v2Body(t, "")), []byte("{"), []byte(" {\n  \"future\": [1], "), 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/prefix"+v2Path || r.URL.Query().Get("protocol") != "all" || r.URL.Query().Has("surface") || r.URL.Query().Get("timezone") != "UTC" {
			t.Errorf("unexpected request %s", r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	defer server.Close()
	client, err := reporthttp.NewClient(server.URL + "/prefix/")
	if err != nil {
		t.Fatal(err)
	}
	r, raw, err := client.FetchReport(t.Context(), report.Query{Timezone: "UTC", Since: "2026-09-01", Until: "2026-09-03", Protocol: "all"})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, body) || r.SchemaVersion != 2 || r.Protocol != "all" || len(r.Rows) != 1 || len(r.Models) != 1 || len(r.Buckets) != 2 || r.Buckets[1].Total.Turns != 0 {
		t.Fatalf("invalid round trip: %+v %q", r, raw)
	}
	for _, a := range []report.Aggregate{r.Rows[0].Aggregate, *r.Buckets[0].Total, r.Models[0].Aggregate, r.Total} {
		if a.Turns != 2 || *a.Usage.Input.Sum != 9007199254740993 || a.Usage.Input.CoveredTurns != 1 || a.ByProtocol["messages"].Turns != 1 || len(a.Transports) != 2 || a.Cost.Amount.String() != "9007199254.7410025" || a.Cost.Unpriced.MissingUsage != 1 {
			t.Fatalf("lost aggregate: %+v", a)
		}
	}
}

func TestV2ClientNotFoundSuggestsUpgradeWithoutFallback(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != v2Path {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		w.WriteHeader(404)
		_, _ = io.WriteString(w, "untrusted")
	}))
	defer server.Close()
	client, err := reporthttp.NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, raw, err := client.FetchReport(t.Context(), report.Query{Timezone: "UTC"})
	if calls.Load() != 1 || raw != nil || err == nil || !strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), "upgrade") || !strings.Contains(err.Error(), "daemon") || strings.Contains(err.Error(), "untrusted") {
		t.Fatalf("calls=%d raw=%q err=%v", calls.Load(), raw, err)
	}
}

func v2Body(t *testing.T, filter string) string {
	t.Helper()
	rr := httptest.NewRecorder()
	unifiedHandler(t).ServeHTTP(rr, httptest.NewRequest("GET", v2Path+v2Range+filter, nil))
	if rr.Code != 200 {
		t.Fatalf("get fixture: %d %s", rr.Code, rr.Body.String())
	}
	return rr.Body.String()
}

func rejectV2(t *testing.T, body string, protocol usage.Protocol) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()
	client, err := reporthttp.NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	got, raw, err := client.FetchReport(t.Context(), report.Query{Timezone: "UTC", Protocol: protocol})
	if err == nil || raw != nil || !reflect.DeepEqual(got, report.Report{}) {
		t.Fatal("accepted invalid response or returned partial data")
	}
}

func TestV2ClientRejectsImpossibleAccounting(t *testing.T) {
	cases := []struct{ name, protocol, from, to string }{
		{"price despite missing usage", "all", `"priced_turns":"1"`, `"priced_turns":"2"`},
		{"inconsistent input", "responses", `"input":{"sum":"9007199254740993"`, `"input":{"sum":"0"`},
		{"absent uncached", "responses", `"uncached_input":{"sum":"9007199254740992","covered_turns":"1"`, `"uncached_input":{"sum":null,"covered_turns":"0"`},
		{"wrong uncached", "responses", `"uncached_input":{"sum":"9007199254740992"`, `"uncached_input":{"sum":"1"`},
		{"missing Messages remainder", "messages", `"uncached_input":{"sum":"4"`, `"uncached_input":{"sum":"5"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			valid := v2Body(t, "&protocol="+tc.protocol)
			body := strings.Replace(valid, tc.from, tc.to, 1)
			if tc.name == "price despite missing usage" {
				body = strings.Replace(body, `"missing_usage":"1"`, `"missing_usage":"0"`, 1)
			}
			if valid == body || !json.Valid([]byte(body)) {
				t.Fatal("bad mutation")
			}
			rejectV2(t, body, usage.Protocol(tc.protocol))
		})
	}
}

func TestV2ClientRejectsMalformedReportsAtomically(t *testing.T) {
	valid := v2Body(t, "")
	for _, tc := range []struct{ name, from, to string }{
		{"old schema", `"schema_version":2`, `"schema_version":1`},
		{"duplicate decoded key", `"schema_version":2`, `"schema_version":2,"schema_\u0076ersion":2`},
		{"invalid Unicode", `"model":"m"`, `"model":"\ud800"`},
		{"filter mismatch", `"protocol":"all"`, `"protocol":"messages"`},
		{"legacy shape", `"protocol":"all"`, `"protocol":"all","surface":"all"`},
		{"missing pricing", `"pricing":`, `"Pricing":`},
		{"missing subtotal", `"total":`, `"Total":`},
		{"number count", `"turns":"2"`, `"turns":2`},
		{"leading zero", `"turns":"2"`, `"turns":"02"`},
		{"noncanonical amount", `"amount":"9007199254.7410025"`, `"amount":"9007199254.74100250"`},
		{"no coverage with sum", `"covered_turns":"1"`, `"covered_turns":"0"`},
		{"partial output", `"output":{"sum":"6","covered_turns":"2"`, `"output":{"sum":"6","covered_turns":"1"`},
		{"missing native metric", `"thinking_tokens"`, `"Thinking_tokens"`},
		{"wrong native denominator", `"messages":{"turns":"1"`, `"messages":{"turns":"2"`},
		{"missing complete Responses input", `"input":{"sum":"9007199254740993","covered_turns":"1"`, `"input":{"sum":null,"covered_turns":"0"`},
		{"wrong cache coverage", `"cache_write":{"sum":"0","covered_turns":"1"`, `"cache_write":{"sum":"0","covered_turns":"2"`},
		{"invalid transport", `"transport":"sse"`, `"transport":"websocket"`},
		{"transport mismatch", `"transport":"sse","turns":"1"`, `"transport":"sse","turns":"2"`},
		{"missing transport", `"transports":[{`, `"transports":[],"x":[{`},
		{"duplicate transport", `"transports":[{`, `"transports":[{"protocol":"messages","transport":"sse","turns":"1"},{`},
		{"empty nonzero sum", `"input":{"sum":"0","covered_turns":"0"`, `"input":{"sum":"1","covered_turns":"0"`},
		{"wrong model", `"model":"m"`, `"model":"M"`},
		{"wrong match", `"provider":"openai"`, `"provider":"xai"`},
		{"unknown period", `"bucket_start":"2026-09-01"`, `"bucket_start":"2026-09-03"`},
		{"missing rows", `"rows":[`, `"rows":[],"extra":[`},
		{"missing model rollups", `"models":[`, `"models":[],"extra":[`},
		{"trailing document", valid, valid + "{}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.Replace(valid, tc.from, tc.to, 1)
			if body == valid || tc.name != "trailing document" && !json.Valid([]byte(body)) {
				t.Fatalf("bad mutation %s", tc.name)
			}
			rejectV2(t, body, "all")
		})
	}
}

func TestV2ClientFiltersAndReportsVersionedErrors(t *testing.T) {
	server := httptest.NewServer(unifiedHandler(t))
	defer server.Close()
	client, err := reporthttp.NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	q := report.Query{Timezone: "UTC", Since: "2026-09-01", Until: "2026-09-03", Protocol: "responses", Model: new("m")}
	got, _, err := client.FetchReport(t.Context(), q)
	if err != nil || got.Protocol != q.Protocol || got.Total.Turns != 1 || got.Total.ByProtocol["messages"] != nil {
		t.Fatalf("filter: %+v %v", got, err)
	}
	q.Protocol = ""
	q.Model = new("absent")
	got, _, err = client.FetchReport(t.Context(), q)
	if err != nil || got.Protocol != "all" || got.Total.Turns != 0 || got.Total.Cost.Amount.String() != "0" {
		t.Fatalf("empty result: %+v %v", got, err)
	}
	q.Protocol = "openai"
	_, raw, err := client.FetchReport(t.Context(), q)
	if err == nil || raw != nil || !strings.Contains(err.Error(), "invalid_query") {
		t.Fatalf("invalid filter: %s %v", raw, err)
	}
}

type deadlineRecorder struct {
	*controlledWriter
	read time.Time
}

func (w *deadlineRecorder) SetReadDeadline(deadline time.Time) error { w.read = deadline; return nil }

func TestV2SharesAdmissionAndHoldsThroughWrite(t *testing.T) {
	handler := unifiedHandler(t)
	entered, release := make(chan struct{}, 2), make(chan struct{})
	var wg sync.WaitGroup
	defer func() { close(release); wg.Wait() }()
	for _, path := range []string{reporthttp.Path, v2Path} {
		wg.Go(func() {
			w := &deadlineRecorder{controlledWriter: &controlledWriter{ResponseRecorder: httptest.NewRecorder(), entered: entered, release: release}}
			handler.ServeHTTP(w, httptest.NewRequest("GET", path+v2Range, nil))
			if w.Code != 200 || w.read.IsZero() || w.read != w.deadline || time.Until(w.deadline) > 5*time.Second {
				t.Errorf("%s status=%d read=%v write=%v", path, w.Code, w.read, w.deadline)
			}
		})
	}
	for range 2 {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("missing write")
		}
	}
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest("GET", v2Path+v2Range, nil))
	if rr.Code != 429 || rr.Header().Get("Retry-After") != "1" || !strings.Contains(rr.Body.String(), `"schema_version":2,"error":{"code":"report_busy"`) {
		t.Fatalf("busy: %d %s", rr.Code, rr.Body.String())
	}
}

func TestV2HandlerBoundsWorkAndFragmentEncoding(t *testing.T) {
	handler := reporthttp.Handler(func(ctx context.Context, q report.Query) (report.Report, error) {
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 5*time.Second {
			t.Error("missing work deadline")
		}
		<-ctx.Done()
		return report.Report{}, ctx.Err()
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequestWithContext(ctx, "GET", v2Path+v2Range, nil))
	if rr.Code != 504 || !strings.Contains(rr.Body.String(), `"schema_version":2,"error":{"code":"report_timeout"`) {
		t.Fatalf("timeout: %d %s", rr.Code, rr.Body.String())
	}
	// Each occurrence of this Reported model fits a fragment. The row and
	// range rollup together exceed 8 MiB after escaping.
	h := reporttest.History(usage.Turn{At: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), Transport: usage.TransportSSE, Model: strings.Repeat("\x01", 1<<20), Usage: usage.MessagesUsage{}})
	handler = reporthttp.Handler(report.New(h, reporttest.EmptyPrices(t)).Query)
	for _, method := range []string{"GET", "HEAD"} {
		rr = httptest.NewRecorder()
		handler.ServeHTTP(rr, httptest.NewRequest(method, v2Path+v2Range, nil))
		if rr.Code != 422 || method == "HEAD" && rr.Body.Len() != 0 || method == "GET" && (!strings.Contains(rr.Body.String(), "report_too_large") || strings.Contains(rr.Body.String(), "rows")) {
			t.Fatalf("%s: status=%d body bytes=%d", method, rr.Code, rr.Body.Len())
		}
	}
}

func TestV2ClientPreservesPartialAggregatesWithoutInferringPerTurnCounts(t *testing.T) {
	at := time.Date(2026, 9, 1, 1, 0, 0, 0, time.UTC)
	h := reporttest.History(
		usage.Turn{At: at, Model: "a", Transport: usage.TransportBuffered, Usage: usage.MessagesUsage{InputTokens: 3, CacheReadInputTokens: new(int64(5)), CacheCreationInputTokens: new(int64(4))}},
		usage.Turn{At: at, Model: "a", Transport: usage.TransportSSE, Usage: usage.MessagesUsage{InputTokens: 7, CacheReadInputTokens: new(int64(1))}},
		usage.Turn{At: at, Model: "a", Transport: usage.TransportWebSocket, Usage: usage.ResponsesUsage{InputTokens: 6, CachedTokens: new(int64(5)), CacheWriteTokens: new(int64(2))}},
		usage.Turn{At: at.Add(24 * time.Hour), Model: "a", Transport: usage.TransportBuffered, Usage: usage.ResponsesUsage{InputTokens: 12, CachedTokens: new(int64(1)), CacheWriteTokens: new(int64(2))}},
		usage.Turn{At: at, Model: "A", Transport: usage.TransportSSE, Usage: usage.MessagesUsage{InputTokens: 1, CacheCreationInputTokens: new(int64(0))}},
	)
	server := httptest.NewServer(reporthttp.Handler(report.New(h, reporttest.EmptyPrices(t)).Query))
	defer server.Close()
	client, err := reporthttp.NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	r, _, err := client.FetchReport(t.Context(), report.Query{Timezone: "UTC", Since: "2026-09-01", Until: "2026-09-03"})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Rows) != 3 || len(r.Models) != 2 || r.Models[1].Model != "a" || r.Total.Cost.Unpriced.UnknownModel != 5 || r.Total.Cost.Amount != nil {
		t.Fatalf("range: %+v", r)
	}
	if a := r.Models[1]; a.Turns != 4 || a.Usage.Input.CoveredTurns != 3 || *a.Usage.Input.Sum != 30 || a.Usage.UncachedInput.CoveredTurns != 3 || *a.Usage.UncachedInput.Sum != 19 {
		t.Fatalf("coverage: %+v", a)
	}
}
