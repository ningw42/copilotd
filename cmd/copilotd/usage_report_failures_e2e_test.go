package main

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ningw42/copilotd/internal/config"
	"github.com/ningw42/copilotd/internal/logging"
	"github.com/ningw42/copilotd/internal/usage/sqlitestore"
)

func TestUsageStorageFailuresDoNotChangeInferenceReadinessOrWriterAdmission(t *testing.T) {
	for _, fixture := range []struct{ name, encoding, alter string }{
		{"negative count", "UTF-8", `INSERT INTO turn(protocol,at_ms,request_id,completion_id,turn_index,model,transport,native_usage) VALUES('responses',1788220800000,'private-row-id','',0,'private-bad-model','buffered','{"input_tokens":-1,"output_tokens":2}')`},
		{"invalid model encoding", "UTF-8", `INSERT INTO turn(protocol,at_ms,request_id,completion_id,turn_index,model,transport,native_usage) VALUES('responses',1788220800000,'private-row-id','',0,CAST(x'ff' AS TEXT),'buffered','{"input_tokens":1,"output_tokens":2}')`},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"still-admitted","status":"completed","model":"live-openai","usage":{"input_tokens":8012,"output_tokens":9}}`)
			}))
			t.Cleanup(upstream.Close)
			logs := newUsageReportLogs()
			h := startUsageMeterServeHarness(t, upstream.URL, newPhase4Logger(t, logs), func(cfg *config.ServeConfig) {
				// Prepare damaged rows BEFORE opening the daemon's
				// writer. No live replacement, deletion, or schema upgrade is tested
				// as though it were a supported operation.
				prepareUsageReportHistory(t, cfg.UsageDBPath, fixture.encoding, fixture.alter)
			}, nil)
			for range 4 {
				requestReportStatus(t, h, "GET", largeReportQuery, 503, "usage_unavailable")
			}
			for _, key := range []string{"", "wrong", testAPIKey} {
				req, _ := http.NewRequest("POST", h.baseURL+"/openai/v1/responses", strings.NewReader(`{"model":"requested-not-reported"}`))
				if key != "" {
					req.Header.Set("Authorization", "Bearer "+key)
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				want := 401
				if key == testAPIKey {
					want = 200
				}
				if resp.StatusCode != want {
					t.Fatalf("inference authentication changed: key=%q status=%d", key, resp.StatusCode)
				}
			}
			assertHTTPStatusEventually(t, h.baseURL+"/readyz", 200)
			assertCleanUsageReport(t, h.stopClean(t))
			db := openReportWriter(t, h.cfg.UsageDBPath)
			var n, input int
			if err := db.QueryRow("SELECT count(*),sum(native_usage->>'input_tokens') FROM turn WHERE protocol='responses' AND completion_id='still-admitted'").Scan(&n, &input); err != nil || n != 1 || input != 8012 {
				t.Fatalf("report failure changed writer admission: count=%d input=%d %v", n, input, err)
			}
			var journal string
			if err := db.QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil || journal != "wal" {
				t.Fatalf("report failure changed WAL: %s %v", journal, err)
			}
			for _, line := range phase4LogLinesContaining(logs.String(), "msg=access", "inbound=/usage/v2/report") {
				for _, forbidden := range []string{h.cfg.UsageDBPath, "private-row-id", "private-bad-model", "synthetic-do-not-log", "SELECT", "input_tokens", "timezone=", "protocol="} {
					if strings.Contains(line, forbidden) {
						t.Fatalf("failure access leaked %q: %s", forbidden, line)
					}
				}
			}
		})
	}
}

func TestUsageRefusesInvalidV4SchemaAtStartup(t *testing.T) {
	for _, tc := range []struct{ name, encoding, alter string }{
		{"missing table", "UTF-8", "DROP TABLE turn"},
		{"missing index", "UTF-8", "DROP INDEX turn_at"},
		{"unique timestamps", "UTF-8", "DROP INDEX turn_at; CREATE UNIQUE INDEX turn_at ON turn(at_ms)"},
		{"additional required column", "UTF-8", "ALTER TABLE turn ADD COLUMN extra TEXT NOT NULL"},
		{"incompatible encoding", "UTF-16le", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "private", "usage.db")
			prepareUsageReportHistory(t, path, tc.encoding, tc.alter)
			if store, err := sqlitestore.Open(path, logging.ForComponent(discardLogger(t), "internal/usage/sqlitestore")); err == nil {
				store.Close(t.Context())
				t.Fatal("opened incompatible history")
			}
		})
	}
}

func TestUsageEncodedLimitRejectsWholeRealReportAndReleasesSlots(t *testing.T) {
	h := startUsageMeterServeHarness(t, "http://127.0.0.1:1", discardLogger(t), func(cfg *config.ServeConfig) {
		// One legal 1 MiB identity fits the native reader's model/group budgets,
		// but its escaped occurrence in both row and model total exceeds 8 MiB.
		prepareUsageReportHistory(t, cfg.UsageDBPath, "UTF-8",
			`INSERT INTO turn(protocol,at_ms,request_id,completion_id,turn_index,model,transport,native_usage) VALUES('responses',1788220800000,'','',0,?,'buffered','{"input_tokens":1,"output_tokens":2}')`, strings.Repeat("\x01", 1<<20))
	}, nil)
	for range 3 {
		requestReportStatus(t, h, "GET", largeReportQuery, 422, "report_too_large")
	}
	requestReportStatus(t, h, "HEAD", largeReportQuery, 422, "report_too_large")
	assertHTTPStatusEventually(t, h.baseURL+"/readyz", 200)
	assertCleanUsageReport(t, h.stopClean(t))
}

func prepareUsageReportHistory(t *testing.T, path, encoding, alter string, args ...any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", sqlitestore.LiteralFileURL(path).String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// The encoding pragma must precede DDL on the same connection.
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), "PRAGMA encoding='"+encoding+"'"); err != nil {
		t.Fatal(err)
	}
	if err := sqlitestore.CreateCurrentSchema(context.Background(), conn); err != nil {
		t.Fatal(err)
	}
	if alter != "" {
		if _, err := conn.ExecContext(context.Background(), alter, args...); err != nil {
			t.Fatal(err)
		}
	}
}
