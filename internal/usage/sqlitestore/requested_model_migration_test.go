package sqlitestore_test

import (
	"bytes"
	"database/sql"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/sqlitestore"
)

func assertLegacyUnchanged(t *testing.T, db *sql.DB) func(*sql.DB) {
	t.Helper()
	queries := []string{usageSchemaQuery, "PRAGMA user_version", "SELECT * FROM anthropic_turn ORDER BY id", "SELECT * FROM openai_turn ORDER BY id"}
	before := make([][][]any, len(queries))
	for i, q := range queries {
		before[i] = externalRows(t, db, q)
	}
	return func(after *sql.DB) {
		t.Helper()
		for i, q := range queries {
			if !reflect.DeepEqual(externalRows(t, after, q), before[i]) {
				t.Errorf("%s changed on rollback", q)
			}
		}
	}
}

func externalRows(t *testing.T, db *sql.DB, query string) [][]any {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var result [][]any
	for rows.Next() {
		values := make([]any, len(columns))
		destinations := make([]any, len(columns))
		for i := range values {
			destinations[i] = &values[i]
		}
		if err := rows.Scan(destinations...); err != nil {
			t.Fatal(err)
		}
		result = append(result, values)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

const usageSchemaQuery = `SELECT type,name,tbl_name,sql FROM sqlite_schema ORDER BY type,name`

// Both tables have the same keys, including both int64 extremes. Keep
// completion metadata duplicated but vary counts across chunk boundaries.
func legacyHistory(t *testing.T, version, count int) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private", "usage.db")
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	db := openExternal(t, path)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"001_initial.sql", "002_requested_model.sql", "003_openai_service_tier.sql"}[:version] {
		script, err := os.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		exec(string(script))
	}
	exec(fmt.Sprintf("PRAGMA user_version=%d", version))
	if count == 0 {
		return path, db
	}
	if version == 0 { // No usage tables yet. An unrelated user's row must survive.
		exec("CREATE TABLE unrelated(value TEXT); INSERT INTO unrelated VALUES ('kept')")
		return path, db
	}
	exec(`CREATE TEMP TABLE source AS WITH RECURSIVE nums(n) AS (VALUES(0) UNION ALL SELECT n+1 FROM nums WHERE n+1<?)
		SELECT n,CASE n WHEN 0 THEN -9223372036854775808 WHEN ?-1 THEN 9223372036854775807 ELSE n-2 END AS id FROM nums`, count, count)
	exec(`INSERT INTO anthropic_turn(id,at_ms,request_id,message_id,turn_index,model,transport,input_tokens,output_tokens,cache_creation_input_tokens,cache_read_input_tokens,ephemeral_5m_input_tokens,ephemeral_1h_input_tokens,thinking_tokens)
		SELECT id,n*2,'req','duplicate',7,'雪','sse',n,9223372036854775807,0,NULL,3,4,5 FROM source;
		INSERT INTO openai_turn(id,at_ms,request_id,response_id,turn_index,model,transport,input_tokens,output_tokens,cached_tokens,cache_write_tokens,reasoning_tokens,total_tokens)
		SELECT id,n*2+1,'req','duplicate',7,'雪','buffered',9223372036854775807,n,NULL,0,4,9223372036854775807 FROM source`)
	if version >= 2 {
		for _, table := range []string{"anthropic_turn", "openai_turn"} {
			exec("UPDATE "+table+" SET requested_model=CASE (at_ms/2)%3 WHEN 1 THEN '' WHEN 2 THEN ? END", "ask\x00雪")
		}
	}
	if version >= 3 {
		exec(`UPDATE openai_turn SET service_tier=CASE (at_ms/2)%5 WHEN 1 THEN '' WHEN 2 THEN 'priority' WHEN 3 THEN ? WHEN 4 THEN '雪' END`, "control\x00byte")
	}
	return path, db
}

func openAndClose(t *testing.T, path string) {
	t.Helper()
	store, err := sqlitestore.Open(path, testStoreLogger(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	if result := closeStore(t, store); !result.DriverCleanupCompleted {
		t.Fatal(result)
	}
}

func TestStoreUpgradesHistoryToV4(t *testing.T) {
	fresh := stored(t)
	schema := externalRows(t, openExternal(t, fresh), usageSchemaQuery)
	for version := range 4 {
		for _, count := range []int{0, 1031} {
			t.Run(fmt.Sprintf("v%d/rows-%d", version, count), func(t *testing.T) {
				path, db := legacyHistory(t, version, count)
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				openAndClose(t, path)
				openAndClose(t, path)
				db = openExternal(t, path)
				if version == 0 && count > 0 {
					if got := externalRows(t, db, "SELECT * FROM unrelated"); !reflect.DeepEqual(got, [][]any{{"kept"}}) {
						t.Fatal(got)
					}
					if _, err := db.Exec("DROP TABLE unrelated"); err != nil {
						t.Fatal(err)
					}
				}
				if got := externalRows(t, db, usageSchemaQuery); !reflect.DeepEqual(got, schema) {
					t.Fatalf("schema differs from fresh: %v", got)
				}
				if got := externalRows(t, db, "PRAGMA user_version"); !reflect.DeepEqual(got, [][]any{{int64(4)}}) {
					t.Fatal(got)
				}
				if version == 0 {
					count = 0
				}
				metadata := externalRows(t, db, `SELECT request_id,completion_id,turn_index,requested_model,at_ms FROM turn ORDER BY id`)
				if len(metadata) != 2*count {
					t.Fatalf("got %d rows, want %d", len(metadata), 2*count)
				}
				for i, row := range metadata {
					n := i % count
					var requested any
					if version >= 2 {
						requested = []any{nil, "", "ask\x00雪"}[n%3]
					}
					want := []any{"req", "duplicate", int64(7), requested, int64(2*n + i/count)}
					if !reflect.DeepEqual(row, want) {
						t.Fatalf("row %d: %#v want %#v", i, row, want)
					}
				}
				seen := int64(0)
				err := sqlitestore.NewReader(path).Scan(t.Context(), report.HistoryScan{EndMS: math.MaxInt64}, func(row report.StoredTurn) error {
					n := seen / 2
					want := report.StoredTurn{AtMS: seen, Model: "雪", Transport: usage.TransportSSE, Usage: usage.MessagesUsage{InputTokens: n, OutputTokens: math.MaxInt64, CacheCreationInputTokens: ptr(0), Ephemeral5mInputTokens: ptr(3), Ephemeral1hInputTokens: ptr(4), ThinkingTokens: ptr(5)}}
					if seen%2 != 0 {
						want.Transport = usage.TransportBuffered
						want.Usage = usage.ResponsesUsage{InputTokens: math.MaxInt64, OutputTokens: n, CacheWriteTokens: ptr(0), ReasoningTokens: ptr(4), TotalTokens: ptr(math.MaxInt64)}
						if version >= 3 {
							want.Evidence.ServiceTier = []*string{nil, textPtr(""), textPtr("priority"), textPtr("control\x00byte"), textPtr("雪")}[n%5]
						}
					}
					if !reflect.DeepEqual(row, want) {
						return fmt.Errorf("row %d: %#v want %#v", seen, row, want)
					}
					seen++
					return nil
				})
				if err != nil || seen != int64(2*count) {
					t.Fatalf("Scan: %d rows: %v", seen, err)
				}
			})
		}
	}
}

func TestStorePendingMigrationFailureRollsBackAllChanges(t *testing.T) {
	tests := []struct {
		name, conflictingDDL, wantMigration string
	}{
		{
			name: "migration 2 conflict rolls back its first ALTER",
			conflictingDDL: `ALTER TABLE openai_turn ADD COLUMN requested_model TEXT;
				UPDATE openai_turn SET requested_model='sentinel'`,
			wantMigration: "migration 2",
		},
		{
			name: "migration 3 conflict rolls back earlier pending migration 2",
			conflictingDDL: `ALTER TABLE openai_turn ADD COLUMN service_tier TEXT;
				UPDATE openai_turn SET service_tier='sentinel'`,
			wantMigration: "migration 3",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path, db := legacyHistory(t, 1, 3)
			if _, err := db.Exec(tc.conflictingDDL); err != nil {
				t.Fatal(err)
			}
			unchanged := assertLegacyUnchanged(t, db)
			_ = db.Close()

			store, err := sqlitestore.Open(path, testStoreLogger(io.Discard))
			if err == nil {
				closeStore(t, store)
				t.Fatal("Open accepted conflicting pending migration")
			}
			if !strings.Contains(err.Error(), tc.wantMigration) {
				t.Fatalf("Open = %v, want %s failure", err, tc.wantMigration)
			}
			db = openExternal(t, path)
			unchanged(db)
		})
	}
}

func TestStoreRefusesUnsupportedVersionsWithoutChangingFile(t *testing.T) {
	for _, version := range []int{-1, 5} {
		for _, mode := range []string{"delete", "wal-closed", "wal-reader", "wal-recovery"} {
			t.Run(fmt.Sprintf("%d/%s", version, mode), func(t *testing.T) {
				path, db := legacyHistory(t, 3, 10)
				if mode != "delete" {
					if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version=%d", version)); err != nil {
					t.Fatal(err)
				}
				switch mode {
				case "wal-reader":
					reader := openExternal(t, sqlitestore.LiteralFileURL(path).String()+"?mode=ro")
					if _, err := reader.Exec("BEGIN; SELECT * FROM openai_turn"); err != nil {
						t.Fatal(err)
					}
				case "wal-recovery":
					// Copy a quiescent committed main/WAL pair, omitting the transient
					// shared-memory index just as after an unclean exit.
					clone := path + ".copy"
					for _, suffix := range []string{"", "-wal"} {
						if err := os.WriteFile(clone+suffix, readFixture(t, path+suffix), 0600); err != nil {
							t.Fatal(err)
						}
					}
					path = clone
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				before := readFixture(t, path)
				var wal []byte
				if mode == "wal-reader" || mode == "wal-recovery" {
					wal = readFixture(t, path+"-wal")
				}
				store, err := sqlitestore.Open(path, testStoreLogger(io.Discard))
				if err == nil {
					closeStore(t, store)
					t.Fatal("unexpected upgrade")
				}
				if !strings.Contains(err.Error(), fmt.Sprintf("version %d", version)) {
					t.Fatal(err)
				}
				if !bytes.Equal(before, readFixture(t, path)) {
					t.Error("changed main file on refusal")
				}
				if wal != nil && !bytes.Equal(wal, readFixture(t, path+"-wal")) {
					t.Error("changed WAL on refusal")
				}
			})
		}
	}
}

func readFixture(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		t.Fatalf("read %s: %d bytes, %v", path, len(b), err)
	}
	return b
}

func TestStoreRejectsNonUTF8BeforeLegacyCopy(t *testing.T) {
	path, db := legacyHistory(t, 0, 0)
	initial, err := os.ReadFile("migrations/001_initial.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA encoding='UTF-16le';" + string(initial) + `INSERT INTO anthropic_turn(at_ms,request_id,message_id,turn_index,model,transport,input_tokens,output_tokens)
		VALUES(0,'','',0,'雪','buffered',1,2); PRAGMA user_version=1`); err != nil {
		t.Fatal(err)
	}
	before := externalRows(t, db, usageSchemaQuery)
	store, err := sqlitestore.Open(path, testStoreLogger(io.Discard))
	if store != nil {
		closeStore(t, store)
	}
	if err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("Open=%v", err)
	}
	if !reflect.DeepEqual(externalRows(t, db, usageSchemaQuery), before) || !reflect.DeepEqual(externalRows(t, db, "SELECT model FROM anthropic_turn"), [][]any{{"雪"}}) {
		t.Fatal("modified non-UTF8 history")
	}
}

func TestStoreRejectsAnomalousHistory(t *testing.T) {
	for _, statement := range []string{
		"UPDATE anthropic_turn SET turn_index=-1", "UPDATE openai_turn SET transport='websocket',requested_model=''",
		"UPDATE anthropic_turn SET thinking_tokens=-1", "UPDATE openai_turn SET input_tokens=-1",
		"UPDATE anthropic_turn SET model=CAST(x'ff' AS TEXT)", "UPDATE openai_turn SET service_tier=CAST(x'ff' AS TEXT)",
		"UPDATE anthropic_turn SET requested_model=CAST(x'ff' AS TEXT)", "CREATE TABLE turn(conflict TEXT)",
	} {
		t.Run(statement, func(t *testing.T) {
			path, db := legacyHistory(t, 3, 10)
			if _, err := db.Exec(statement); err != nil {
				t.Fatal(err)
			}
			unchanged := assertLegacyUnchanged(t, db)
			store, err := sqlitestore.Open(path, testStoreLogger(io.Discard))
			if err == nil {
				closeStore(t, store)
				t.Fatal("accepted anomalous history")
			}
			if !strings.Contains(err.Error(), "migration 4") {
				t.Fatal(err)
			}
			unchanged(db)
		})
	}
}
