package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/report"
)

// NativeBusyWait caps each native wait even without a work deadline.
const NativeBusyWait = 100 * time.Millisecond

const (
	maxNativeBytes   = 1024
	maxProtocolBytes = 64
)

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
	if err := capBusy(ctx, conn); err != nil {
		return err
	}
	if err := checkTurnIndex(ctx, conn); err != nil {
		return err
	}
	if err := capBusy(ctx, conn); err != nil {
		return err
	}
	return probeTurn(ctx, conn)
}

// A missing or misdirected index could force SQLite to sort unbounded history
// before it returns even one row to the visitor.
func checkTurnIndex(ctx context.Context, conn *sql.Conn) error {
	var valid bool
	if err := conn.QueryRowContext(ctx, `SELECT count(*)=1 AND min(name)='at_ms' AND min(coll)='BINARY'
		AND EXISTS (SELECT 1 FROM sqlite_schema s, pragma_index_list(s.tbl_name) i
			WHERE s.name='turn_at' AND i.name=s.name AND i.partial=0 AND i."unique"=0)
		FROM pragma_index_xinfo('turn_at') WHERE key=1`).Scan(&valid); err != nil {
		return err
	}
	if !valid {
		return errors.New("missing or incompatible turn_at index")
	}
	return nil
}

func probeTurn(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `SELECT id,at_ms,at_utc,protocol,format_version,transport,
		request_id,completion_id,turn_index,model,requested_model,native_usage,evidence FROM turn LIMIT 0`)
	if err != nil {
		return err
	}
	return errors.Join(rows.Err(), rows.Close())
}

// Bound each text transfer in SQLite. In particular, length() would stop at
// an embedded NUL and could let an arbitrarily long suffix cross into Go.
func historyQuery(scan report.HistoryScan) (string, []any) {
	query := `SELECT at_ms,
		CASE WHEN typeof(protocol)='text' AND octet_length(protocol)<=? THEN protocol END,
		CASE WHEN typeof(format_version)='integer' THEN format_version END,
		CASE WHEN typeof(transport)='text' AND octet_length(transport)<=? THEN transport END,
		octet_length(model), CASE WHEN typeof(model)='text' AND octet_length(model)<=? THEN model END,
		octet_length(native_usage), CASE WHEN typeof(native_usage)='text' AND octet_length(native_usage)<=? THEN native_usage END,
		CASE WHEN format_version=1 AND typeof(evidence)='text' AND octet_length(evidence)<=? THEN evidence END
		FROM turn WHERE at_ms>=? AND at_ms<?`
	args := []any{maxProtocolBytes, report.MaxTransportBytes, report.MaxModelBytes, maxNativeBytes, report.MaxEvidenceBytes, scan.StartMS, scan.EndMS}
	if scan.Protocol != "" {
		query += " AND protocol=?"
		args = append(args, scan.Protocol)
	}
	if scan.Model != nil {
		// CASE, not AND evaluation order, guards the exact byte comparison.
		query += ` AND CASE WHEN typeof(model)='text' AND octet_length(model)=? THEN model=? COLLATE BINARY ELSE 0 END`
		args = append(args, len(*scan.Model), *scan.Model)
	}
	return query + " ORDER BY at_ms", args
}

func visitRows(ctx context.Context, rows *sql.Rows, scan report.HistoryScan, visit func(report.StoredTurn) error) error {
	var at, version, modelBytes, nativeBytes int64
	var protocol, transport, model, native sql.NullString
	var evidence *string
	examined := 0
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		examined++
		if err := scan.CheckRow(examined); err != nil {
			return err
		}
		if err := rows.Scan(&at, &protocol, &version, &transport, &modelBytes, &model, &nativeBytes, &native, &evidence); err != nil {
			return readFailure(ctx)
		}
		if modelBytes > report.MaxModelBytes || nativeBytes > maxNativeBytes {
			return report.ErrRowTooLarge
		}
		if !protocol.Valid || !transport.Valid || !model.Valid || !native.Valid || !utf8.ValidString(model.String) || modelBytes != int64(len(model.String)) {
			return report.ErrHistoryUnavailable
		}
		payload := encodedUsage{protocol: usage.Protocol(protocol.String), version: version, native: native.String, evidence: evidence}
		counts, facts, err := payload.decode(usage.Transport(transport.String))
		if err != nil {
			return report.ErrHistoryUnavailable
		}
		if err := visit(report.StoredTurn{AtMS: at, Model: model.String, Transport: usage.Transport(transport.String), Usage: counts, Evidence: facts}); err != nil {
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
