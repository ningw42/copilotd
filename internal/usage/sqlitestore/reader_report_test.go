package sqlitestore_test

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/logging"
	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/reporttest"
	"github.com/ningw42/copilotd/internal/usage/sqlitestore"
)

func stored(t testing.TB, turns ...usage.Turn) string {
	t.Helper()
	path, store := openStore(t, io.Discard)
	for _, turn := range turns {
		store.Record(turn)
	}
	if result := closeStore(t, store); !result.DriverCleanupCompleted || result.EncodeLosses != 0 || result.FinalFlushLosses != 0 || result.RuntimeWriteLosses != 0 || result.QueueFullDrops != 0 {
		t.Fatalf("store fixture: %+v", result)
	}
	return path
}

func newReporter(t *testing.T, path string) *report.Reporter {
	t.Helper()
	return report.New(sqlitestore.NewReader(path), reporttest.EmptyPrices(t))
}

func selection() report.Query {
	return report.Query{Protocol: "responses", Period: "day", Timezone: "UTC", Since: "2026-09-01", Until: "2026-09-03"}
}
func turn(date, model string, counts usage.Usage) usage.Turn {
	at, err := time.Parse(time.RFC3339, date)
	if err != nil {
		panic(err)
	}
	return usage.Turn{At: at, Model: model, Transport: usage.TransportBuffered, Usage: counts}
}

func TestQueryCombinedHistoryPreservesAttributionAndCoverage(t *testing.T) {
	first := turn("2026-09-01T00:00:00Z", "Claude", usage.MessagesUsage{InputTokens: 12, OutputTokens: 9, CacheCreationInputTokens: ptr(2000), CacheReadInputTokens: ptr(6000), Ephemeral5mInputTokens: ptr(750), Ephemeral1hInputTokens: ptr(1250), ThinkingTokens: ptr(4)})
	second := turn("2026-09-01T12:00:00Z", "Claude", usage.MessagesUsage{InputTokens: 10, OutputTokens: 3})
	requested1, requested2 := "alias-one", "alias-two"
	first.RequestedModel, second.RequestedModel = &requested1, &requested2
	first.CompletionID, second.CompletionID = "repeated", "repeated"
	second.Transport = usage.TransportSSE
	path := stored(t, first, second, turn("2026-09-02T00:00:00Z", "claude", usage.MessagesUsage{CacheCreationInputTokens: ptr(0), CacheReadInputTokens: ptr(0)}))
	// A later writer/process run contributes to the same database, not a
	// reporter-owned cache or current-writer attribution scope.
	writer, err := sqlitestore.Open(path, logging.ForComponent(slog.New(slog.NewTextHandler(io.Discard, nil)), "internal/usage/sqlitestore"))
	if err != nil {
		t.Fatal(err)
	}
	writer.Record(turn("2026-09-01T00:00:00Z", "Claude", usage.ResponsesUsage{InputTokens: 8012, OutputTokens: 9}))
	if result := writer.Close(context.Background()); !result.DriverCleanupCompleted || result.FinalFlushLosses != 0 {
		t.Fatalf("second writer: %+v", result)
	}
	for _, protocol := range []report.ProtocolFilter{"", "all"} {
		q := selection()
		q.Protocol = protocol
		got, err := newReporter(t, path).Query(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if got.Protocol != "all" || len(got.Total.ByProtocol) != 2 {
			t.Fatalf("combined selection: %+v", got)
		}
		responses := got.Total.ByProtocol["responses"]
		want := &report.NativeTotal{Turns: 3, Usage: map[string]report.Count{
			"input_tokens": {Sum: ptr(22), CoveredTurns: 3}, "output_tokens": {Sum: ptr(12), CoveredTurns: 3},
			"cache_creation_input_tokens": {Sum: ptr(2000), CoveredTurns: 2}, "cache_read_input_tokens": {Sum: ptr(6000), CoveredTurns: 2},
			"ephemeral_5m_input_tokens": {Sum: ptr(750), CoveredTurns: 1}, "ephemeral_1h_input_tokens": {Sum: ptr(1250), CoveredTurns: 1}, "thinking_tokens": {Sum: ptr(4), CoveredTurns: 1},
		}}
		if !reflect.DeepEqual(got.Total.ByProtocol["messages"], want) || got.Total.Cost.Unpriced.UnknownModel != 4 || len(got.Rows) != 2 || len(got.Models) != 2 || got.Models[0].Model != "Claude" || got.Models[1].Model != "claude" || got.Rows[1].BucketStart != "2026-09-02" {
			t.Fatalf("attribution/total: %+v", got)
		}
		if got.Rows[0].Turns != 3 || got.Rows[0].Usage.Input.CoveredTurns != 2 || *got.Rows[0].Usage.Input.Sum != 16024 || got.Rows[0].ByProtocol["messages"].Usage["cache_read_input_tokens"].CoveredTurns != 1 || *got.Rows[0].ByProtocol["messages"].Usage["cache_read_input_tokens"].Sum != 6000 || !reflect.DeepEqual(got.Rows[0].Aggregate, got.Models[0].Aggregate) {
			t.Fatalf("mixed coverage: %+v", got.Rows[0])
		}
		if got.Rows[1].ByProtocol["messages"].Usage["cache_read_input_tokens"].CoveredTurns != 1 || *got.Rows[1].ByProtocol["messages"].Usage["cache_read_input_tokens"].Sum != 0 || got.Rows[1].ByProtocol["messages"].Usage["thinking_tokens"].Sum != nil || got.Rows[1].ByProtocol["messages"].Usage["thinking_tokens"].CoveredTurns != 0 {
			t.Fatalf("zero vs NULL: %+v", got.Rows[1])
		}
		if responses.Turns != 1 || *responses.Usage["input_tokens"].Sum != 8012 || *responses.Usage["output_tokens"].Sum != 9 {
			t.Fatalf("Responses counts: %+v", responses)
		}
	}
}

func TestQueryCapsNativeLockWaitingByRemainingBudget(t *testing.T) {
	path := stored(t)
	db, err := sql.Open("sqlite", sqlitestore.LiteralFileURL(path).String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err = conn.ExecContext(context.Background(), "PRAGMA journal_mode=DELETE; BEGIN EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}
	released := make(chan error, 1)
	go func() {
		time.Sleep(20 * time.Millisecond)
		_, err := conn.ExecContext(context.Background(), "ROLLBACK")
		released <- err
	}()
	_, err = newReporter(t, path).Query(context.Background(), selection())
	if releaseErr := <-released; releaseErr != nil {
		t.Fatal(releaseErr)
	}
	if err != nil {
		t.Fatalf("brief lock should fit native cap: %v", err)
	}
	if _, err = conn.ExecContext(context.Background(), "BEGIN EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err = newReporter(t, path).Query(ctx, selection())
	elapsed := time.Since(started)
	if err == nil || elapsed > 250*time.Millisecond {
		t.Fatalf("contended read elapsed=%s err=%v", elapsed, err)
	}
	t.Logf("native contention with 15ms work remaining returned in %s: %v", elapsed, err)
}

func mutateHistory(t *testing.T, path, statement string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", sqlitestore.LiteralFileURL(path).String())
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(statement, args...)
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
}

func TestQueryFailsWholeReportOnUnavailableOrExcessiveData(t *testing.T) {
	cases := []struct {
		name, sql string
		protocol  report.ProtocolFilter
		code      report.Code
	}{
		{name: "schema", sql: "PRAGMA user_version=99", code: report.Unavailable},
		{name: "missing timestamp index", sql: "DROP INDEX turn_at", code: report.Unavailable},
		{name: "partial timestamp index", sql: "DROP INDEX turn_at; CREATE INDEX turn_at ON turn(at_ms) WHERE at_ms>0", code: report.Unavailable},
		{name: "unusable timestamp index", sql: "DROP INDEX turn_at; CREATE INDEX turn_at ON turn(model)", code: report.Unavailable},
		{name: "missing turn table", sql: "DROP TABLE turn", code: report.Unavailable},
		{name: "missing evidence for Messages-only query", sql: "ALTER TABLE turn DROP COLUMN evidence", protocol: "messages", code: report.Unavailable},
		{name: "negative", sql: "UPDATE turn SET native_usage=json_set(native_usage,'$.input_tokens',-1)", code: report.Unavailable},
		{name: "invalid UTF8", sql: "UPDATE turn SET model=CAST(x'ff' AS TEXT)", code: report.Unavailable},
		{name: "huge model", sql: "UPDATE turn SET model=printf('%.*c',1048577,'x')", code: report.TooLarge},
		{name: "overflow", sql: "UPDATE turn SET native_usage=json_set(native_usage,'$.input_tokens',9223372036854775807)", code: report.Overflow},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := stored(t, turn("2026-09-01T00:00:00Z", "x", usage.ResponsesUsage{InputTokens: 1}), turn("2026-09-01T00:00:00Z", "x", usage.ResponsesUsage{InputTokens: 1}))
			mutateHistory(t, path, tc.sql)
			for _, period := range []string{"day", "week", "month", "year"} {
				for _, zone := range []string{"UTC", "Europe/Berlin"} {
					q := selection()
					q.Period, q.Timezone = period, zone
					if tc.protocol != "" {
						q.Protocol = tc.protocol
					}
					got, err := newReporter(t, path).Query(context.Background(), q)
					var failure *report.Error
					if !errors.As(err, &failure) || failure.Code != tc.code || got.SchemaVersion != 0 {
						t.Fatalf("%s/%s: report=%+v err=%v; want %s, no partial report", period, zone, got, err, tc.code)
					}
					if strings.Contains(err.Error(), path) || strings.Contains(err.Error(), "SELECT") {
						t.Fatal("private diagnostic escaped")
					}
				}
			}
		})
	}
	path := filepath.Join(t.TempDir(), "missing", "usage.db")
	_, err := newReporter(t, path).Query(context.Background(), selection())
	var failure *report.Error
	if !errors.As(err, &failure) || failure.Code != report.Unavailable {
		t.Fatalf("missing: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("created missing path: %v", err)
	}
	path = stored(t, turn("2026-09-01T00:00:00Z", "max", usage.ResponsesUsage{InputTokens: math.MaxInt64}))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err := newReporter(t, path).Query(ctx, selection())
	if !errors.Is(err, context.Canceled) || got.SchemaVersion != 0 {
		t.Fatalf("canceled: %+v %v", got, err)
	}
}

func TestQueryFailsAtomicallyForEitherSelectedProtocol(t *testing.T) {
	for _, tc := range []struct {
		name, protocol, change string
		code                   report.Code
	}{
		{"Messages negative optional", "messages", "native_usage=json_set(native_usage,'$.thinking_tokens',-1)", report.Unavailable},
		{"Messages invalid UTF8", "messages", "model=CAST(x'ff' AS TEXT)", report.Unavailable},
		{"Messages oversized model", "messages", "model=printf('%.*c',1048577,'x')", report.TooLarge},
		{"Messages input overflow", "messages", "native_usage=json_set(native_usage,'$.input_tokens',9223372036854775807)", report.Overflow},
		{"Messages output overflow", "messages", "native_usage=json_set(native_usage,'$.output_tokens',9223372036854775807)", report.Overflow},
		{"Messages cache creation overflow", "messages", "native_usage=json_set(native_usage,'$.cache_creation_input_tokens',9223372036854775807)", report.Overflow},
		{"Messages cache read overflow", "messages", "native_usage=json_set(native_usage,'$.cache_read_input_tokens',9223372036854775807)", report.Overflow},
		{"Messages five-minute overflow", "messages", "native_usage=json_set(native_usage,'$.ephemeral_5m_input_tokens',9223372036854775807)", report.Overflow},
		{"Messages one-hour overflow", "messages", "native_usage=json_set(native_usage,'$.ephemeral_1h_input_tokens',9223372036854775807)", report.Overflow},
		{"Messages thinking overflow", "messages", "native_usage=json_set(native_usage,'$.thinking_tokens',9223372036854775807)", report.Overflow},
		{"Responses negative", "responses", "native_usage=json_set(native_usage,'$.input_tokens',-1)", report.Unavailable},
		{"Responses overflow", "responses", "native_usage=json_set(native_usage,'$.input_tokens',9223372036854775807)", report.Overflow},
		{"Responses oversized model", "responses", "model=printf('%.*c',1048577,'x')", report.TooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			messages := turn("2026-09-01T00:00:00Z", "a", usage.MessagesUsage{InputTokens: 12, OutputTokens: 9})
			responses := turn("2026-09-01T00:00:00Z", "o", usage.ResponsesUsage{InputTokens: 8012, OutputTokens: 9})
			path := stored(t, messages, responses, messages, responses)
			mutateHistory(t, path, "UPDATE turn SET "+tc.change+" WHERE protocol=?", tc.protocol)
			q := selection()
			q.Protocol = "all"
			got, err := newReporter(t, path).Query(context.Background(), q)
			var failure *report.Error
			if !errors.As(err, &failure) || failure.Code != tc.code || !reflect.DeepEqual(got, report.Report{}) {
				t.Fatalf("whole report must fail: %+v %v", got, err)
			}
			if strings.Contains(err.Error(), path) || strings.Contains(err.Error(), "UPDATE") {
				t.Fatal("private error escaped")
			}
			q.Protocol = "messages"
			if tc.protocol == "messages" {
				q.Protocol = "responses"
			}
			if _, err := newReporter(t, path).Query(context.Background(), q); err != nil {
				t.Fatalf("unselected bad rows must not be examined: %v", err)
			}
		})
	}
}

// Paired with reader_driver_characterization_test.go: Query exposes only the selected
// identity and exact native totals; an unfiltered scan rejects, never omits it.
func TestQueryExactFilterExcludesOversizedUnrelatedIdentity(t *testing.T) {
	path := stored(t, turn("2026-09-01T12:00:00Z", "模型", usage.ResponsesUsage{InputTokens: 8012, OutputTokens: 9}))
	db, err := sql.Open("sqlite", sqlitestore.LiteralFileURL(path).String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`INSERT INTO turn(protocol,at_ms,request_id,completion_id,turn_index,model,transport,native_usage) VALUES('responses',1788220800000,'','',0,printf('%.*c',1048577,'x'),'buffered','{"input_tokens":1,"output_tokens":1}')`); err != nil {
		t.Fatal(err)
	}
	q := selection()
	model := "模型"
	q.Model = &model
	r, err := newReporter(t, path).Query(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if r.Model == nil || *r.Model != model || len(r.Rows) != 1 || r.Rows[0].Model != model || len(r.Models) != 1 || r.Models[0].Model != model || r.Total.Turns != 1 || *r.Total.Usage.Input.Sum != 8012 {
		t.Fatalf("filtered: %+v", r)
	}
	q.Model = nil
	r, err = newReporter(t, path).Query(context.Background(), q)
	var failure *report.Error
	if !errors.As(err, &failure) || failure.Code != report.TooLarge || r.SchemaVersion != 0 {
		t.Fatalf("unfiltered: %+v %v", r, err)
	}
}

func TestHistoryReaderPreservesCleanupAndVisitorFailures(t *testing.T) {
	row := turn("2026-09-01T12:00:00Z", "m", usage.MessagesUsage{})
	reader := sqlitestore.NewCleanupFailureForTest(stored(t, row))
	stop := errors.New("stop aggregating")
	err := reader.Scan(t.Context(), report.HistoryScan{EndMS: row.At.UnixMilli() + 1}, func(report.StoredTurn) error { return stop })
	if !errors.Is(err, stop) || !errors.Is(err, report.ErrHistoryUnavailable) || strings.Contains(err.Error(), "private/path") {
		t.Fatalf("visitor and cleanup failure: %v", err)
	}
}

func TestHistoryReaderPreservesCleanupFailureOnCancellation(t *testing.T) {
	row := turn("2026-09-01T12:00:00Z", "m", usage.MessagesUsage{})
	reader := sqlitestore.NewCleanupFailureForTest(stored(t, row))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := reader.Scan(ctx, report.HistoryScan{EndMS: row.At.UnixMilli() + 1}, func(report.StoredTurn) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) || !errors.Is(err, report.ErrHistoryUnavailable) || strings.Contains(err.Error(), "private/path") {
		t.Fatalf("cancellation and cleanup failure: %v", err)
	}
}

func TestQueryRejectsReportWhenNativeCleanupFails(t *testing.T) {
	reader := report.New(sqlitestore.NewCleanupFailureForTest(stored(t)), reporttest.EmptyPrices(t))
	result, err := reader.Query(t.Context(), selection())
	var failure *report.Error
	if !errors.As(err, &failure) || failure.Code != report.Unavailable || result.SchemaVersion != 0 {
		t.Fatalf("cleanup error yielded report: %+v %v", result, err)
	}
}
