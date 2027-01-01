package sqlitestore_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/reporthttp"
	"github.com/ningw42/copilotd/internal/usage/sqlitestore"
)

func streamingHistory(t testing.TB) string {
	t.Helper()
	path := stored(t)
	db, err := sql.Open("sqlite", sqlitestore.LiteralFileURL(path).String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<50000)
		INSERT INTO turn(protocol,at_ms,request_id,completion_id,turn_index,model,transport,native_usage)
		SELECT 'messages',1788220800000,'','',0,'native','sse',
			'{"input_tokens":12,"output_tokens":9,"cache_creation_input_tokens":2000,"cache_read_input_tokens":6000,"ephemeral_5m_input_tokens":750,"ephemeral_1h_input_tokens":1250,"thinking_tokens":4}' FROM n;
		WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<50000)
		INSERT INTO turn(protocol,at_ms,request_id,completion_id,turn_index,model,transport,native_usage,evidence)
		SELECT 'responses',1788220800000,'','',0,'native','sse',
			'{"input_tokens":8012,"output_tokens":9,"cached_tokens":6000,"cache_write_tokens":2000,"reasoning_tokens":4,"total_tokens":8021}',
			'{"service_tier":"priority"}' FROM n`); err != nil {
		t.Fatal(err)
	}
	return path
}

func scan100k(t testing.TB, reader *sqlitestore.Reader) {
	t.Helper()
	seen, priorities := 0, 0
	err := reader.Scan(t.Context(), report.HistoryScan{EndMS: 1788220800001}, func(turn report.StoredTurn) error {
		seen++
		if tier := turn.Evidence.ServiceTier; tier != nil && *tier == "priority" {
			priorities++
		}
		return nil
	})
	if err != nil || seen != 100000 || priorities != 50000 {
		t.Fatalf("read %d Turns (%d priority): %v", seen, priorities, err)
	}
}

func BenchmarkHistoryReaderScan100k(b *testing.B) {
	reader := sqlitestore.NewReader(streamingHistory(b))
	for b.Loop() {
		scan100k(b, reader)
	}
	seconds := b.Elapsed().Seconds() / float64(b.N)
	b.ReportMetric(100000/seconds, "Turns/s")
	b.ReportMetric(100*seconds/reporthttp.WorkTimeout.Seconds(), "%work-budget")
}

func TestQueryIndexedStreamingNativeEvidence(t *testing.T) {
	path := streamingHistory(t)
	q := selection()
	q.Surface = "all"
	started := time.Now()
	scan100k(t, sqlitestore.NewReader(path))
	elapsedScan := time.Since(started)
	t.Logf("100k-Turn JSON scan: %s (%.0f Turns/s), report work budget %s", elapsedScan, 100000/elapsedScan.Seconds(), reporthttp.WorkTimeout)
	started = time.Now()
	got, err := newReporter(t, path).Query(context.Background(), q)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		section *report.Section
		input   int64
	}{{got.Anthropic, 600000}, {got.OpenAI, 400600000}} {
		if want.section == nil || len(want.section.Rows) != 1 || len(want.section.Models) != 1 {
			t.Fatalf("native section: %+v", want.section)
		}
		for _, total := range []report.Total{want.section.Rows[0].Total, want.section.Models[0].Total, want.section.Total} {
			if total.Turns != 50000 || *total.Usage["input_tokens"].Sum != want.input || *total.Usage["output_tokens"].Sum != 450000 || total.Usage["input_tokens"].ReportedTurns != 50000 {
				t.Fatalf("native streamed totals: %+v", total)
			}
		}
	}
	// Observation, not a portable wall-clock performance guarantee. The fixed
	// HTTP work budget is exercised separately; slower native/race runs still
	// provide a useful measurement of the timestamp-indexed reader.
	t.Logf("100000 committed Turns, 2 native groups, no summaries/caches: Query=%s; Anthropic input=600000, OpenAI input=400600000, each output=450000", elapsed)
}
