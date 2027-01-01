package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/report"
)

// NativeBusyWait caps each native wait even without a work deadline.
const NativeBusyWait = 100 * time.Millisecond

// Reader opens a dedicated read-only snapshot per scan, independent of Store.
type Reader struct {
	path    string
	closeDB func(*sql.DB) error
}

// NewReader captures a resolved absolute path without touching the filesystem.
func NewReader(path string) *Reader {
	return &Reader{path: path, closeDB: (*sql.DB).Close}
}

// Scan keeps driver diagnostics private and preserves the visitor's own errors.
func (r *Reader) Scan(ctx context.Context, scan report.HistoryScan, visit func(report.StoredTurn) error) (result error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := scan.Validate(); err != nil {
		return err
	}
	if !filepath.IsAbs(r.path) {
		return report.ErrHistoryUnavailable
	}
	// Do not suppress a visitor error when cancellation or cleanup fails too.
	defer func() {
		if result == nil {
			result = ctx.Err()
		} else if err := ctx.Err(); err != nil && !errors.Is(result, err) {
			result = errors.Join(result, err)
		}
	}()
	cleanup := func(err error) {
		if err != nil {
			result = errors.Join(result, report.ErrHistoryUnavailable)
		}
	}
	uri := sqliteFileURL(r.path)
	values := uri.Query()
	values.Set("mode", "ro")
	values.Set("_busy_timeout", strconv.FormatInt(remainingBusyMS(ctx), 10))
	uri.RawQuery = values.Encode()
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return readFailure(ctx)
	}
	defer func() { cleanup(r.closeDB(db)) }()
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return readFailure(ctx)
	}
	defer func() { cleanup(conn.Close()) }()
	if err := capBusy(ctx, conn); err != nil {
		return readFailure(ctx)
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA query_only=ON"); err != nil {
		return readFailure(ctx)
	}
	if err := capBusy(ctx, conn); err != nil {
		return readFailure(ctx)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return readFailure(ctx)
	}
	defer func() {
		// A read rollback does not acquire a writer lock. Remove native waiting
		// before cleanup even after the work context is canceled.
		_, capErr := conn.ExecContext(context.Background(), "PRAGMA busy_timeout=0")
		_, closeErr := conn.ExecContext(context.Background(), "ROLLBACK")
		cleanup(errors.Join(capErr, closeErr))
	}()
	if err := probeHistory(ctx, conn); err != nil {
		return readFailure(ctx)
	}
	statement, args := historyQuery(scan)
	if err := capBusy(ctx, conn); err != nil {
		return readFailure(ctx)
	}
	rows, err := conn.QueryContext(ctx, statement, args...)
	if err != nil {
		return readFailure(ctx)
	}
	defer func() { cleanup(rows.Close()) }()
	return visitRows(ctx, rows, scan, visit)
}

// A canceled driver operation is not evidence of broken history. Cleanup
// failures are handled separately so they remain visible even on cancellation.
func readFailure(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return report.ErrHistoryUnavailable
}

var (
	messageColumns  = countColumns(usage.MessagesProjection())
	responseColumns = countColumns(usage.ResponsesProjection())
	countWidth      = max(len(messageColumns), len(responseColumns))
)

func probeHistory(ctx context.Context, conn *sql.Conn) error {
	var version int
	var encoding string
	if err := capBusy(ctx, conn); err != nil {
		return err
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if err := capBusy(ctx, conn); err != nil {
		return err
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA encoding").Scan(&encoding); err != nil {
		return err
	}
	if version != SchemaVersion() || encoding != "UTF-8" {
		return errors.New("incompatible usage schema or encoding")
	}
	// A partial schema is incompatible even when only one Protocol is selected.
	for _, query := range []string{
		"SELECT at_ms,model,requested_model,transport," + strings.Join(messageColumns, ",") + " FROM " + AnthropicTable + " LIMIT 0",
		"SELECT at_ms,model,requested_model,transport,service_tier," + strings.Join(responseColumns, ",") + " FROM " + OpenAITable + " LIMIT 0",
	} {
		if err := capBusy(ctx, conn); err != nil {
			return err
		}
		rows, err := conn.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
	}
	return nil
}

// SQLite merges the two timestamp-indexed scans without sorting or deduplicating.
// Pad the shorter native projection with NULL; each row is decoded only through
// its own projection. No caller-controlled value is interpolated into SQL.
func historyQuery(scan report.HistoryScan) (string, []any) {
	var selects []string
	var args []any
	add := func(table string, protocol usage.Protocol, columns []string) {
		args = append(args, protocol, report.MaxTransportBytes, report.MaxModelBytes)
		tier := "NULL"
		if protocol == usage.ProtocolResponses {
			tier = `CASE WHEN typeof(service_tier)='text' AND octet_length(service_tier)<=? THEN service_tier END`
			args = append(args, report.MaxServiceTierBytes)
		}
		query := `SELECT at_ms, ?,
			CASE WHEN typeof(transport)='text' AND octet_length(transport)<=? THEN transport END,
			octet_length(model), CASE WHEN typeof(model)='text' AND octet_length(model)<=? THEN model END,
			` + tier + "," + strings.Join(columns, ",") + strings.Repeat(",NULL", countWidth-len(columns)) +
			" FROM " + table + " WHERE at_ms>=? AND at_ms<?"
		args = append(args, scan.StartMS, scan.EndMS)
		if scan.Model != nil {
			// CASE, not AND evaluation order, guards the exact byte comparison.
			query += ` AND CASE WHEN typeof(model)='text' AND octet_length(model)=? THEN model=? COLLATE BINARY ELSE 0 END`
			args = append(args, len(*scan.Model), *scan.Model)
		}
		selects = append(selects, query)
	}
	if scan.Includes(usage.ProtocolMessages) {
		add(AnthropicTable, usage.ProtocolMessages, messageColumns)
	}
	if scan.Includes(usage.ProtocolResponses) {
		add(OpenAITable, usage.ProtocolResponses, responseColumns)
	}
	return strings.Join(selects, " UNION ALL ") + " ORDER BY at_ms", args
}

func visitRows(ctx context.Context, rows *sql.Rows, scan report.HistoryScan, visit func(report.StoredTurn) error) error {
	var at, modelBytes int64
	var protocol usage.Protocol
	var transport, model, tier sql.NullString
	counts := make([]sql.NullInt64, countWidth)
	reported := make([]*int64, countWidth)
	dest := []any{&at, &protocol, &transport, &modelBytes, &model, &tier}
	for i := range counts {
		dest = append(dest, &counts[i])
	}
	examined := 0
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		examined++
		if err := scan.CheckRow(examined); err != nil {
			return err
		}
		if err := rows.Scan(dest...); err != nil {
			return readFailure(ctx)
		}
		if modelBytes > report.MaxModelBytes {
			return report.ErrRowTooLarge
		}
		if !transport.Valid || !model.Valid || !utf8.ValidString(model.String) || modelBytes != int64(len(model.String)) {
			return report.ErrHistoryUnavailable
		}
		for i := range counts {
			reported[i] = nil
			if counts[i].Valid {
				if counts[i].Int64 < 0 {
					return report.ErrHistoryUnavailable
				}
				reported[i] = &counts[i].Int64
			}
		}
		// Usage copies the nullable counts out of the reused scan buffers.
		row := report.StoredTurn{AtMS: at, Model: model.String, Transport: usage.Transport(transport.String)}
		var err error
		switch protocol {
		case usage.ProtocolMessages:
			row.Usage, err = usage.MessagesProjection().Usage(reported[:len(messageColumns)])
		case usage.ProtocolResponses:
			row.Usage, err = usage.ResponsesProjection().Usage(reported[:len(responseColumns)])
			if tier.Valid {
				value := tier.String
				row.Evidence.ServiceTier = &value
			}
		default:
			return report.ErrHistoryUnavailable
		}
		if err != nil {
			return report.ErrHistoryUnavailable
		}
		if err := visit(row); err != nil {
			return err
		}
	}
	if rows.Err() != nil {
		return readFailure(ctx)
	}
	return nil
}

// Floor, rather than round up: a sub-millisecond remainder means no native
// wait. Conn acquisition uses the same cap in the escaped DSN before any SQL.
func remainingBusyMS(ctx context.Context) int64 {
	remaining := NativeBusyWait
	if deadline, ok := ctx.Deadline(); ok {
		remaining = min(remaining, time.Until(deadline))
	}
	return max(0, remaining.Milliseconds())
}

func capBusy(ctx context.Context, conn *sql.Conn) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout=%d", remainingBusyMS(ctx)))
	return err
}
