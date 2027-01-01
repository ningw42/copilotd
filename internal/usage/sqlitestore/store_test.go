package sqlitestore_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/logging"
	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/sqlitestore"
)

// fixtureStoreCloseTimeout is a test-cleanup watchdog, not a Store.Close
// latency contract. Dedicated deadline tests below use their own short contexts.
const fixtureStoreCloseTimeout = 10 * time.Second

func testStoreLogger(output io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(output, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func openStore(t *testing.T, output io.Writer) (string, *sqlitestore.Store) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private", "usage.db")
	store, err := sqlitestore.Open(path, testStoreLogger(output))
	if err != nil {
		t.Fatalf("Open(%q): %v", path, err)
	}
	return path, store
}

func closeStore(t *testing.T, store *sqlitestore.Store) sqlitestore.Report {
	t.Helper()
	store.StopAdmission()
	ctx, cancel := context.WithTimeout(context.Background(), fixtureStoreCloseTimeout)
	defer cancel()
	return store.Close(ctx)
}

func openExternal(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("external sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func waitForStoreQueueToDrain(t *testing.T, store *sqlitestore.Store) {
	t.Helper()
	deadline := time.NewTimer(fixtureStoreCloseTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for sqlitestore.QueuedForTest(store) != 0 {
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatalf("store writer did not dequeue its initial batch; queued=%d", sqlitestore.QueuedForTest(store))
		}
	}
}

func ptr(value int64) *int64 { return &value }

func TestStoreCreatesCurrentSchemaAndRoundTripsBothProtocols(t *testing.T) {
	path, store := openStore(t, io.Discard)
	at := time.UnixMilli(1_700_000_000_123)
	store.Record(usage.Turn{
		At: at, RequestID: "same-correlation", CompletionID: "msg-reused", TurnIndex: 0,
		Model: "claude-reported", Transport: usage.TransportBuffered,
		Usage: usage.AnthropicUsage{
			InputTokens: 12, OutputTokens: 9, CacheCreationInputTokens: ptr(0),
			CacheReadInputTokens: nil, Ephemeral5mInputTokens: ptr(0),
			Ephemeral1hInputTokens: nil, ThinkingTokens: ptr(4),
		},
	})
	store.Record(usage.Turn{
		At: at, RequestID: "same-correlation", CompletionID: "resp-reused", TurnIndex: 0,
		Model: "gpt-reported", Transport: usage.TransportBuffered,
		Usage: usage.OpenAIUsage{
			InputTokens: 8012, OutputTokens: 9, CachedTokens: ptr(6000),
			CacheWriteTokens: ptr(2000), ReasoningTokens: ptr(0), TotalTokens: nil,
		},
	})
	// Reused correlation, object identity, and ordinal remain admissible.
	store.Record(usage.Turn{
		At: at, RequestID: "same-correlation", CompletionID: "resp-reused", TurnIndex: 0,
		Model: "gpt-reported", Transport: usage.TransportBuffered,
		Usage: usage.OpenAIUsage{InputTokens: 0, OutputTokens: 0},
	})

	report := closeStore(t, store)
	if report != (sqlitestore.Report{DriverCleanupCompleted: true}) {
		t.Fatalf("Close report = %+v, want clean completed cleanup", report)
	}
	db := openExternal(t, path)
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != sqlitestore.SchemaVersion() {
		t.Fatalf("user_version = %d, %v; want %d", version, err, sqlitestore.SchemaVersion())
	}
	var journal string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil || !strings.EqualFold(journal, "wal") {
		t.Fatalf("journal_mode = %q, %v; want wal", journal, err)
	}

	got := externalRows(t, db, `SELECT at_utc,protocol,format_version,request_id,completion_id,turn_index,model,transport,native_usage,evidence FROM turn ORDER BY id`)
	want := [][]any{
		{"2023-11-14T22:13:20.123Z", "messages", int64(1), "same-correlation", "msg-reused", int64(0), "claude-reported", "buffered", `{"input_tokens":12,"output_tokens":9,"cache_creation_input_tokens":0,"ephemeral_5m_input_tokens":0,"thinking_tokens":4}`, nil},
		{"2023-11-14T22:13:20.123Z", "responses", int64(1), "same-correlation", "resp-reused", int64(0), "gpt-reported", "buffered", `{"input_tokens":8012,"output_tokens":9,"cached_tokens":6000,"cache_write_tokens":2000,"reasoning_tokens":0}`, nil},
		{"2023-11-14T22:13:20.123Z", "responses", int64(1), "same-correlation", "resp-reused", int64(0), "gpt-reported", "buffered", `{"input_tokens":0,"output_tokens":0}`, nil},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stored Turns = %#v, want %#v", got, want)
	}
}

func TestStoreCurrentSchemaIsProtocolNeutral(t *testing.T) {
	path, store := openStore(t, io.Discard)
	if report := closeStore(t, store); !report.DriverCleanupCompleted {
		t.Fatalf("Close report = %+v", report)
	}
	db := openExternal(t, path)

	type column struct {
		name, typ string
		notNull   int
		hidden    int
	}
	assertColumns := func(table string, want []column) {
		t.Helper()
		rows, err := db.Query("PRAGMA table_xinfo(" + table + ")")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []column
		for rows.Next() {
			var cid, pk int
			var name, typ string
			var notNull, hidden int
			var defaultValue any
			if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk, &hidden); err != nil {
				t.Fatal(err)
			}
			got = append(got, column{name: name, typ: typ, notNull: notNull, hidden: hidden})
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s columns = %#v, want %#v", table, got, want)
		}
	}
	assertColumns("turn", []column{
		{"id", "INTEGER", 0, 0}, {"at_ms", "INTEGER", 1, 0}, {"at_utc", "TEXT", 0, 2},
		{"protocol", "TEXT", 1, 0}, {"format_version", "INTEGER", 1, 0}, {"transport", "TEXT", 1, 0},
		{"request_id", "TEXT", 1, 0}, {"completion_id", "TEXT", 1, 0}, {"turn_index", "INTEGER", 1, 0},
		{"model", "TEXT", 1, 0}, {"requested_model", "TEXT", 0, 0}, {"native_usage", "TEXT", 1, 0}, {"evidence", "TEXT", 0, 0},
	})
	if got := externalRows(t, db, "SELECT type,name FROM sqlite_schema ORDER BY name"); !reflect.DeepEqual(got, [][]any{{"table", "turn"}, {"index", "turn_at"}}) {
		t.Fatalf("unexpected schema objects %v", got)
	}
	if got := externalRows(t, db, `SELECT strict FROM pragma_table_list WHERE name='turn'`); !reflect.DeepEqual(got, [][]any{{int64(1)}}) {
		t.Fatal(got)
	}
	if got := externalRows(t, db, `SELECT name FROM pragma_index_info('turn_at')`); !reflect.DeepEqual(got, [][]any{{"at_ms"}}) {
		t.Fatal(got)
	}
	// v4 permits a future Protocol but not an invalid representation.
	if _, err := db.Exec(`INSERT INTO turn(at_ms,protocol,transport,request_id,completion_id,turn_index,model,native_usage)
		VALUES(2,'future','buffered','r','c',0,'m','{}')`); err != nil {
		t.Fatal(err)
	}
	if got := externalRows(t, db, "SELECT format_version FROM turn"); !reflect.DeepEqual(got, [][]any{{int64(1)}}) {
		t.Fatal(got)
	}
	for _, change := range []string{
		"protocol=''", "protocol=printf('%065d',0)", "format_version=0", "transport='other'", "turn_index='bad'",
		"native_usage='[]'", "native_usage='not-json'", "native_usage=jsonb('{}')", "native_usage=json_object('long',printf('%01024d',0))",
		"evidence='1'", "evidence='{bad:1}'", "evidence=jsonb('{}')",
	} {
		if _, err := db.Exec("UPDATE turn SET " + change); err == nil {
			t.Errorf("accepted %s", change)
		}
	}
	if got := externalRows(t, db, `SELECT json_valid('{"n":1}',1),json_valid('{n:1}',1),json_valid(jsonb('{}'),1),json_valid(jsonb('{}'),4)`); !reflect.DeepEqual(got, [][]any{{int64(1), int64(0), int64(0), int64(1)}}) {
		t.Fatalf("pinned driver JSON flags: %v", got)
	}
}

func TestStoreConcurrentFreshOpenersShareOneMigratedDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "usage.db")
	stores := make([]*sqlitestore.Store, 2)
	errorsByOpener := make([]error, 2)
	start := make(chan struct{})
	var openers sync.WaitGroup
	for index := range stores {
		openers.Add(1)
		go func() {
			defer openers.Done()
			<-start
			stores[index], errorsByOpener[index] = sqlitestore.Open(path, testStoreLogger(io.Discard))
		}()
	}
	close(start)
	openers.Wait()
	for index, err := range errorsByOpener {
		if err != nil {
			t.Fatalf("opener %d: %v", index, err)
		}
		stores[index].Record(usage.Turn{At: time.UnixMilli(int64(index + 1)), CompletionID: fmt.Sprintf("opener-%d", index), Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 1, OutputTokens: 1}})
	}
	for index, store := range stores {
		if report := closeStore(t, store); !report.DriverCleanupCompleted || report.RuntimeWriteLosses != 0 || report.FinalFlushLosses != 0 {
			t.Errorf("opener %d Close report = %+v", index, report)
		}
	}
	db := openExternal(t, path)
	var version, count int
	_ = db.QueryRow("PRAGMA user_version").Scan(&version)
	_ = db.QueryRow("SELECT count(*) FROM turn").Scan(&count)
	if version != sqlitestore.SchemaVersion() || count != 2 {
		t.Errorf("shared database version/count = %d/%d, want %d/2", version, count, sqlitestore.SchemaVersion())
	}
}

func TestStoreStartupContentionBudgetExhaustionAndNonContentionFailure(t *testing.T) {
	t.Run("contention exhaustion", func(t *testing.T) {
		parent := filepath.Join(t.TempDir(), "private")
		if err := os.Mkdir(parent, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(parent, "usage.db")
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_ = file.Close()
		locker := openExternal(t, path)
		if _, err := locker.Exec("BEGIN IMMEDIATE"); err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		_, err = sqlitestore.Open(path, testStoreLogger(io.Discard))
		elapsed := time.Since(started)
		_, _ = locker.Exec("ROLLBACK")
		if err == nil || !strings.Contains(err.Error(), "startup contention budget exhausted") || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Open error = %v, want exhausted budget wrapping deadline", err)
		}
		if elapsed < 4500*time.Millisecond || elapsed > 6*time.Second {
			t.Errorf("exhausted startup elapsed = %v, want one approximately five-second budget", elapsed)
		}
	})

	t.Run("non-contention is not retried or truncated", func(t *testing.T) {
		parent := filepath.Join(t.TempDir(), "private")
		if err := os.Mkdir(parent, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(parent, "usage.db")
		sentinel := []byte("not a sqlite database sentinel")
		if err := os.WriteFile(path, sentinel, 0o600); err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		_, err := sqlitestore.Open(path, testStoreLogger(io.Discard))
		if err == nil {
			t.Fatal("Open succeeded for non-database file")
		}
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Errorf("non-contention failure took %v, looks retried", elapsed)
		}
		got, readErr := os.ReadFile(path)
		if readErr != nil || !bytes.Equal(got, sentinel) {
			t.Errorf("existing bytes = %q, %v; want unchanged %q", got, readErr, sentinel)
		}
	})
}

func TestStoreReopenIsNoOpAndFutureSchemaFailsClosed(t *testing.T) {
	path, first := openStore(t, io.Discard)
	first.Record(usage.Turn{At: time.UnixMilli(1), CompletionID: "preserved", Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 1, OutputTokens: 2}})
	if report := closeStore(t, first); !report.DriverCleanupCompleted {
		t.Fatal(report)
	}
	second, err := sqlitestore.Open(path, testStoreLogger(io.Discard))
	if err != nil {
		t.Fatalf("reopen current schema: %v", err)
	}
	if report := closeStore(t, second); !report.DriverCleanupCompleted {
		t.Fatal(report)
	}
	db := openExternal(t, path)
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM turn WHERE completion_id='preserved'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("preserved rows = %d, %v; want 1", count, err)
	}
	future := sqlitestore.SchemaVersion() + 1
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version=%d", future)); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	_, err = sqlitestore.Open(path, testStoreLogger(io.Discard))
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("schema version %d", future)) || !strings.Contains(err.Error(), fmt.Sprintf("supported version %d", sqlitestore.SchemaVersion())) {
		t.Fatalf("future-version Open error = %v, want both versions", err)
	}
}

func TestStoreMigrationFailureRollsBackPendingDDLAndVersion(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "private")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(parent, "usage.db")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	db := openExternal(t, path)
	if _, err := db.Exec(`CREATE TABLE openai_turn (sentinel TEXT) STRICT`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	_, err = sqlitestore.Open(path, testStoreLogger(io.Discard))
	if err == nil || !strings.Contains(err.Error(), "migration 1") {
		t.Fatalf("Open error = %v, want migration failure", err)
	}
	db = openExternal(t, path)
	var version int
	_ = db.QueryRow("PRAGMA user_version").Scan(&version)
	if version != 0 {
		t.Errorf("user_version = %d, want rollback to 0", version)
	}
	var anthropicTables int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE type='table' AND name='anthropic_turn'`).Scan(&anthropicTables); err != nil || anthropicTables != 0 {
		t.Errorf("anthropic table count = %d, %v; want rolled back", anthropicTables, err)
	}
	var sentinel string
	if err := db.QueryRow(`SELECT sql FROM sqlite_schema WHERE type='table' AND name='openai_turn'`).Scan(&sentinel); err != nil || !strings.Contains(sentinel, "sentinel TEXT") {
		t.Errorf("preexisting schema = %q, %v; want preserved sentinel", sentinel, err)
	}
}

func TestStoreFlushesOnTimerAndShutdown(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count int
		wait  bool
	}{
		{name: "timer", count: 1, wait: true},
		{name: "shutdown", count: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, store := openStore(t, io.Discard)
			for i := range tc.count {
				store.Record(usage.Turn{At: time.UnixMilli(int64(i + 1)), CompletionID: fmt.Sprintf("resp-%d", i), Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 1, OutputTokens: 2}})
			}
			if tc.wait {
				db := openExternal(t, path)
				deadline := time.Now().Add(2 * time.Second)
				for {
					var count int
					err := db.QueryRow("SELECT count(*) FROM turn").Scan(&count)
					if err == nil && count == tc.count {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("externally visible rows = %d, %v; want %d before Close", count, err, tc.count)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			if report := closeStore(t, store); report != (sqlitestore.Report{DriverCleanupCompleted: true}) {
				t.Fatalf("Close report = %+v", report)
			}
			db := openExternal(t, path)
			var count int
			if err := db.QueryRow("SELECT count(*) FROM turn").Scan(&count); err != nil || count != tc.count {
				t.Fatalf("rows after Close = %d, %v; want %d", count, err, tc.count)
			}
		})
	}
}

func TestStoreWALAllowsExternalReadSnapshotWhileWriterCommits(t *testing.T) {
	path, store := openStore(t, io.Discard)
	store.Record(usage.Turn{At: time.UnixMilli(1), CompletionID: "first", Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 1, OutputTokens: 1}})
	reader := openExternal(t, path)
	deadline := time.Now().Add(2 * time.Second)
	var snapshotCount int
	for {
		err := reader.QueryRow("SELECT count(*) FROM turn").Scan(&snapshotCount)
		if err == nil && snapshotCount == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("initial reader rows = %d, %v; want 1", snapshotCount, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := reader.Exec("BEGIN"); err != nil {
		t.Fatal(err)
	}
	// Establish the held snapshot before admitting the later batch.
	if err := reader.QueryRow("SELECT count(*) FROM turn").Scan(&snapshotCount); err != nil || snapshotCount != 1 {
		t.Fatalf("initial reader snapshot = %d, %v; want 1", snapshotCount, err)
	}
	for i := range 128 {
		store.Record(usage.Turn{At: time.UnixMilli(int64(i + 2)), CompletionID: fmt.Sprintf("later-%d", i), Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 1, OutputTokens: 1}})
	}
	observer := openExternal(t, path)
	deadline = time.Now().Add(2 * time.Second)
	for {
		var count int
		err := observer.QueryRow("SELECT count(*) FROM turn").Scan(&count)
		if err == nil && count == 129 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("concurrent writer rows = %d, %v; want 129", count, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := reader.QueryRow("SELECT count(*) FROM turn").Scan(&snapshotCount); err != nil || snapshotCount != 1 {
		t.Errorf("held reader snapshot = %d, %v; want stable 1", snapshotCount, err)
	}
	if _, err := reader.Exec("COMMIT"); err != nil {
		t.Fatal(err)
	}
	if err := reader.QueryRow("SELECT count(*) FROM turn").Scan(&snapshotCount); err != nil || snapshotCount != 129 {
		t.Errorf("reader after commit = %d, %v; want 129", snapshotCount, err)
	}
	if report := closeStore(t, store); !report.DriverCleanupCompleted || report.RuntimeWriteLosses != 0 {
		t.Fatal(report)
	}
}

func TestStoreRuntimeContentionLosesOneBatchThenRecovers(t *testing.T) {
	handler := &storeLogHandler{}
	path := filepath.Join(t.TempDir(), "private", "usage.db")
	store, err := sqlitestore.Open(path, slog.New(handler))
	if err != nil {
		t.Fatal(err)
	}
	locker := openExternal(t, path)
	if _, err := locker.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	for i := range 128 {
		store.Record(usage.Turn{At: time.UnixMilli(int64(i + 1)), CompletionID: fmt.Sprintf("lost-%d", i), Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 1, OutputTokens: 1}})
	}
	// Release only after the writer reports that the real bounded attempt
	// exhausted; elapsed sleep is not evidence that the batch settled.
	waitForStoreLog(t, handler, "usage observations lost", 7*time.Second)
	if _, err := locker.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	otherWriter := openExternal(t, path)
	if _, err := otherWriter.Exec("PRAGMA busy_timeout=250"); err != nil {
		t.Fatal(err)
	}
	if _, err := otherWriter.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("other writer did not recover after deadline-edge BEGIN cleanup: %v", err)
	}
	if _, err := otherWriter.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	store.Record(usage.Turn{At: time.UnixMilli(1000), CompletionID: "recovered-after-contention", Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 2, OutputTokens: 3}})
	report := closeStore(t, store)
	if report.RuntimeWriteLosses != 128 || report.FinalFlushLosses != 0 || !report.DriverCleanupCompleted {
		t.Fatalf("Close report = %+v, want exactly one exhausted runtime batch", report)
	}
	db := openExternal(t, path)
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM turn WHERE completion_id='recovered-after-contention'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("recovery rows = %d, %v; want 1", count, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM turn WHERE completion_id LIKE 'lost-%'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("replayed failed rows = %d, %v; want 0", count, err)
	}
}

func TestStoreDeadlineEdgeBeginCleanupAllowsLaterBatchAndOtherWriter(t *testing.T) {
	path, store := openStore(t, io.Discard)
	locker := openExternal(t, path)
	if _, err := locker.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	released := make(chan error, 1)
	time.AfterFunc(4999*time.Millisecond, func() {
		_, err := locker.Exec("ROLLBACK")
		released <- err
	})
	for index := range 128 {
		store.Record(usage.Turn{At: time.UnixMilli(int64(index + 1)), CompletionID: fmt.Sprintf("edge-%d", index), Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 1, OutputTokens: 1}})
	}
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	otherWriter := openExternal(t, path)
	if _, err := otherWriter.Exec("PRAGMA busy_timeout=250"); err != nil {
		t.Fatal(err)
	}
	acquired := false
	deadline := time.Now().Add(2 * time.Second)
	for !acquired {
		if _, err := otherWriter.Exec("BEGIN IMMEDIATE"); err == nil {
			acquired = true
		} else if time.Now().After(deadline) {
			t.Fatalf("other writer remained blocked after ambiguous BEGIN cleanup: %v", err)
		}
	}
	if _, err := otherWriter.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}

	store.Record(usage.Turn{At: time.UnixMilli(1000), CompletionID: "edge-recovered", Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 2, OutputTokens: 3}})
	report := closeStore(t, store)
	if report.FinalFlushLosses != 0 || !report.DriverCleanupCompleted || (report.RuntimeWriteLosses != 0 && report.RuntimeWriteLosses != 128) {
		t.Fatalf("deadline-edge report = %+v", report)
	}
	db := openExternal(t, path)
	var firstCount, recoveredCount int
	if err := db.QueryRow(`SELECT count(*) FROM turn WHERE completion_id GLOB 'edge-[0-9]*'`).Scan(&firstCount); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM turn WHERE completion_id='edge-recovered'`).Scan(&recoveredCount); err != nil {
		t.Fatal(err)
	}
	if uint64(firstCount)+report.RuntimeWriteLosses != 128 || recoveredCount != 1 {
		t.Errorf("deadline-edge committed/lost/recovered = %d/%d/%d, want atomic first batch accounting and one later row", firstCount, report.RuntimeWriteLosses, recoveredCount)
	}
}

func TestStoreFullQueueDropsPromptlyWithoutSynchronousLogging(t *testing.T) {
	var logs bytes.Buffer
	path, store := openStore(t, &logs)
	locker := openExternal(t, path)
	if _, err := locker.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("hold external write lock: %v", err)
	}
	for i := range 128 {
		store.Record(usage.Turn{At: time.UnixMilli(int64(i + 1)), CompletionID: fmt.Sprintf("initial-%d", i), Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 1, OutputTokens: 1}})
	}
	waitForStoreQueueToDrain(t, store)
	for i := range 1024 {
		store.Record(usage.Turn{At: time.UnixMilli(int64(i + 1000)), CompletionID: fmt.Sprintf("queued-%d", i), Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 1, OutputTokens: 1}})
	}
	started := time.Now()
	store.Record(usage.Turn{CompletionID: "must-drop", Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 1, OutputTokens: 1}})
	if elapsed := time.Since(started); elapsed > 50*time.Millisecond {
		t.Errorf("full-queue Record took %v, want prompt non-blocking return", elapsed)
	}
	if logs.Len() != 0 {
		t.Errorf("Record synchronously logged on the hook path: %s", logs.String())
	}
	if _, err := locker.Exec("COMMIT"); err != nil {
		t.Fatalf("release external write lock: %v", err)
	}
	report := closeStore(t, store)
	if report.QueueFullDrops != 1 || report.RuntimeWriteLosses != 0 || report.FinalFlushLosses != 0 || !report.DriverCleanupCompleted {
		t.Fatalf("Close report = %+v, want one queue-full drop", report)
	}
}

func TestStoreRejectsUnencodableBatchBeforeLock(t *testing.T) {
	path, store := openStore(t, io.Discard)
	locker := openExternal(t, path)
	if _, err := locker.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer locker.Exec("ROLLBACK")
	for range 128 {
		store.Record(usage.Turn{Transport: usage.TransportSSE, Usage: usage.MessagesUsage{OutputTokens: -1}})
	}
	store.StopAdmission()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if got := store.Close(ctx); got != (sqlitestore.Report{EncodeLosses: 128, DriverCleanupCompleted: true}) {
		t.Fatalf("invalid batch waited for SQLite or lost accounting: %+v", got)
	}
}

func TestStoreEncodeLossesIsolateInvalidTurns(t *testing.T) {
	path, store := openStore(t, io.Discard)
	good := usage.Turn{Transport: usage.TransportSSE, Usage: usage.MessagesUsage{InputTokens: 2}, CompletionID: "keep"}
	store.Record(good)
	for _, bad := range []usage.Turn{
		{}, {Transport: usage.TransportSSE, Usage: (*usage.ResponsesUsage)(nil)},
		{Transport: usage.TransportWebSocket, Usage: usage.MessagesUsage{}},
		{Transport: "bad", Usage: usage.ResponsesUsage{}},
		{Transport: usage.TransportWebSocket, RequestedModel: textPtr(""), Usage: usage.ResponsesUsage{}},
		{Transport: usage.TransportSSE, TurnIndex: -1, Usage: usage.ResponsesUsage{}},
		{Transport: usage.TransportSSE, Usage: usage.ResponsesUsage{TotalTokens: ptr(-1)}},
		{Transport: usage.TransportBuffered, Usage: usage.ResponsesUsage{}, Evidence: usage.Evidence{ServiceTier: textPtr("\xff")}},
	} {
		store.Record(bad)
	}
	store.Record(good)
	store.StopAdmission()
	store.Record(good)
	result := closeStore(t, store)
	if got := externalRows(t, openExternal(t, path), "SELECT completion_id FROM turn"); !reflect.DeepEqual(got, [][]any{{"keep"}, {"keep"}}) || result != (sqlitestore.Report{EncodeLosses: 8, LateAfterCutoffDrops: 1, DriverCleanupCompleted: true}) {
		t.Fatalf("persisted=%v, settlement=%+v", got, result)
	}
}

func TestStoreFailedBatchIsLostAndWriterContinuesWithoutReplay(t *testing.T) {
	handler := &storeLogHandler{}
	path := filepath.Join(t.TempDir(), "private", "usage.db")
	store, err := sqlitestore.Open(path, slog.New(handler))
	if err != nil {
		t.Fatal(err)
	}
	// A real INSERT error rolls back even the earlier valid peer.
	rejectInsert(t, path, "failed-invalid")
	store.Record(usage.Turn{At: time.UnixMilli(1), CompletionID: "failed-valid", Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 1, OutputTokens: 1}})
	store.Record(usage.Turn{At: time.UnixMilli(2), CompletionID: "failed-invalid", Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 1, OutputTokens: 1}})
	waitForStoreLog(t, handler, "usage observations lost", 3*time.Second)
	store.Record(usage.Turn{At: time.UnixMilli(3), CompletionID: "recovered", Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 2, OutputTokens: 3}})
	waitForStoreLog(t, handler, "usage storage recovered", 3*time.Second)
	report := closeStore(t, store)
	if report.RuntimeWriteLosses != 2 || report.FinalFlushLosses != 0 || !report.DriverCleanupCompleted {
		t.Fatalf("Close report = %+v, want two runtime losses and completed cleanup", report)
	}
	db := openExternal(t, path)
	rows, err := db.Query("SELECT completion_id FROM turn ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		ids = append(ids, id)
	}
	if !reflect.DeepEqual(ids, []string{"recovered"}) {
		t.Errorf("persisted IDs = %v, want only subsequent recovered batch", ids)
	}
}

func TestStoreRecordRacingWithCloseIsSafe(t *testing.T) {
	_, store := openStore(t, io.Discard)
	start := make(chan struct{})
	var producers sync.WaitGroup
	for worker := range 16 {
		producers.Add(1)
		go func() {
			defer producers.Done()
			<-start
			for sequence := range 200 {
				store.Record(usage.Turn{At: time.Now(), CompletionID: fmt.Sprintf("race-%d-%d", worker, sequence), Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 1, OutputTokens: 1}})
			}
		}()
	}
	close(start)
	store.StopAdmission()
	ctx, cancel := context.WithTimeout(context.Background(), fixtureStoreCloseTimeout)
	report := store.Close(ctx)
	cancel()
	producers.Wait()
	if !report.DriverCleanupCompleted {
		t.Fatalf("Close report = %+v", report)
	}
	// A post-close call remains a prompt counted drop and cannot panic.
	store.Record(usage.Turn{})
}

func TestStoreConcurrentSettlementNeverDoubleCountsInFlightAdmissions(t *testing.T) {
	const calls = 512
	for attempt := range 10 {
		_, store := openStore(t, io.Discard)
		start := make(chan struct{})
		var producers sync.WaitGroup
		for index := range calls {
			producers.Add(1)
			go func() {
				defer producers.Done()
				<-start
				store.Record(usage.Turn{At: time.UnixMilli(int64(index + 1)), CompletionID: fmt.Sprintf("overtake-%d", index), Model: "m", Transport: usage.Transport("invalid"), Usage: usage.OpenAIUsage{InputTokens: 1, OutputTokens: 1}})
			}()
		}
		close(start)
		closeResult := make(chan sqlitestore.Report, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			closeResult <- store.Close(ctx)
		}()
		producers.Wait()
		report := <-closeResult
		losses := report.QueueFullDrops + report.EncodeLosses + report.RuntimeWriteLosses + report.LateAfterCutoffDrops + report.FinalFlushLosses
		if losses > calls {
			t.Fatalf("attempt %d reported %d outcomes for %d Record calls: %+v", attempt, losses, calls, report)
		}
		againCtx, againCancel := context.WithTimeout(context.Background(), time.Second)
		again := store.Close(againCtx)
		againCancel()
		if again != report {
			t.Fatalf("attempt %d changed terminal settlement from %+v to %+v", attempt, report, again)
		}
	}
}

func TestStoreFinalSettlementCountsEveryCompletedRecordExactlyOnce(t *testing.T) {
	for attempt := range 5 {
		t.Run(fmt.Sprintf("deadline-edge-%d", attempt), func(t *testing.T) {
			path, store := openStore(t, io.Discard)
			locker := openExternal(t, path)
			if _, err := locker.Exec("BEGIN IMMEDIATE"); err != nil {
				t.Fatal(err)
			}
			const admitted = 17
			store.Record(usage.Turn{})
			for index := range admitted {
				store.Record(usage.Turn{At: time.UnixMilli(int64(index + 1)), CompletionID: fmt.Sprintf("held-%d", index), Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 1, OutputTokens: 1}})
			}
			store.StopAdmission()
			const late = 3
			for range late {
				store.Record(usage.Turn{})
			}
			ctx, cancel := context.WithTimeout(context.Background(), 75*time.Millisecond)
			report := store.Close(ctx)
			cancel()
			_, _ = locker.Exec("ROLLBACK")
			if report.QueueFullDrops != 0 || report.RuntimeWriteLosses != 0 || report.LateAfterCutoffDrops != late || report.EncodeLosses != 1 || report.FinalFlushLosses != admitted {
				t.Fatalf("settled report = %+v, want exactly %d admitted unconfirmed plus one encode loss and %d late", report, admitted, late)
			}
			// A worker finishing after the published unconfirmed settlement cannot
			// settle the same Turns again or change a later Close result.
			againCtx, againCancel := context.WithTimeout(context.Background(), time.Second)
			again := store.Close(againCtx)
			againCancel()
			if again != report {
				t.Fatalf("later Close report = %+v, want terminal one-way settlement %+v", again, report)
			}
		})
	}
}

func TestStoreFinalFlushUsesNativeTimeoutAndBoundsCoordinatorWait(t *testing.T) {
	path, store := openStore(t, io.Discard)
	locker := openExternal(t, path)
	if _, err := locker.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	store.Record(usage.Turn{At: time.Now(), CompletionID: "contended-final", Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 1, OutputTokens: 1}})
	store.StopAdmission()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	started := time.Now()
	report := store.Close(ctx)
	elapsed := time.Since(started)
	cancel()
	if elapsed > 350*time.Millisecond {
		t.Fatalf("Close took %v, want coordinator bounded near 100ms despite native busy wait", elapsed)
	}
	if report.FinalFlushLosses == 0 || report.QueueFullDrops != 0 || report.RuntimeWriteLosses != 0 {
		t.Fatalf("Close report = %+v, want contended final Turn counted lost", report)
	}
	_, _ = locker.Exec("ROLLBACK")
}

func TestStoreRecordsImmutableValuesWithConcurrentProducersAndCutoff(t *testing.T) {
	path, store := openStore(t, io.Discard)
	optional := int64(7)
	store.Record(usage.Turn{At: time.UnixMilli(1), CompletionID: "immutable", Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 1, OutputTokens: 1, CachedTokens: &optional}})

	var producers sync.WaitGroup
	for worker := range 8 {
		producers.Add(1)
		go func() {
			defer producers.Done()
			for sequence := range 50 {
				store.Record(usage.Turn{At: time.UnixMilli(int64(sequence + 2)), CompletionID: fmt.Sprintf("worker-%d-%d", worker, sequence), Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 1, OutputTokens: 1}})
			}
		}()
	}
	producers.Wait()
	store.StopAdmission()
	// Calls after cutoff must be prompt and panic-free; none can be sent to a
	// closed channel because the Store never closes its admission queue.
	for range 20 {
		store.Record(usage.Turn{CompletionID: "late", Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 1, OutputTokens: 1}})
	}
	report := closeStore(t, store)
	if report.LateAfterCutoffDrops != 20 || report.QueueFullDrops != 0 || report.RuntimeWriteLosses != 0 || report.FinalFlushLosses != 0 || !report.DriverCleanupCompleted {
		t.Fatalf("Close report = %+v", report)
	}
	db := openExternal(t, path)
	var cached int64
	if err := db.QueryRow(`SELECT native_usage->>'cached_tokens' FROM turn WHERE completion_id='immutable'`).Scan(&cached); err != nil || cached != 7 {
		t.Fatalf("immutable cached_tokens = %d, %v; want submitted value 7", cached, err)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM turn").Scan(&count); err != nil || count != 401 {
		t.Fatalf("rows = %d, %v; want 401 admitted Turns", count, err)
	}
}

func TestStoreCreatesPrivateArtifactsAndRejectsUnsafeDestinations(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix mode contract; Windows is best effort and covered by cross-build")
	}
	t.Run("private under permissive umask", func(t *testing.T) {
		old := setUmask(0)
		defer setUmask(old)
		path := filepath.Join(t.TempDir(), "private", "usage.db")
		store, err := sqlitestore.Open(path, testStoreLogger(io.Discard))
		if err != nil {
			t.Fatal(err)
		}
		store.Record(usage.Turn{At: time.Now(), CompletionID: "sidecars", Model: "m", Transport: usage.TransportBuffered, Usage: usage.OpenAIUsage{InputTokens: 1, OutputTokens: 1}})
		for _, sidecar := range []string{path + "-wal", path + "-shm"} {
			deadline := time.Now().Add(2 * time.Second)
			for {
				info, err := os.Stat(sidecar)
				if err == nil && info.Mode().IsRegular() && filepath.Dir(sidecar) == filepath.Dir(path) {
					break
				}
				if time.Now().After(deadline) {
					t.Errorf("live sidecar %q = %#v, %v; want regular file beside main database", sidecar, info, err)
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		if report := closeStore(t, store); !report.DriverCleanupCompleted {
			t.Fatal(report)
		}
		for artifact, want := range map[string]os.FileMode{filepath.Dir(path): 0o700, path: 0o600} {
			info, err := os.Stat(artifact)
			if err != nil {
				t.Errorf("stat %s: %v", artifact, err)
				continue
			}
			if info.Mode().Perm() != want {
				t.Errorf("%s mode = %v, want %04o", artifact, info.Mode().Perm(), want)
			}
		}
	})

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, parent, path string)
	}{
		{name: "shared parent", setup: func(t *testing.T, parent, _ string) {
			if err := os.Mkdir(parent, 0o777); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "public existing file", setup: func(t *testing.T, parent, path string) {
			if err := os.Mkdir(parent, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("sentinel"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "symlink destination", setup: func(t *testing.T, parent, path string) {
			if err := os.Mkdir(parent, 0o700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(t.TempDir(), "target")
			if err := os.WriteFile(target, []byte("sentinel"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "directory destination", setup: func(t *testing.T, parent, path string) {
			if err := os.Mkdir(parent, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			parent, path := filepath.Join(root, "parent"), filepath.Join(root, "parent", "usage.db")
			tc.setup(t, parent, path)
			before, _ := os.ReadFile(path)
			_, err := sqlitestore.Open(path, testStoreLogger(io.Discard))
			if err == nil {
				t.Fatal("Open succeeded for unsafe destination")
			}
			after, _ := os.ReadFile(path)
			if before != nil && !bytes.Equal(before, after) {
				t.Errorf("destination bytes changed from %q to %q", before, after)
			}
		})
	}
}

func TestStoreFinalAggregateUsesGovernedBoundedLossFields(t *testing.T) {
	var logs bytes.Buffer
	_, store := openStore(t, &logs)
	store.StopAdmission()
	store.Record(usage.Turn{})
	report := closeStore(t, store)
	if report.LateAfterCutoffDrops != 1 {
		t.Fatal(report)
	}
	line := logs.String()
	for _, want := range []string{
		"usage store finalized", logging.QueueFullDropsKey + "=0", logging.EncodeLossesKey + "=0", logging.RuntimeWriteLossesKey + "=0",
		logging.LateAfterCutoffDropsKey + "=1", logging.FinalFlushLossesKey + "=0",
		logging.DriverCleanupCompletedKey + "=true",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("final log missing %q: %s", want, line)
		}
	}
}
