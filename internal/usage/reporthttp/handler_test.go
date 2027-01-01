package reporthttp_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/usage/pricing"
	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/reporthttp"
	"github.com/ningw42/copilotd/internal/usage/reporttest"
)

type controlledWriter struct {
	*httptest.ResponseRecorder
	deadline     time.Time
	readDeadline time.Time
	entered      chan struct{}
	release      <-chan struct{}
}

func (w *controlledWriter) SetReadDeadline(deadline time.Time) error {
	w.readDeadline = deadline
	return nil
}
func (w *controlledWriter) SetWriteDeadline(deadline time.Time) error {
	w.deadline = deadline
	return nil
}
func (w *controlledWriter) Write(body []byte) (int, error) {
	if w.entered != nil {
		w.entered <- struct{}{}
		<-w.release
	}
	return w.ResponseRecorder.Write(body)
}

func TestHandlerInvalidModelUTF8IsAdmittedSemanticsBeforeScanningHistory(t *testing.T) {
	reader := report.New(reporttest.UnexpectedHistory{T: t}, reporttest.EmptyPrices(t))
	var calls atomic.Int32
	entered, release := make(chan struct{}, 2), make(chan struct{})
	handler := reporthttp.Handler(func(ctx context.Context, q report.Query) (report.Report, error) {
		if calls.Add(1) <= 2 {
			entered <- struct{}{}
			<-release
			return report.Report{}, report.ErrHistoryUnavailable // These requests only occupy the admission slots.
		}
		return reader.Query(ctx, q)
	})
	var workers sync.WaitGroup
	for range 2 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", reporthttp.Path+"?timezone=UTC", nil))
		}()
	}
	<-entered
	<-entered
	for _, tc := range []struct {
		query  string
		status int
	}{{"timezone=UTC&model=%ff", 429}, {"timezone=UTC&model=%xx", 400}, {"timezone=UTC&model=", 400}, {"timezone=UTC&model=a&model=b", 400}} {
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, httptest.NewRequest("GET", reporthttp.Path+"?"+tc.query, nil))
		if rr.Code != tc.status {
			t.Errorf("%s status=%d", tc.query, rr.Code)
		}
	}
	close(release)
	workers.Wait()
	for _, query := range []string{"timezone=UTC&model=%ff", "timezone=UTC&model=a%ed%a0%80"} {
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, httptest.NewRequest("GET", reporthttp.Path+"?"+query, nil))
		if rr.Code != 400 || !strings.Contains(rr.Body.String(), "invalid_query") {
			t.Fatalf("semantic model validation before history scan: %d %s", rr.Code, rr.Body.String())
		}
	}
	if calls.Load() != 4 {
		t.Fatalf("syntax/admission performed query work: %d", calls.Load())
	}
}

func TestHandlerPanicRecoveryCanWriteUnderRouteDeadline(t *testing.T) {
	writer := &controlledWriter{ResponseRecorder: httptest.NewRecorder()}
	handler := reporthttp.Handler(func(context.Context, report.Query) (report.Report, error) { panic("unexpected report failure") })
	func() {
		defer func() {
			if recover() == nil {
				t.Error("expected generic recovery to receive panic")
			}
		}()
		handler.ServeHTTP(writer, httptest.NewRequest("GET", reporthttp.Path+"?timezone=UTC", nil))
	}()
	if writer.deadline.IsZero() {
		t.Error("panic recovery response has no route-local write bound")
	}
}

func TestHandlerEncodingBudgetIsSharedBetweenNativeSections(t *testing.T) {
	model := strings.Repeat("\x01", 1<<20)
	section := &report.Section{Rows: []report.Row{}, Models: []report.ModelTotal{{Model: model}}}
	handler := reporthttp.Handler(func(_ context.Context, q report.Query) (report.Report, error) {
		r := report.Report{}
		if q.Surface != "openai" {
			r.Anthropic = section
		}
		if q.Surface != "anthropic" {
			r.OpenAI = section
		}
		return r, nil
	})
	for _, surface := range []string{"anthropic", "openai", "all"} {
		for _, method := range []string{"GET", "HEAD"} {
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, httptest.NewRequest(method, reporthttp.Path+"?timezone=UTC&surface="+surface, nil))
			wantStatus := 200
			if surface == "all" {
				wantStatus = 422
			}
			if rr.Code != wantStatus {
				t.Fatalf("%s %s status=%d body bytes=%d", method, surface, rr.Code, rr.Body.Len())
			}
			if method == "HEAD" {
				if rr.Body.Len() != 0 {
					t.Fatal("HEAD body")
				}
			} else if surface == "all" {
				if !strings.Contains(rr.Body.String(), "report_too_large") || strings.Contains(rr.Body.String(), `"models"`) {
					t.Fatal("partial success escaped shared body budget")
				}
			} else if rr.Body.Len() < 6<<20 || rr.Body.Len() > 8<<20 {
				t.Fatalf("single native section size=%d", rr.Body.Len())
			}
		}
	}
}

func TestHandlerCancellationBeforePricingExtensionEncodingReturnsSafeFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	result := report.Report{Pricing: &report.PricingProvenance{
		Dataset: "models.dev/api.json", Currency: "USD", Basis: "original_provider", CacheWritePolicy: "single_rate",
		Version: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", Source: "fallback",
	}}
	handler := reporthttp.Handler(func(context.Context, report.Query) (report.Report, error) {
		cancel()
		return result, nil
	})
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, reporthttp.Path+"?timezone=UTC", nil).WithContext(ctx))
	const want = `{"schema_version":1,"error":{"code":"usage_unavailable","message":"Usage data is unavailable on this daemon."}}`
	if rr.Code != http.StatusServiceUnavailable || rr.Body.String() != want {
		t.Fatalf("canceled extension response: status=%d body=%s", rr.Code, rr.Body.String())
	}
	if rr.Header().Get("Content-Type") != "application/json" || rr.Header().Get("Cache-Control") != "no-store" || rr.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("canceled extension headers: %v", rr.Header())
	}
}

func TestHandlerGuardsPricingProvenanceAndIdentitySizes(t *testing.T) {
	amount, err := pricing.ParseAmount("0.125")
	if err != nil {
		t.Fatal(err)
	}
	base := func() report.Report {
		start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
		one, zero := int64(1), int64(0)
		total := report.Total{
			Turns: 1,
			Usage: map[string]report.Metric{
				"input_tokens":       {Sum: &one, ReportedTurns: 1},
				"output_tokens":      {Sum: &one, ReportedTurns: 1},
				"cached_tokens":      {Sum: &zero, ReportedTurns: 1},
				"cache_write_tokens": {Sum: &zero, ReportedTurns: 1},
				"reasoning_tokens":   {}, "total_tokens": {},
			},
			Cost: report.Cost{Amount: &amount, PricedTurns: 1},
		}
		model := report.ModelTotal{Model: "reported", PricingMatch: report.PricingMatch{Status: report.PricingMatchMatched, Provider: "openai", Model: "priced", Method: report.PricingMatchByExact}, Total: total}
		return report.Report{
			SchemaVersion: 1, GeneratedAt: start, Timezone: "UTC", Period: "day", Since: "2026-09-01", Until: "2026-09-02",
			WindowStart: start, WindowEnd: start.AddDate(0, 0, 1), Scope: "configured_database", Collection: "best_effort", Surface: "openai",
			Buckets: []report.Bucket{{StartDate: "2026-09-01", UntilDate: "2026-09-02", RangeStart: start, RangeEnd: start.AddDate(0, 0, 1)}},
			Pricing: &report.PricingProvenance{Dataset: "models.dev/api.json", Currency: "USD", Basis: "original_provider", CacheWritePolicy: "single_rate", Version: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", Source: "fetched"},
			OpenAI:  &report.Section{Rows: []report.Row{{BucketStart: "2026-09-01", ModelTotal: model}}, Models: []report.ModelTotal{model}, Total: total},
		}
	}
	type example struct {
		name   string
		status int
		mutate func(*report.Report)
	}
	cases := []example{
		{"invalid provenance", 503, func(r *report.Report) { r.Pricing.Currency = "EUR" }},
		{"short content identity", 503, func(r *report.Report) { r.Pricing.Version = "sha256:test" }},
	}
	for _, level := range []string{"row", "model"} {
		for _, field := range []string{"provider", "model"} {
			for _, boundary := range []struct {
				name, value string
				status      int
			}{
				{"escaped at limit", strings.Repeat("\x01", 1024), 200},
				{"escaped over limit", strings.Repeat("\x01", 1025), 422},
				{"UTF8 at byte limit", strings.Repeat("é", 512), 200},
				{"UTF8 over byte limit", strings.Repeat("é", 512) + "x", 422},
			} {
				cases = append(cases, example{level + "/" + field + "/" + boundary.name, boundary.status, func(r *report.Report) {
					match := &r.OpenAI.Rows[0].PricingMatch
					if level == "model" {
						match = &r.OpenAI.Models[0].PricingMatch
					}
					if field == "provider" {
						match.Provider = boundary.value
					} else {
						match.Model = boundary.value
					}
				}})
			}
		}
	}
	for _, tc := range cases {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			t.Run(tc.name+"/"+method, func(t *testing.T) {
				result := base()
				tc.mutate(&result)
				handler := reporthttp.Handler(func(context.Context, report.Query) (report.Report, error) { return result, nil })
				rr := httptest.NewRecorder()
				handler.ServeHTTP(rr, httptest.NewRequest(method, reporthttp.Path+"?timezone=UTC", nil))
				if rr.Code != tc.status {
					t.Fatalf("status=%d, want %d; body=%s", rr.Code, tc.status, rr.Body.String())
				}
				if rr.Header().Get("Content-Type") != "application/json" || rr.Header().Get("Cache-Control") != "no-store" || rr.Header().Get("X-Content-Type-Options") != "nosniff" {
					t.Fatalf("headers: %v", rr.Header())
				}
				if method == http.MethodHead {
					if rr.Body.Len() != 0 {
						t.Fatal("HEAD body")
					}
					return
				}
				if tc.status != http.StatusOK {
					want := `{"schema_version":1,"error":{"code":"usage_unavailable","message":"Usage data is unavailable on this daemon."}}`
					if tc.status == http.StatusUnprocessableEntity {
						want = `{"schema_version":1,"error":{"code":"report_too_large","message":"Pricing identity exceeds the report size limit."}}`
					}
					if rr.Body.String() != want {
						t.Fatalf("unsafe or partial failure: %s; want %s", rr.Body.String(), want)
					}
					return
				}
				var got struct {
					OpenAI struct {
						Rows, Models []struct {
							PricingMatch report.PricingMatch `json:"pricing_match"`
						}
					}
				}
				if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
					t.Fatal(err)
				}
				if len(got.OpenAI.Rows) != 1 || len(got.OpenAI.Models) != 1 || got.OpenAI.Rows[0].PricingMatch != result.OpenAI.Rows[0].PricingMatch || got.OpenAI.Models[0].PricingMatch != result.OpenAI.Models[0].PricingMatch {
					t.Fatal("bounded pricing identities were not preserved")
				}
				if strings.Contains(rr.Body.String(), `"context_policy"`) {
					t.Fatal("presentation-only context policy was encoded")
				}
			})
		}
	}
}

func TestHandlerCountsEscapedPricingExtensionAgainstResponseLimit(t *testing.T) {
	zero := pricing.Amount{}
	pricingIdentity := strings.Repeat("\x01", 1024)
	model := report.ModelTotal{
		Model:        "reported",
		PricingMatch: report.PricingMatch{Status: report.PricingMatchMatched, Provider: "openai", Model: pricingIdentity, Method: report.PricingMatchByExact},
		Total:        report.Total{Turns: 1, Usage: map[string]report.Metric{}, Cost: report.Cost{Amount: &zero, PricedTurns: 1}},
	}
	base := report.Report{
		Pricing: &report.PricingProvenance{Dataset: "models.dev/api.json", Currency: "USD", Basis: "original_provider", CacheWritePolicy: "single_rate", Version: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", Source: "fallback"},
		OpenAI:  &report.Section{Models: []report.ModelTotal{}, Total: report.Total{Usage: map[string]report.Metric{}, Cost: report.Cost{Amount: &zero}}},
	}
	for _, tc := range []struct {
		name   string
		rows   int
		status int
	}{
		{"one escaped identity", 1, 200},
		{"extension exceeds whole response", 1400, 422},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := base
			result.OpenAI = &report.Section{Rows: make([]report.Row, tc.rows), Models: base.OpenAI.Models, Total: base.OpenAI.Total}
			for index := range result.OpenAI.Rows {
				result.OpenAI.Rows[index] = report.Row{BucketStart: "2026-09-01", ModelTotal: model}
			}
			handler := reporthttp.Handler(func(context.Context, report.Query) (report.Report, error) { return result, nil })
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				rr := httptest.NewRecorder()
				handler.ServeHTTP(rr, httptest.NewRequest(method, reporthttp.Path+"?timezone=UTC", nil))
				if rr.Code != tc.status {
					t.Fatalf("%s status=%d bytes=%d", method, rr.Code, rr.Body.Len())
				}
				if method == http.MethodHead && rr.Body.Len() != 0 {
					t.Fatal("HEAD body")
				}
				if method == http.MethodGet && tc.status == 200 && (rr.Body.Len() < 6<<10 || !strings.Contains(rr.Body.String(), `\u0001`)) {
					t.Fatalf("escaped pricing bytes not encoded: %d", rr.Body.Len())
				}
				if method == http.MethodGet && tc.status == 422 && (!strings.Contains(rr.Body.String(), "report_too_large") || strings.Contains(rr.Body.String(), `"pricing_match"`)) {
					t.Fatalf("partial extension escaped: %s", rr.Body.String())
				}
			}
		})
	}
}

func TestHandlerBoundsEffectiveModelMetadataBeforeEncoding(t *testing.T) {
	// A direct Query provider is not constrained by the HTTP raw-query cap.
	// Metadata is a model-bearing fragment too, even with no selected rows.
	model := strings.Repeat("x", report.MaxModelBytes+1)
	handler := reporthttp.Handler(func(context.Context, report.Query) (report.Report, error) { return report.Report{Model: &model}, nil })
	for _, method := range []string{"GET", "HEAD"} {
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, httptest.NewRequest(method, reporthttp.Path+"?timezone=UTC", nil))
		if rr.Code != 422 {
			t.Fatalf("%s metadata size status=%d body bytes=%d", method, rr.Code, rr.Body.Len())
		}
		if method == "GET" && (!strings.Contains(rr.Body.String(), "report_too_large") || strings.Contains(rr.Body.String(), `"model"`)) {
			t.Fatal("partial metadata escaped")
		}
	}
}

func TestHandlerBoundsEncodingAndEveryWrite(t *testing.T) {
	model := strings.Repeat("\x01", 1<<20)
	handler := reporthttp.Handler(func(context.Context, report.Query) (report.Report, error) {
		return report.Report{OpenAI: &report.Section{Models: []report.ModelTotal{{Model: model}, {Model: model}}}}, nil
	})
	rr := &controlledWriter{ResponseRecorder: httptest.NewRecorder()}
	handler.ServeHTTP(rr, httptest.NewRequest("GET", reporthttp.Path+"?timezone=UTC", nil))
	if rr.Code != 422 || !strings.Contains(rr.Body.String(), "report_too_large") {
		t.Fatalf("encoding limit status=%d len=%d", rr.Code, rr.Body.Len())
	}
	if rr.deadline.IsZero() || time.Until(rr.deadline) > 5*time.Second {
		t.Error("missing bounded write deadline")
	}
	rr = &controlledWriter{ResponseRecorder: httptest.NewRecorder()}
	reporthttp.Handler(nil).ServeHTTP(rr, httptest.NewRequest("POST", reporthttp.Path, nil))
	if rr.deadline.IsZero() {
		t.Error("early errors have no write deadline")
	}
}

func TestHandlerRetainsAdmissionWhileResponseWriteBlocks(t *testing.T) {
	checkBlockedWrites(t, reporthttp.Path, reporthttp.Path)
}

func checkBlockedWrites(t *testing.T, first, second string) {
	t.Helper()
	handler := unifiedHandler(t)
	entered, release := make(chan struct{}, 2), make(chan struct{})
	var wg sync.WaitGroup
	defer func() { close(release); wg.Wait() }()
	for _, path := range []string{first, second} {
		wg.Go(func() {
			w := &controlledWriter{ResponseRecorder: httptest.NewRecorder(), entered: entered, release: release}
			handler.ServeHTTP(w, httptest.NewRequest("GET", path+v2Range, nil))
			if w.Code != 200 || w.readDeadline.IsZero() || w.readDeadline != w.deadline || time.Until(w.deadline) > reporthttp.WriteTimeout {
				t.Errorf("%s status=%d read=%v write=%v", path, w.Code, w.readDeadline, w.deadline)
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
	for path, want := range map[string]string{reporthttp.Path: `"schema_version":1`, v2Path: `"schema_version":2`} {
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, httptest.NewRequest("GET", path+v2Range, nil))
		if rr.Code != 429 || rr.Header().Get("Retry-After") != "1" || !strings.Contains(rr.Body.String(), want+`,"error":{"code":"report_busy"`) {
			t.Errorf("%s busy: %d %s", path, rr.Code, rr.Body.String())
		}
	}
}

func TestHandlerAdmissionPrecedesSemanticsAndHoldsThroughWrites(t *testing.T) {
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var calls atomic.Int32
	handler := reporthttp.Handler(func(ctx context.Context, q report.Query) (report.Report, error) {
		if calls.Add(1) <= 2 {
			entered <- struct{}{}
			<-release
		}
		return report.Report{}, &report.Error{Code: report.InvalidQuery, Message: "invalid date"}
	})
	var workers sync.WaitGroup
	for range 2 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", reporthttp.Path+"?timezone=UTC", nil))
		}()
	}
	<-entered
	<-entered
	for _, tc := range []struct {
		query  string
		status int
	}{{"timezone=UTC&since=invalid", 429}, {"timezone=UTC&timezone=UTC", 400}} {
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, httptest.NewRequest("GET", reporthttp.Path+"?"+tc.query, nil))
		if rr.Code != tc.status {
			t.Errorf("%s status=%d want %d", tc.query, rr.Code, tc.status)
		}
		if tc.status == 429 && rr.Header().Get("Retry-After") != "1" {
			t.Error("missing retry hint")
		}
	}
	close(release)
	workers.Wait()
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest("GET", reporthttp.Path+"?timezone=UTC&since=invalid", nil))
	if rr.Code != 400 {
		t.Fatalf("released slot: %d", rr.Code)
	}
}

func TestHandlerWorkTimeoutWinsOverQueryError(t *testing.T) {
	handler := reporthttp.Handler(func(ctx context.Context, _ report.Query) (report.Report, error) {
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 5*time.Second {
			t.Error("missing fixed work deadline")
		}
		<-ctx.Done()
		return report.Report{}, &report.Error{Code: report.Unavailable, Message: "driver interrupted"}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, reporthttp.Path+"?timezone=UTC", nil).WithContext(ctx))
	if rr.Code != 504 || !strings.Contains(rr.Body.String(), "report_timeout") {
		t.Fatalf("timeout response: %d %s", rr.Code, rr.Body.String())
	}
}

func TestHandlerMapsAggregationOverflowAndReleasesAdmission(t *testing.T) {
	const trustedGuidance = "Use a narrower trusted aggregation window."
	var calls atomic.Int32
	server := httptest.NewServer(reporthttp.Handler(func(_ context.Context, q report.Query) (report.Report, error) {
		if q.Timezone != "UTC" {
			t.Errorf("query: %+v", q)
		}
		calls.Add(1)
		return report.Report{}, &report.Error{Code: report.Overflow, Message: trustedGuidance}
	}))
	t.Cleanup(server.Close)

	const envelope = `{"schema_version":1,"error":{"code":"aggregation_overflow","message":"Use a narrower trusted aggregation window."}}`
	requests := 0
	for range reporthttp.AdmissionSlots + 2 {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			request, err := http.NewRequest(method, server.URL+reporthttp.Path+"?timezone=UTC", nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := server.Client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			body, readErr := io.ReadAll(response.Body)
			closeErr := response.Body.Close()
			if err := errors.Join(readErr, closeErr); err != nil {
				t.Fatal(err)
			}
			requests++
			if response.StatusCode != http.StatusUnprocessableEntity {
				t.Fatalf("%s status=%d body=%q", method, response.StatusCode, body)
			}
			if response.Header.Get("Content-Type") != "application/json" || response.Header.Get("Cache-Control") != "no-store" || response.Header.Get("X-Content-Type-Options") != "nosniff" || response.Header.Get("Access-Control-Allow-Origin") != "" {
				t.Fatalf("%s headers: %v", method, response.Header)
			}
			if method == http.MethodHead {
				if len(body) != 0 {
					t.Fatalf("HEAD body=%q", body)
				}
			} else if string(body) != envelope {
				t.Fatalf("GET body=%q; want %q", body, envelope)
			}
		}
	}
	if got := int(calls.Load()); got != requests {
		t.Fatalf("query calls=%d; want %d released requests", got, requests)
	}
}

func TestHandlerLocalContractAndErrorPrecedence(t *testing.T) {
	disabled := reporthttp.Handler(nil)
	for _, tc := range []struct {
		method, query string
		status        int
		code          string
	}{
		{"GET", "%xx", 503, "usage_meter_disabled"}, {"HEAD", "", 503, "usage_meter_disabled"}, {"POST", "%xx", 405, "method_not_allowed"},
	} {
		rr := httptest.NewRecorder()
		disabled.ServeHTTP(rr, httptest.NewRequest(tc.method, reporthttp.Path+"?"+tc.query, nil))
		if rr.Code != tc.status {
			t.Fatalf("%s %s: %d", tc.method, tc.query, rr.Code)
		}
		if tc.method == "HEAD" {
			if rr.Body.Len() != 0 {
				t.Fatal("HEAD body")
			}
		} else if !strings.Contains(rr.Body.String(), tc.code) {
			t.Fatal(rr.Body.String())
		}
		if rr.Header().Get("Cache-Control") != "no-store" || rr.Header().Get("X-Content-Type-Options") != "nosniff" || rr.Header().Get("Content-Type") != "application/json" || rr.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("headers: %v", rr.Header())
		}
		if tc.status == 405 && rr.Header().Get("Allow") != "GET, HEAD" {
			t.Fatal("missing Allow")
		}
	}
	handler := reporthttp.Handler(func(_ context.Context, q report.Query) (report.Report, error) {
		return report.Report{}, &report.Error{Code: report.InvalidQuery, Message: "invalid date"}
	})
	for _, query := range []string{"", "timezone=UTC&timezone=UTC", "timezone=UTC&bogus=x", "timezone=UTC&since=", "timezone=%xx", strings.Repeat("x", 16385)} {
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, httptest.NewRequest("GET", reporthttp.Path+"?"+query, nil))
		if rr.Code != 400 {
			t.Errorf("query %q: %d", query, rr.Code)
		}
		var body map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
	}
}
