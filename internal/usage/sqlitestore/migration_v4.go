package sqlitestore

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"strings"

	"github.com/ningw42/copilotd/internal/usage"
)

// The SQL migration creates only the destination. Defer indexing and dropping
// the sources until both copies have been independently read back and verified.
func backfillV4(ctx context.Context, conn *sql.Conn) error {
	// These are the source tables frozen in v3, not the set of metered
	// Protocols. A newly registered Protocol has no legacy table to copy.
	sources := []legacySource{
		legacy("anthropic_turn", "message_id", "NULL", usage.ProtocolMessages),
		legacy("openai_turn", "response_id", "service_tier", usage.ProtocolResponses),
	}
	for _, source := range sources {
		if err := source.copy(ctx, conn); err != nil {
			return fmt.Errorf("copy %s: %w", source.table, err)
		}
	}
	if err := verifyCopyCounts(ctx, conn, sources); err != nil {
		return err
	}
	for _, source := range sources {
		if err := source.verify(ctx, conn); err != nil {
			return fmt.Errorf("verify %s: %w", source.table, err)
		}
	}
	_, err := conn.ExecContext(ctx, `CREATE INDEX turn_at ON turn(at_ms);
		DROP TABLE anthropic_turn;
		DROP TABLE openai_turn;`)
	return err
}

// Count the unindexed destination once. Per-source counts catch misplaced
// Turns; the unfiltered count also catches unexpected Protocols.
func verifyCopyCounts(ctx context.Context, conn *sql.Conn, sources []legacySource) error {
	var columns []string
	var args, dest []any
	counts := make([]struct{ copied, original int64 }, len(sources))
	for i, source := range sources {
		columns = append(columns, "count(*) FILTER (WHERE protocol=?)", "(SELECT count(*) FROM "+source.table+")")
		args = append(args, source.protocol)
		dest = append(dest, &counts[i].copied, &counts[i].original)
	}
	var total, expected int64
	query := "SELECT " + strings.Join(columns, ", ") + ", count(*) FROM turn"
	if err := conn.QueryRowContext(ctx, query, args...).Scan(append(dest, &total)...); err != nil {
		return fmt.Errorf("count copied Turns: %w", err)
	}
	for i, count := range counts {
		if count.copied != count.original {
			return fmt.Errorf("copied %d Turns from %s, expected %d", count.copied, sources[i].table, count.original)
		}
		expected += count.original
	}
	if total != expected {
		return fmt.Errorf("copied %d Turns, expected %d", total, expected)
	}
	return nil
}

type legacySource struct {
	table      string
	protocol   usage.Protocol
	selectRows string
	scan       func(*sql.Rows, *int64) (unencodedTurn, error)
}

func legacy(table, completion, tier string, protocol usage.Protocol) legacySource {
	spec, ok := usage.LookupProtocol(protocol)
	if !ok {
		panic("unregistered legacy Protocol: " + protocol)
	}
	columns := make([]string, spec.CountLen())
	for i, count := range spec.Counts() {
		columns[i] = count.Name
	}
	return legacySource{
		table: table, protocol: protocol,
		selectRows: "SELECT id,at_ms,transport,request_id," + completion + ",turn_index,model,requested_model," + tier + "," + strings.Join(columns, ",") + " FROM " + table,
		scan: func(rows *sql.Rows, id *int64) (unencodedTurn, error) {
			var row unencodedTurn
			args := []any{id, &row.atMS, &row.transport, &row.requestID, &row.completionID, &row.turnIndex, &row.model, &row.requested, &row.evidence.ServiceTier}
			values := make([]*int64, spec.CountLen())
			for i := range values {
				args = append(args, &values[i])
			}
			if err := rows.Scan(args...); err != nil {
				return row, err
			}
			var err error
			row.native, err = spec.Decode(values)
			return row, err
		},
	}
}

// A nil cursor, not a sentinel integer, includes even MinInt64 on page one.
// Each page owns its data; rows close before another statement uses conn.
const migrationPageSize = 256

type migrationPage struct {
	query    string
	protocol usage.Protocol // only for the destination
	scan     func(*sql.Rows, *int64) (unencodedTurn, error)
	after    *int64
}

func (p *migrationPage) next(ctx context.Context, conn *sql.Conn) ([]unencodedTurn, error) {
	query := p.query
	var args []any
	var conditions []string
	if p.protocol != "" {
		conditions = append(conditions, "protocol=?")
		args = append(args, p.protocol)
	}
	if p.after != nil {
		conditions = append(conditions, "id>?")
		args = append(args, *p.after)
	}
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	query += " ORDER BY id ASC LIMIT ?"
	rows, err := conn.QueryContext(ctx, query, append(args, migrationPageSize)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var page []unencodedTurn
	var id int64
	for rows.Next() {
		row, err := p.scan(rows, &id)
		if err != nil {
			return nil, fmt.Errorf("row id %d: %w", id, err)
		}
		page = append(page, row)
	}
	p.after = &id
	return page, rows.Err()
}

func (s legacySource) copy(ctx context.Context, conn *sql.Conn) error {
	var encoder turnEncoder
	source := migrationPage{query: s.selectRows, scan: s.scan}
	var copied int64
	for {
		page, err := source.next(ctx, conn)
		if err != nil {
			return err
		}
		for _, turn := range page {
			row, err := encoder.encode(turn)
			if err != nil {
				return fmt.Errorf("row %d in id order: %w", copied+1, err)
			}
			if err := row.insert(ctx, conn); err != nil {
				return err
			}
			copied++
		}
		if len(page) < migrationPageSize {
			return nil
		}
	}
}

func (s legacySource) verify(ctx context.Context, conn *sql.Conn) error {
	source := migrationPage{query: s.selectRows, scan: s.scan}
	destination := migrationPage{protocol: s.protocol, scan: scanCopiedTurn, query: `SELECT id,at_ms,transport,request_id,completion_id,turn_index,model,requested_model,protocol,format_version,native_usage,evidence FROM turn`}
	var checked int64
	for {
		want, err := source.next(ctx, conn)
		if err != nil {
			return err
		}
		got, err := destination.next(ctx, conn)
		if err != nil {
			return err
		}
		if len(got) != len(want) {
			return fmt.Errorf("page length mismatch after %d Turns", checked)
		}
		for i := range want {
			// Compare pointed-to values (including nil vs zero), not addresses.
			if !reflect.DeepEqual(got[i], want[i]) {
				return fmt.Errorf("round-trip mismatch at row %d in id order", checked+1)
			}
			checked++
		}
		if len(want) < migrationPageSize {
			return nil
		}
	}
}

func scanCopiedTurn(rows *sql.Rows, id *int64) (unencodedTurn, error) {
	var row encodedTurn
	if err := rows.Scan(id, &row.atMS, &row.transport, &row.requestID, &row.completionID, &row.turnIndex, &row.model, &row.requested, &row.protocol, &row.version, &row.native, &row.evidence); err != nil {
		return unencodedTurn{}, err
	}
	native, evidence, err := row.decode(row.transport)
	return unencodedTurn{row.turnFields, native, evidence}, err
}
