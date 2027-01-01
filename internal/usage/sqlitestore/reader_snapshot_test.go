package sqlitestore_test

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/ningw42/copilotd/internal/logging"
	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/sqlitestore"
)

func TestQueryBothProtocolsShareOneCommittedSnapshot(t *testing.T) {
	var turns []usage.Turn
	for range 256 {
		turns = append(turns,
			turn("2026-09-01T00:00:00Z", "same-model", usage.MessagesUsage{InputTokens: 12, OutputTokens: 9}),
			turn("2026-09-01T00:00:00Z", "same-model", usage.ResponsesUsage{InputTokens: 8012, OutputTokens: 9}))
	}
	path := stored(t, turns...)
	writer, err := sql.Open("sqlite", sqlitestore.LiteralFileURL(path).String())
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	writer.SetMaxOpenConns(1)
	if _, err = writer.Exec("PRAGMA busy_timeout=73; PRAGMA synchronous=NORMAL"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready, done := make(chan struct{}), make(chan error, 1)
	var commits atomic.Int64
	go func() {
		var writeErr error
		defer func() { done <- writeErr }()
		for revision := 0; ctx.Err() == nil; revision++ {
			messagesInput, responsesInput := 24, 16024
			if revision%2 != 0 {
				messagesInput, responsesInput = 12, 8012
			}
			// Stop between transactions rather than canceling a SQL operation:
			// this fixture observes the same writer connection's pragmas below.
			_, err := writer.Exec(`UPDATE turn SET native_usage=json_set(native_usage,'$.input_tokens',
			CASE protocol WHEN 'messages' THEN ? WHEN 'responses' THEN ? END)
			WHERE protocol IN ('messages','responses')`, messagesInput, responsesInput)
			if err != nil {
				writeErr = err
				if revision == 0 {
					close(ready)
				}
				return
			}
			commits.Add(1)
			if revision == 0 {
				close(ready)
			}
		}
	}()
	joined := false
	defer func() {
		if !joined {
			cancel()
			<-done
		}
	}()
	<-ready
	reporter := newReporter(t, path)
	q := selection()
	q.Protocol = "all"
	overlapped := false
	for range 20 {
		before := commits.Load()
		got, err := reporter.Query(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		overlapped = overlapped || commits.Load() > before
		if len(got.Rows) != 1 || len(got.Models) != 1 {
			t.Fatalf("snapshot groups: %+v", got)
		}
		messagesInput, responsesInput := *got.Total.ByProtocol["messages"].Usage["input_tokens"].Sum, *got.Total.ByProtocol["responses"].Usage["input_tokens"].Sum
		// Only these two states can be committed. A read begun for each
		// Protocol independently can mix them into an impossible pair.
		if !(messagesInput == 3072 && responsesInput == 2051072 || messagesInput == 6144 && responsesInput == 4102144) {
			t.Fatalf("mixed committed snapshots: Messages=%d Responses=%d", messagesInput, responsesInput)
		}
		for _, a := range []report.Aggregate{got.Total, got.Models[0].Aggregate, got.Rows[0].Aggregate, got.Buckets[0].Total} {
			assertNativeCounts(t, a, 256, 2304, map[usage.Protocol]int64{"messages": messagesInput, "responses": responsesInput})
		}
	}
	cancel()
	writeErr := <-done
	joined = true
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	if !overlapped {
		t.Fatal("fixture did not commit during a report; snapshot evidence is inconclusive")
	}
	// Observe the real driver's writer connection, not a report-internal SQL
	// hook: read-only reports must not alter its connection-local pragmas/WAL.
	var journal string
	var busy, synchronous, queryOnly int
	if err := writer.QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil {
		t.Fatal(err)
	}
	if err := writer.QueryRow("PRAGMA busy_timeout").Scan(&busy); err != nil {
		t.Fatal(err)
	}
	if err := writer.QueryRow("PRAGMA synchronous").Scan(&synchronous); err != nil {
		t.Fatal(err)
	}
	if err := writer.QueryRow("PRAGMA query_only").Scan(&queryOnly); err != nil {
		t.Fatal(err)
	}
	if journal != "wal" || busy != 73 || synchronous != 1 || queryOnly != 0 {
		t.Fatalf("writer pragmas changed: %q %d %d %d", journal, busy, synchronous, queryOnly)
	}
	if _, err := writer.Exec("BEGIN IMMEDIATE; ROLLBACK"); err != nil {
		t.Fatalf("report retained writer-blocking resources: %v", err)
	}
	t.Logf("%d atomic two-Protocol commits; commits overlapped reporting without mixed snapshots", commits.Load())
}

func TestQueryReadsCommittedHistoryWithoutFlushingOrRetainingWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "usage.db")
	writer, err := sqlitestore.Open(path, logging.ForComponent(slog.New(slog.NewTextHandler(io.Discard, nil)), "internal/usage/sqlitestore"))
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close(context.Background())
	reporter := newReporter(t, path)
	before, err := reporter.Query(context.Background(), selection())
	if err != nil {
		t.Fatal(err)
	}
	writer.Record(turn("2026-09-01T00:00:00Z", "committed", usage.ResponsesUsage{InputTokens: 7, OutputTokens: 2}))
	// Do not request a report flush. Only the writer's own finalization commits
	// the queued fixture, after which the same reader sees the persisted history.
	writer.Close(context.Background())
	after, err := reporter.Query(context.Background(), selection())
	if err != nil {
		t.Fatal(err)
	}
	if before.Total.Turns != 0 || after.Total.Turns != 1 || *after.Total.Usage.Input.Sum != 7 {
		t.Fatalf("independent reports: before=%+v after=%+v", before, after)
	}
	db, err := sql.Open("sqlite", sqlitestore.LiteralFileURL(path).String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec("UPDATE turn SET native_usage=json_set(native_usage,'$.input_tokens',99) WHERE protocol='responses'"); err != nil {
		t.Fatal(err)
	}
	during, err := reporter.Query(context.Background(), selection())
	if err != nil {
		t.Fatal(err)
	}
	if *during.Total.Usage.Input.Sum != 7 {
		t.Fatal("uncommitted observation escaped")
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if *after.Total.Usage.Input.Sum != 7 {
		t.Fatal("later write mutated independent report")
	}
}

func TestQueryRejectsUTF16SchemaWithoutMigration(t *testing.T) {
	_, err := newReporter(t, utf16CurrentSchema(t)).Query(context.Background(), selection())
	if err == nil {
		t.Fatal("accepted incompatible text encoding")
	}
}

// utf16CurrentSchema builds an empty UTF-16le database at the current writer
// schema version, so the reader's encoding comparison is the only reason to
// reject it. The writer's own migrations create the schema.
func utf16CurrentSchema(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "utf16.db")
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
	if _, err = conn.ExecContext(context.Background(), "PRAGMA encoding='UTF-16le'"); err != nil {
		t.Fatal(err)
	}
	if err = sqlitestore.CreateCurrentSchema(context.Background(), conn); err != nil {
		t.Fatal(err)
	}
	if err = conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := sql.Open("sqlite", sqlitestore.LiteralFileURL(path).String())
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var encoding string
	var version int
	if err = reopened.QueryRow("PRAGMA encoding").Scan(&encoding); err != nil {
		t.Fatal(err)
	}
	if err = reopened.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if encoding != "UTF-16le" || version != sqlitestore.SchemaVersion() {
		t.Fatalf("fixture encoding=%s version=%d, want UTF-16le version %d", encoding, version, sqlitestore.SchemaVersion())
	}
	return path
}
