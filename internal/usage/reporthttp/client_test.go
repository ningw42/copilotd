package reporthttp_test

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/reporthttp"
	"github.com/ningw42/copilotd/internal/usage/reporttest"
)

func emptyReport(t *testing.T) report.Report {
	t.Helper()
	r, err := report.New(reporttest.History(), reporttest.EmptyPrices(t)).Query(t.Context(), clientQuery())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func emptyBody(t *testing.T) string {
	t.Helper()
	r := emptyReport(t)
	r.GeneratedAt = time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	rr := httptest.NewRecorder()
	reporthttp.Handler(func(context.Context, report.Query) (report.Report, error) { return r, nil }).ServeHTTP(rr, httptest.NewRequest("GET", v2Path+"?timezone=UTC", nil))
	if rr.Code != 200 {
		t.Fatal(rr.Body.String())
	}
	return rr.Body.String()
}

func clientQuery() report.Query {
	return report.Query{Protocol: "responses", Period: "day", Timezone: "UTC", Since: "2026-09-01", Until: "2026-09-02"}
}

func TestClientDefaultTLSRejectsUntrustedCertificateBeforeHTTP(t *testing.T) {
	emptyJSON := emptyBody(t)
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, emptyJSON)
	}))
	t.Cleanup(server.Close)
	client, err := reporthttp.NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = client.FetchReport(context.Background(), clientQuery())
	if err == nil || !strings.Contains(err.Error(), "report request failed") || !strings.Contains(err.Error(), "failed to verify certificate") {
		t.Fatalf("default TLS certificate verification: %v", err)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("untrusted TLS reached HTTP handler %d times", got)
	}
}

func TestClientRejectsUnsafeEndpointsAndBoundsTransport(t *testing.T) {
	emptyJSON := emptyBody(t)
	for _, endpoint := range []string{"file:///tmp/db", "ftp://example.test", "http:///missing", "http://user:secret@example.test", "http://example.test?", "http://example.test#", "http://example.test:0", "http://example.test:65536", "http://example.test:bad", "http://example.test:", "http://:8080"} {
		if _, err := reporthttp.NewClient(endpoint); err == nil {
			t.Errorf("accepted endpoint %q", endpoint)
		}
	}
	var followed atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		followed.Store(true)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, emptyJSON)
	}))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 302) }))
	defer redirect.Close()
	client, _ := reporthttp.NewClient(redirect.URL)
	if _, _, err := client.FetchReport(context.Background(), clientQuery()); err == nil || followed.Load() {
		t.Errorf("followed redirect or accepted it: %v", err)
	}
	for _, kind := range []string{"wrong media", "chunked", "gzip", "html error", "structured error", "timeout"} {
		t.Run(kind, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch kind {
				case "wrong media":
					w.Header().Set("Content-Type", "text/plain")
					_, _ = io.WriteString(w, emptyJSON)
				case "chunked":
					w.Header().Set("Content-Type", "application/json")
					w.(http.Flusher).Flush()
					_, _ = io.WriteString(w, strings.Repeat(" ", 8<<20)+emptyJSON)
				case "gzip":
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Content-Encoding", "gzip")
					z := gzip.NewWriter(w)
					_, _ = io.WriteString(z, strings.Repeat(" ", 8<<20)+emptyJSON)
					_ = z.Close()
				case "html error":
					w.WriteHeader(404)
					_, _ = io.WriteString(w, "<html>do not print secrets here</html>")
				case "structured error":
					w.Header().Set("X-Request-Id", "request-123")
					w.WriteHeader(503)
					_, _ = io.WriteString(w, `{"schema_version":2,"error":{"code":"usage_unavailable","message":"bad\u001b[31m\ntext"}}`)
				case "timeout":
					<-r.Context().Done()
				}
			}))
			defer server.Close()
			client, _ := reporthttp.NewClient(server.URL)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_, _, err := client.FetchReport(ctx, clientQuery())
			if err == nil {
				t.Fatal("accepted unsafe response")
			}
			if strings.Contains(err.Error(), "secrets") || strings.ContainsAny(err.Error(), "\x1b\n") {
				t.Fatalf("unsafe diagnostic: %q", err)
			}
			if kind == "structured error" && (!strings.Contains(err.Error(), "usage_unavailable") || !strings.Contains(err.Error(), "request-123")) {
				t.Fatalf("lost bounded structured diagnostic: %v", err)
			}
		})
	}
}

func TestClientRequestsPrefixSafelyAndAcceptsCompleteEmptyReport(t *testing.T) {
	emptyJSON := emptyBody(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/copilotd/usage/v2/report" || r.Method != "GET" || r.URL.Query().Get("protocol") != "responses" || r.URL.Query().Get("timezone") != "UTC" {
			t.Errorf("request: %s %s", r.Method, r.URL)
		}
		for _, header := range []string{"Authorization", "x-api-key", "Cookie", "Editor-Version", "Copilot-Integration-Id"} {
			if r.Header.Get(header) != "" {
				t.Errorf("credential/impersonation header %s", header)
			}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(emptyJSON))
	}))
	defer server.Close()
	client, err := reporthttp.NewClient(server.URL + "/copilotd/")
	if err != nil {
		t.Fatal(err)
	}
	result, raw, err := client.FetchReport(context.Background(), clientQuery())
	if err != nil {
		t.Fatal(err)
	}
	if result.Rows == nil || result.Total.Turns != 0 || *result.Total.Usage.CacheRead.Sum != 0 || *result.Total.Usage.Input.Sum != 0 || result.Pricing.Version == "" || result.Total.Cost.Amount.String() != "0" {
		t.Fatalf("report: %+v", result)
	}
	if string(raw) != emptyJSON {
		t.Error("additive original bytes lost")
	}
}
