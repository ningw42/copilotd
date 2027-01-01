package main

import (
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/config"
	"github.com/ningw42/copilotd/internal/usage/pricing"
	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/sqlitestore"
)

// Use the frozen DDL, not today's Store, to prepare what the old binary left.
func seedLegacyUsageReport(t *testing.T, path string, version int, at time.Time) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", sqlitestore.LiteralFileURL(path).String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"001_initial.sql", "002_requested_model.sql", "003_openai_service_tier.sql"}[:version] {
		ddl, err := os.ReadFile(filepath.Join("..", "..", "internal", "usage", "sqlitestore", "migrations", name))
		if err != nil {
			t.Fatal(err)
		}
		exec(string(ddl))
	}
	exec(`INSERT INTO anthropic_turn(id,at_ms,request_id,message_id,turn_index,model,transport,input_tokens,output_tokens,cache_creation_input_tokens,cache_read_input_tokens,thinking_tokens)
		VALUES(1,?,'private','same',0,'grok-347','sse',10,2,4,6,1),
		      (2,?,'private','same',0,'grok-347','sse',10,1,0,NULL,NULL)`, at.UnixMilli(), at.UnixMilli())
	exec(`INSERT INTO openai_turn(id,at_ms,request_id,response_id,turn_index,model,transport,input_tokens,output_tokens,cache_write_tokens,cached_tokens,reasoning_tokens)
		VALUES(1,?,'private','same',0,'grok-347','websocket',1000,3,0,100,2)`, at.UnixMilli())
	if version >= 2 {
		exec("UPDATE anthropic_turn SET requested_model='private-alias'")
	}
	if version >= 3 {
		exec("UPDATE openai_turn SET service_tier='priority'")
	}
	exec(fmt.Sprintf("PRAGMA user_version=%d", version))
}

func TestUsageReportCombinesMigratedAndNewTurns(t *testing.T) {
	const artifact = `{"openai":{"id":"openai","models":{}},"anthropic":{"id":"anthropic","models":{}},"google":{"id":"google","models":{}},"xai":{"id":"xai","models":{"grok-347":{"id":"grok-347","cost":{"input":4,"output":7,"cache_read":1,"cache_write":3}}}}}`
	const completion = `{"id":"same","model":"grok-347","status":"completed","service_tier":"priority","usage":{"input_tokens":1000,"output_tokens":4,"input_tokens_details":{"cached_tokens":500,"cache_write_tokens":0}}}`
	serveJSON := func(body string) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(s.Close)
		return s
	}
	prices, upstream := serveJSON(artifact), serveJSON(completion)
	binary := usageAcceptanceBinary(t)
	for _, version := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "private", "usage.db")
			if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			at := time.Now().UTC()
			seedLegacyUsageReport(t, path, version, at)
			h := startUsageMeterServeHarnessWithEdges(t, upstream.URL, discardLogger(t), func(cfg *config.ServeConfig) {
				cfg.UsageDBPath = path
				cfg.UsagePricingRefreshInterval = time.Hour
			}, nil, func(edges *serveEdges) { edges.Pricing = pricing.NewRemote(prices.URL, prices.Client().Transport) })
			awaitCachedValue(t, h.baseURL, "usage_prices", "fetched", usagePricingVersion(artifact))
			resp, body := doUsagePOST(t, t.Context(), h.baseURL, "/openai/v1/responses", "new-turn", `{"model":"private-alias"}`)
			if resp.StatusCode != 200 || string(body) != completion {
				t.Fatalf("forwarded %d %s", resp.StatusCode, body)
			}
			q := report.Query{Timezone: "UTC", Since: at.Format(time.DateOnly), Until: at.AddDate(0, 0, 2).Format(time.DateOnly)}
			r := waitForUsageReport(t, h.baseURL, q, func(r report.Report) bool { return r.Total.Turns == 4 })
			if len(r.Models) != 1 || r.Models[0].PricingMatch.Provider != "xai" || len(r.Total.Transports) != 3 {
				t.Fatal(r.Models)
			}
			// xAI micro-USD: Messages 10*4+2*7+4*3+6=72, second missing read;
			// Responses 900*4+3*7+100=3721 and 500*4+4*7+500=2528.
			for _, a := range []report.Aggregate{r.Total, r.Models[0].Aggregate} {
				if *a.Usage.Input.Sum != 2020 || a.Usage.Input.CoveredTurns != 3 ||
					*a.Usage.Output.Sum != 10 || a.Usage.Output.CoveredTurns != 4 ||
					*a.Usage.CacheWrite.Sum != 4 || a.Usage.CacheWrite.CoveredTurns != 4 ||
					*a.Usage.CacheRead.Sum != 606 || a.Usage.CacheRead.CoveredTurns != 3 ||
					*a.Usage.UncachedInput.Sum != 1420 || a.Usage.UncachedInput.CoveredTurns != 4 ||
					a.Cost.Amount == nil || a.Cost.Amount.String() != "0.006321" || a.Cost.PricedTurns != 3 || a.Cost.Unpriced.MissingUsage != 1 {
					t.Fatalf("aggregate: %+v", a)
				}
			}
			args := []string{"usage", "--endpoint", h.baseURL, "--timezone", "UTC", "--since", q.Since, "--until", q.Until}
			text := usageExec(t, binary, nil, 0, append(args, "--details")...)
			for _, want := range []string{"2,020*", "606*", "$0.006*", "Total / All — input: 3/4 stored Turns", "missing_usage=1", "grok-347 → xai/grok-347 (exact)", "messages/sse: 2", "responses/websocket: 1", "responses/buffered: 1"} {
				if !strings.Contains(text, want) {
					t.Errorf("missing %q: %s", want, text)
				}
			}
			raw := usageExec(t, binary, nil, 0, append(args, "--json")...)
			wire := decodeUsageCostExecutable(t, raw)
			if wire.Total.Turns != "4" || *wire.Total.Cost.Amount != "0.006321" || strings.Contains(raw, "private") || strings.Contains(raw, "priority") {
				t.Fatal(raw)
			}
			db, shutdown := externalUsageDB(t, h)
			assertCleanUsageReport(t, shutdown)
			var schema int
			if err := db.QueryRow("PRAGMA user_version").Scan(&schema); err != nil || schema != 4 || queryUsageCount(t, db, "responses", "request_id = ?", "new-turn") != 1 {
				t.Fatalf("schema=%d err=%v", schema, err)
			}
		})
	}
}
