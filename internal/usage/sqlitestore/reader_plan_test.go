package sqlitestore

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ningw42/copilotd/internal/usage/report"
)

// Exercise the actual compound statement against the pinned driver. Sorting
// after concatenating the tables would buffer history before the first visit.
func TestHistoryReaderMergesTimestampIndexesWithoutSorting(t *testing.T) {
	db, err := sql.Open("sqlite", sqliteFileURL(filepath.Join(t.TempDir(), "plan.db")).String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := CreateCurrentSchema(t.Context(), conn); err != nil {
		t.Fatal(err)
	}
	model := "exact"
	for _, filter := range []*string{nil, &model} {
		query, args := historyQuery(report.HistoryScan{EndMS: 20, Model: filter})
		rows, err := conn.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		details := strings.Join(plan, "\n")
		t.Log(details)
		if strings.Contains(details, "TEMP B-TREE") || !strings.Contains(details, "USING INDEX anthropic_turn_at") || !strings.Contains(details, "USING INDEX openai_turn_at") {
			t.Fatalf("expected indexed chronological stream, got %s", details)
		}
	}
}
