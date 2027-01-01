package sqlitestore_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/usage/sqlitestore"
)

func TestCreateCurrentSchemaMatchesWriterSchemaOnACallerConfiguredConnection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fixture.db")
	db := openExternal(t, path)
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA encoding='UTF-16le'"); err != nil {
		t.Fatal(err)
	}
	if err := sqlitestore.CreateCurrentSchema(ctx, conn); err != nil {
		t.Fatalf("CreateCurrentSchema: %v", err)
	}
	// A second call finds nothing pending, and each call ends its transaction.
	if err := sqlitestore.CreateCurrentSchema(ctx, conn); err != nil {
		t.Fatalf("repeated CreateCurrentSchema: %v", err)
	}
	assertNoOpenTransaction(t, conn)
	var encoding string
	if err := conn.QueryRowContext(ctx, "PRAGMA encoding").Scan(&encoding); err != nil || encoding != "UTF-16le" {
		t.Errorf("encoding = %q, %v; want the caller's UTF-16le", encoding, err)
	}

	freshPath, fresh := openStore(t, io.Discard)
	if report := closeStore(t, fresh); !report.DriverCleanupCompleted {
		t.Fatal(report)
	}
	freshDB := openExternal(t, freshPath)
	for _, query := range []string{"PRAGMA user_version", usageSchemaQuery} {
		if got, want := externalRows(t, db, query), externalRows(t, freshDB, query); !reflect.DeepEqual(got, want) {
			t.Errorf("fixture/writer %s differ: %#v / %#v", query, got, want)
		}
	}
	if got := externalRows(t, db, "PRAGMA user_version"); !reflect.DeepEqual(got, [][]any{{int64(sqlitestore.SchemaVersion())}}) {
		t.Errorf("fixture version = %v, want %d", got, sqlitestore.SchemaVersion())
	}
}

func TestCreateCurrentSchemaRollsBackAFailedMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conflict.db")
	db := openExternal(t, path)
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `CREATE TABLE openai_turn (sentinel TEXT) STRICT`); err != nil {
		t.Fatal(err)
	}
	if err := sqlitestore.CreateCurrentSchema(ctx, conn); err == nil || !strings.Contains(err.Error(), "migration 1") {
		t.Fatalf("CreateCurrentSchema error = %v, want migration failure", err)
	}
	assertNoOpenTransaction(t, conn)
	if got := externalRows(t, db, "PRAGMA user_version"); !reflect.DeepEqual(got, [][]any{{int64(0)}}) {
		t.Errorf("user_version = %v, want rollback to 0", got)
	}
	if got := externalRows(t, db, `SELECT name FROM sqlite_schema WHERE type='table' ORDER BY name`); !reflect.DeepEqual(got, [][]any{{"openai_turn"}}) {
		t.Errorf("tables = %v, want only the conflicting table", got)
	}

	future := sqlitestore.SchemaVersion() + 1
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", future)); err != nil {
		t.Fatal(err)
	}
	if err := sqlitestore.CreateCurrentSchema(ctx, conn); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("schema version %d", future)) {
		t.Fatalf("future-version CreateCurrentSchema error = %v", err)
	}
	assertNoOpenTransaction(t, conn)
}

func TestCreateCurrentSchemaLeavesACallersOpenTransactionUntouched(t *testing.T) {
	for _, tc := range []struct {
		name     string
		canceled bool
	}{
		{name: "live context"},
		{name: "canceled context", canceled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "caller.db")
			db := openExternal(t, path)
			ctx := context.Background()
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			for _, statement := range []string{"BEGIN", "CREATE TABLE caller_owned (value INTEGER)", "INSERT INTO caller_owned VALUES (17)"} {
				if _, err := conn.ExecContext(ctx, statement); err != nil {
					t.Fatal(err)
				}
			}
			callCtx := ctx
			if tc.canceled {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				callCtx = canceled
			}
			err = sqlitestore.CreateCurrentSchema(callCtx, conn)
			if err == nil {
				t.Fatal("CreateCurrentSchema inside a caller transaction succeeded, want failure")
			}
			if tc.canceled && !errors.Is(err, context.Canceled) {
				t.Errorf("CreateCurrentSchema error = %v, want cancellation", err)
			}
			if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
				t.Fatalf("caller transaction was ended by CreateCurrentSchema: %v", err)
			}
			if got := externalRows(t, db, `SELECT name FROM sqlite_schema WHERE type='table' ORDER BY name`); !reflect.DeepEqual(got, [][]any{{"caller_owned"}}) {
				t.Errorf("tables = %v, want only the caller's committed table", got)
			}
			if got := externalRows(t, db, "SELECT value FROM caller_owned"); !reflect.DeepEqual(got, [][]any{{int64(17)}}) {
				t.Errorf("caller rows = %v, want the committed value 17", got)
			}
		})
	}
}

func TestCreateCurrentSchemaCancellationLeavesNoTransactionOrSchema(t *testing.T) {
	t.Run("canceled before the call", func(t *testing.T) {
		db := openExternal(t, filepath.Join(t.TempDir(), "canceled.db"))
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := sqlitestore.CreateCurrentSchema(ctx, conn); !errors.Is(err, context.Canceled) {
			t.Fatalf("CreateCurrentSchema error = %v, want cancellation", err)
		}
		assertNoOpenTransaction(t, conn)
		assertNoUsageSchema(t, db)
	})

	t.Run("deadline while waiting for the write lock", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "contended.db")
		db := openExternal(t, path)
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := conn.ExecContext(context.Background(), "PRAGMA busy_timeout=500"); err != nil {
			t.Fatal(err)
		}
		// Another connection holds the write lock that BEGIN IMMEDIATE needs.
		blocker, err := openExternal(t, path).Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer blocker.Close()
		for _, statement := range []string{"BEGIN IMMEDIATE", "CREATE TABLE blocker_owned (value INTEGER)"} {
			if _, err := blocker.ExecContext(context.Background(), statement); err != nil {
				t.Fatal(err)
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		// The driver may report the deadline or the busy timeout, whichever it
		// observes first; either way acquisition failed.
		if err := sqlitestore.CreateCurrentSchema(ctx, conn); err == nil {
			t.Fatal("CreateCurrentSchema acquired a lock held by another connection")
		}
		assertNoOpenTransaction(t, conn)
		if _, err := blocker.ExecContext(context.Background(), "COMMIT"); err != nil {
			t.Fatalf("other connection's transaction was disturbed: %v", err)
		}
		if got := externalRows(t, db, `SELECT name FROM sqlite_schema WHERE type='table' ORDER BY name`); !reflect.DeepEqual(got, [][]any{{"blocker_owned"}}) {
			t.Errorf("tables = %v, want only the other connection's table", got)
		}
		if got := externalRows(t, db, "PRAGMA user_version"); !reflect.DeepEqual(got, [][]any{{int64(0)}}) {
			t.Errorf("user_version = %v, want 0", got)
		}
	})
}

func assertNoUsageSchema(t *testing.T, db *sql.DB) {
	t.Helper()
	if got := externalRows(t, db, "SELECT count(*) FROM sqlite_schema"); !reflect.DeepEqual(got, [][]any{{int64(0)}}) {
		t.Errorf("schema objects = %v, want none", got)
	}
	if got := externalRows(t, db, "PRAGMA user_version"); !reflect.DeepEqual(got, [][]any{{int64(0)}}) {
		t.Errorf("user_version = %v, want 0", got)
	}
}

func assertNoOpenTransaction(t *testing.T, conn *sql.Conn) {
	t.Helper()
	if _, err := conn.ExecContext(context.Background(), "BEGIN"); err != nil {
		t.Fatalf("connection is still inside a transaction: %v", err)
	}
	if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
}
