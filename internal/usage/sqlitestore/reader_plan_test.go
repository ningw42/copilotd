package sqlitestore

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/report"
)

// Exercise the actual statement: sorting would delay the first visit.
func TestHistoryReaderStreamsTurnIndexWithoutSorting(t *testing.T) {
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
	for _, scan := range []report.HistoryScan{{}, {Model: &model}, {Protocol: usage.ProtocolResponses}, {Protocol: usage.ProtocolMessages, Model: &model}} {
		scan.EndMS = 20
		query, args := historyQuery(scan)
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
		if strings.Contains(details, "TEMP B-TREE") || strings.Count(details, "USING INDEX turn_at") != 1 {
			t.Fatalf("expected indexed chronological stream, got %s", details)
		}
	}
}
