package sqlitestore_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/usage/sqlitestore"
	"modernc.org/sqlite"
)

// A private connector forwards to the pinned driver. Intercept statement
// boundaries on this connection only; never add failpoints to production.
type migrationConnector struct {
	driver.Connector
	before func(driver.ExecerContext, string) error
}

func (m migrationConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := m.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &migrationConn{conn, m}, nil
}

type migrationConn struct {
	driver.Conn
	migrationConnector
}

func (m migrationConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	conn := m.Conn.(driver.ExecerContext)
	if err := m.before(conn, q); err != nil {
		return nil, err
	}
	return conn.ExecContext(ctx, q, args)
}

func (m migrationConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if err := m.before(m.Conn.(driver.ExecerContext), q); err != nil {
		return nil, err
	}
	return m.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}

func openIntercepted(ctx context.Context, path string, before func(driver.ExecerContext, string) error) (*sqlitestore.Store, error) {
	open := func(_, dsn string) (*sql.DB, error) {
		connector, err := sqlite.NewConnector(dsn)
		if err != nil {
			return nil, err
		}
		return sql.OpenDB(migrationConnector{connector, before}), nil
	}
	return sqlitestore.OpenWithDriverForTest(ctx, path, testStoreLogger(io.Discard), open, time.Second)
}

func TestStoreMigrationRollbackAndCleanRetry(t *testing.T) {
	const rows = 270
	failure := errors.New("injected failure")
	atInsert := func(n int) func(string, int) bool {
		return func(q string, inserts int) bool { return strings.HasPrefix(q, "INSERT INTO turn") && inserts == n }
	}
	beforeVerification := func(q string, _ int) bool { return strings.HasPrefix(q, "SELECT count(*) FILTER") }
	for _, tc := range []struct {
		name       string
		at         func(q string, inserts int) bool
		corrupt    string
		want       error
		diagnostic string
	}{
		{"Messages copy", atInsert(10), "", failure, ""},
		{"between copies", func(q string, n int) bool { return n == rows && strings.Contains(q, "FROM openai_turn") }, "", context.Canceled, ""},
		{"Responses copy", atInsert(rows + 10), "", failure, ""},
		{"verification", func(q string, _ int) bool {
			return strings.Contains(q, "FROM turn WHERE protocol=") && strings.Contains(q, "id>?")
		}, "", context.Canceled, ""},
		{"after drops", func(q string, _ int) bool { return q == "PRAGMA user_version=4" }, "", context.Canceled, ""},
		{"wrong count", beforeVerification, "DELETE FROM turn WHERE id=1", nil, "expected"},
		{"wrong Protocol, same total", beforeVerification, "UPDATE turn SET protocol='future' WHERE id=1", nil, "expected"},
		{"extra Protocol, same legacy counts", beforeVerification, `INSERT INTO turn
			(at_ms,protocol,transport,request_id,completion_id,turn_index,model,native_usage)
			VALUES(0,'future','sse','','',0,'','{}')`, nil, "expected"},
		// A count-only verification would miss these corruptions.
		{"wrong metadata", beforeVerification, "UPDATE turn SET requested_model='' WHERE id=1", nil, "round-trip mismatch"},
		{"wrong usage", beforeVerification, "UPDATE turn SET native_usage=json_remove(native_usage,'$.cache_creation_input_tokens') WHERE id=1", nil, "round-trip mismatch"},
		{"wrong evidence", beforeVerification, "UPDATE turn SET evidence=NULL WHERE id=273", nil, "round-trip mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, db := legacyHistory(t, 3, rows)
			if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
				t.Fatal(err)
			}
			unchanged := assertLegacyUnchanged(t, db)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			inserts := 0
			injected := false
			store, err := openIntercepted(ctx, path, func(conn driver.ExecerContext, q string) error {
				if injected {
					return nil
				}
				if strings.HasPrefix(q, "INSERT INTO turn") {
					inserts++
				}
				if !tc.at(q, inserts) {
					return nil
				}
				injected = true
				if tc.corrupt != "" {
					_, err := conn.ExecContext(ctx, tc.corrupt, nil)
					return err
				}
				if tc.want == context.Canceled {
					cancel()
					return nil
				}
				return failure
			})
			if store != nil {
				closeStore(t, store)
			}
			if !injected || err == nil {
				t.Fatalf("injected=%v inserts=%d err=%v", injected, inserts, err)
			}
			if tc.want != nil && !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Fatal(err)
			}
			unchanged(db)
			openAndClose(t, path)
			checkMigratedCounts(t, db, rows)
		})
	}
}

func checkMigratedCounts(t *testing.T, db *sql.DB, rows int64) {
	t.Helper()
	got := externalRows(t, db, "SELECT protocol,count(*),count(DISTINCT at_ms) FROM turn GROUP BY protocol ORDER BY protocol")
	if !reflect.DeepEqual(got, [][]any{{"messages", rows, rows}, {"responses", rows, rows}}) {
		t.Fatalf("lost or double-counted rows: %v", got)
	}
}

func TestStoreConcurrentV3OpenersMigrateOnce(t *testing.T) {
	path, db := legacyHistory(t, 3, 1031)
	var migrations atomic.Int32
	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			store, err := openIntercepted(t.Context(), path, func(_ driver.ExecerContext, q string) error {
				if strings.Contains(q, "CREATE TABLE turn (") {
					migrations.Add(1)
				}
				return nil
			})
			if store != nil {
				if got := store.Close(t.Context()); !got.DriverCleanupCompleted {
					err = fmt.Errorf("close: %+v", got)
				}
			}
			results <- err
		}()
	}
	close(start)
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if got := migrations.Load(); got != 1 {
		t.Fatalf("migration executions=%d", got)
	}
	checkMigratedCounts(t, db, 1031)
}

func TestStoreAcquiredMigrationOutlivesContentionBudget(t *testing.T) {
	t.Parallel()
	path, db := legacyHistory(t, 3, 2)
	paused := false
	store, err := openIntercepted(t.Context(), path, func(_ driver.ExecerContext, q string) error {
		if !paused && strings.HasPrefix(q, "INSERT INTO turn") {
			paused = true
			time.Sleep(5100 * time.Millisecond)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if result := closeStore(t, store); !paused || !result.DriverCleanupCompleted {
		t.Fatalf("paused=%t result=%+v", paused, result)
	}
	checkMigratedCounts(t, db, 2)
}
