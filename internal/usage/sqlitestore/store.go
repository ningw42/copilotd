// Package sqlitestore persists best-effort usage observations in a private,
// forward-migrated SQLite database. Hooks see only usage.Sink; this adapter owns
// all filesystem, driver, batching, loss reporting, and cleanup work.
package sqlitestore

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ningw42/copilotd/internal/logging"
	"github.com/ningw42/copilotd/internal/usage"
	"modernc.org/sqlite"
)

const (
	queueCapacity       = 1024
	batchCapacity       = 128
	flushInterval       = time.Second
	startupBudget       = 5 * time.Second
	runtimeWriteTimeout = 5 * time.Second
	runtimeBusyTimeout  = 5 * time.Second
	setupRetryBackoff   = 10 * time.Millisecond
)

var (
	//go:embed migrations/*.sql
	migrationFiles embed.FS
	migrationNames = mustDiscoverMigrations(migrationFiles)
)

// Report is the bounded loss and cleanup result observed through Close's final
// aggregate publication. It is not a persistence acknowledgement for any Turn.
type Report struct {
	QueueFullDrops         uint64
	EncodeLosses           uint64
	RuntimeWriteLosses     uint64
	LateAfterCutoffDrops   uint64
	FinalFlushLosses       uint64
	DriverCleanupCompleted bool
}

type finalizeRequest struct {
	ctx context.Context
}

// Store is a concurrency-safe usage Sink. Record makes a non-blocking queue
// admission attempt with the supplied immutable Turn.
type Store struct {
	logger *slog.Logger
	conn   *sql.Conn
	db     *sql.DB

	encoder     turnEncoder
	encoded     [batchCapacity]encodedTurn
	queue       chan usage.Turn
	finalize    chan finalizeRequest
	cleanupDone chan struct{}

	admitting atomic.Bool
	producers atomic.Int64

	recordStarted        atomic.Uint64
	queueFullDrops       atomic.Uint64
	lateAfterCutoffDrops atomic.Uint64
	cleanupSuccessful    atomic.Bool

	outcomeMu                sync.Mutex
	committed                uint64
	encodeLosses             uint64
	runtimeWriteLosses       uint64
	outcomesSealed           bool
	consecutiveWriteFailures uint64
	failureStateVersion      uint64
	lastWriteError           error

	logMu         sync.Mutex
	loggingSealed bool

	lastReportedQueueFull      uint64
	lastReportedEncode         uint64
	lastReportedRuntime        uint64
	lastReportedFailureVersion uint64

	closeOnce        sync.Once
	publishFinalOnce sync.Once
	finalReport      Report
}

var _ usage.Sink = (*Store)(nil)

// Open validates and prepares path, admits one dedicated configured SQLite
// connection under the single startup contention budget, migrates atomically,
// and starts the writer. logger is required and must belong to
// internal/usage/sqlitestore.
func Open(path string, logger *slog.Logger) (*Store, error) {
	return OpenContext(context.Background(), path, logger)
}

// OpenContext honors startup cancellation even during a large history upgrade.
// After OpenContext returns, StopAdmission and Close own the writer lifecycle.
func OpenContext(ctx context.Context, path string, logger *slog.Logger) (*Store, error) {
	return openStore(ctx, path, logger, sql.Open, flushInterval)
}

// openStore keeps database construction and the flush interval per-call so tests
// can control real driver contention and distinguish fill from timer flushing
// without process-global hooks or public tuning knobs.
func openStore(ctx context.Context, path string, logger *slog.Logger, openDB func(string, string) (*sql.DB, error), interval time.Duration) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	literalPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve usage database path %q: %w", path, err)
	}
	if err := preparePrivateDatabase(literalPath); err != nil {
		return nil, err
	}
	db, conn, err := admit(ctx, literalPath, openDB)
	if err != nil {
		return nil, err
	}
	store := &Store{
		logger:      logger,
		conn:        conn,
		db:          db,
		queue:       make(chan usage.Turn, queueCapacity),
		finalize:    make(chan finalizeRequest, 1),
		cleanupDone: make(chan struct{}),
	}
	store.admitting.Store(true)
	go store.runWriter(interval)
	return store, nil
}

// Record attempts to admit the supplied immutable Turn. It never waits for the
// writer, touches SQLite, or logs. A racing or post-cutoff call is counted and
// returns promptly; the queue is never closed under producers.
func (s *Store) Record(turn usage.Turn) {
	s.recordStarted.Add(1)
	if !s.admitting.Load() {
		s.lateAfterCutoffDrops.Add(1)
		return
	}
	s.producers.Add(1)
	defer s.producers.Add(-1)
	if !s.admitting.Load() {
		s.lateAfterCutoffDrops.Add(1)
		return
	}

	select {
	case s.queue <- turn:
	default:
		s.queueFullDrops.Add(1)
	}
}

// StopAdmission atomically cuts off new Turn admission. It is idempotent and
// intentionally does not wait for already admitted prompt Record calls.
func (s *Store) StopAdmission() {
	s.admitting.Store(false)
}

// Close cuts off admission if needed, asks the writer to drain and clean up,
// waits only through ctx, and publishes exactly one final aggregate. The writer
// owns all native SQL work and cleanup even when this coordinator stops waiting.
func (s *Store) Close(ctx context.Context) Report {
	s.StopAdmission()
	s.closeOnce.Do(func() {
		s.finalize <- finalizeRequest{ctx: ctx}
	})

	select {
	case <-s.cleanupDone:
	case <-ctx.Done():
	}

	s.publishFinalOnce.Do(func() {
		s.finalReport = s.publishFinal()
	})
	return s.finalReport
}

func (s *Store) runWriter(interval time.Duration) {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	batch := make([]usage.Turn, 0, batchCapacity)
	nextLossReport := time.Now().Add(interval)

	for {
		select {
		case request := <-s.finalize:
			s.finish(request.ctx, batch)
			return
		default:
		}

		if len(batch) == batchCapacity {
			s.flushRuntime(batch)
			batch = batch[:0]
			if !time.Now().Before(nextLossReport) {
				s.publishRuntimeLosses()
				nextLossReport = time.Now().Add(interval)
			}
			continue
		}

		select {
		case request := <-s.finalize:
			s.finish(request.ctx, batch)
			return
		case turn := <-s.queue:
			batch = append(batch, turn)
		case <-timer.C:
			if len(batch) > 0 {
				s.flushRuntime(batch)
				batch = batch[:0]
			}
			s.publishRuntimeLosses()
			nextLossReport = time.Now().Add(interval)
			timer.Reset(interval)
		}
	}
}

func (s *Store) flushRuntime(batch []usage.Turn) {
	ctx, cancel := context.WithTimeout(context.Background(), runtimeWriteTimeout)
	count, err := s.persist(ctx, batch)
	cancel()
	if err != nil {
		s.settleRuntimeFailure(count, err)
		return
	}
	s.settleCommitted(count)
}

func (s *Store) finish(ctx context.Context, batch []usage.Turn) {
	defer s.cleanup()
	if !waitForProducers(ctx, &s.producers) {
		return
	}

	for {
		// Admission is closed and producers are quiescent, so no other goroutine
		// can change the queue length while this sole consumer fills the batch.
		queued := min(batchCapacity-len(batch), len(s.queue))
		for range queued {
			batch = append(batch, <-s.queue)
		}
		if len(batch) == 0 {
			return
		}
		count, err := s.persist(ctx, batch)
		if err != nil {
			s.settleFinalFailure(err)
			_ = drainCount(s.queue)
			return
		}
		s.settleCommitted(count)
		batch = batch[:0]
	}
}

func (s *Store) cleanup() {
	connErr := s.conn.Close()
	dbErr := s.db.Close()
	s.cleanupSuccessful.Store(connErr == nil && dbErr == nil)
	close(s.cleanupDone)
}

// persist returns the number of Turns subject to the SQL outcome. Invalid
// peers are settled separately, before attempting to acquire the write lock.
func (s *Store) persist(ctx context.Context, batch []usage.Turn) (uint64, error) {
	rows := s.encoded[:0]
	for _, turn := range batch {
		row, err := s.encoder.encode(unencodedTurn{
			turnFields: turnFields{atMS: turn.At.UnixMilli(), transport: turn.Transport, requestID: turn.RequestID,
				completionID: turn.CompletionID, turnIndex: int64(turn.TurnIndex), model: turn.Model, requested: turn.RequestedModel},
			native: turn.Usage, evidence: turn.Evidence,
		})
		if err != nil {
			continue
		}
		rows = append(rows, row)
	}
	if lost := len(batch) - len(rows); lost > 0 {
		s.outcomeMu.Lock()
		if !s.outcomesSealed {
			s.encodeLosses += uint64(lost)
		}
		s.outcomeMu.Unlock()
	}
	if len(rows) == 0 {
		return 0, nil
	}
	defer clear(rows)
	return uint64(len(rows)), s.writeBatch(ctx, rows)
}

func (s *Store) writeBatch(ctx context.Context, rows []encodedTurn) error {
	committed := false
	defer func() {
		if !committed {
			// BEGIN may have acquired the transaction before the driver surfaced
			// ctx.Err. ROLLBACK is therefore required even when BEGIN returned an
			// error; "no transaction is active" is the harmless alternative.
			_, _ = s.conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()
	if err := setRemainingBusyTimeout(ctx, s.conn); err != nil {
		return err
	}
	if _, err := s.conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("begin usage batch: %w", err)
	}

	for _, row := range rows {
		if err := setRemainingBusyTimeout(ctx, s.conn); err != nil {
			return err
		}
		if err := row.insert(ctx, s.conn); err != nil {
			return err
		}
	}
	if err := setRemainingBusyTimeout(ctx, s.conn); err != nil {
		return err
	}
	if _, err := s.conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit usage batch: %w", err)
	}
	committed = true
	return nil
}

type liveFailureState struct {
	active     bool
	persistent bool
	version    uint64
	err        error
}

func (s *Store) settleCommitted(count uint64) {
	s.outcomeMu.Lock()
	defer s.outcomeMu.Unlock()
	if s.outcomesSealed || count == 0 {
		return
	}
	s.committed += count
	if s.consecutiveWriteFailures > 0 {
		s.consecutiveWriteFailures = 0
		s.lastWriteError = nil
		s.failureStateVersion++
	}
}

func (s *Store) settleRuntimeFailure(count uint64, err error) {
	s.outcomeMu.Lock()
	defer s.outcomeMu.Unlock()
	if s.outcomesSealed {
		return
	}
	s.runtimeWriteLosses += count
	s.noteWriteFailureLocked(err)
}

func (s *Store) settleFinalFailure(err error) {
	s.outcomeMu.Lock()
	defer s.outcomeMu.Unlock()
	if !s.outcomesSealed {
		s.noteWriteFailureLocked(err)
	}
}

func (s *Store) noteWriteFailureLocked(err error) {
	s.consecutiveWriteFailures++
	s.lastWriteError = err
	s.failureStateVersion++
}

func (s *Store) failureStateLocked() liveFailureState {
	return liveFailureState{
		active:     s.consecutiveWriteFailures > 0,
		persistent: s.consecutiveWriteFailures > 1,
		version:    s.failureStateVersion,
		err:        s.lastWriteError,
	}
}

func drainCount(queue <-chan usage.Turn) int {
	count := 0
	for {
		select {
		case <-queue:
			count++
		default:
			return count
		}
	}
}

func waitForProducers(ctx context.Context, active *atomic.Int64) bool {
	for active.Load() != 0 {
		timer := time.NewTimer(time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
	return true
}

func (s *Store) runtimeSnapshot() (Report, liveFailureState) {
	s.outcomeMu.Lock()
	defer s.outcomeMu.Unlock()
	return Report{
		QueueFullDrops:       s.queueFullDrops.Load(),
		EncodeLosses:         s.encodeLosses,
		RuntimeWriteLosses:   s.runtimeWriteLosses,
		LateAfterCutoffDrops: s.lateAfterCutoffDrops.Load(),
	}, s.failureStateLocked()
}

// settleFinalReport permanently seals writer outcomes, then classifies every
// Record call observed through this snapshot exactly once. Calls whose prompt
// outcome has not completed at the snapshot are conservatively unconfirmed.
func (s *Store) settleFinalReport(cleanup bool) (Report, liveFailureState) {
	s.outcomeMu.Lock()
	s.outcomesSealed = true
	committed := s.committed
	encodeLost := s.encodeLosses
	runtimeLost := s.runtimeWriteLosses
	failure := s.failureStateLocked()
	s.outcomeMu.Unlock()

	// Record increments started before any rejection or enqueue. Writer outcomes
	// are now sealed, and rejection counters are sampled before started. These
	// disjoint outcomes therefore sum to at most started, so subtraction cannot
	// underflow. Calls without an observed outcome remain in the residual.
	queueFull := s.queueFullDrops.Load()
	late := s.lateAfterCutoffDrops.Load()
	started := s.recordStarted.Load()
	finalLost := started - queueFull - late - committed - encodeLost - runtimeLost

	return Report{
		QueueFullDrops:         queueFull,
		EncodeLosses:           encodeLost,
		RuntimeWriteLosses:     runtimeLost,
		LateAfterCutoffDrops:   late,
		FinalFlushLosses:       finalLost,
		DriverCleanupCompleted: cleanup,
	}, failure
}

func (s *Store) publishRuntimeLosses() {
	report, failure := s.runtimeSnapshot()
	s.logMu.Lock()
	defer s.logMu.Unlock()
	if s.loggingSealed {
		return
	}
	queueChanged := report.QueueFullDrops != s.lastReportedQueueFull
	encodeChanged := report.EncodeLosses != s.lastReportedEncode
	runtimeChanged := report.RuntimeWriteLosses != s.lastReportedRuntime
	failureChanged := failure.version != s.lastReportedFailureVersion
	if !encodeChanged && !queueChanged && !runtimeChanged && !failureChanged {
		return
	}
	s.lastReportedQueueFull = report.QueueFullDrops
	s.lastReportedEncode = report.EncodeLosses
	s.lastReportedRuntime = report.RuntimeWriteLosses
	s.lastReportedFailureVersion = failure.version

	message := "usage observations lost"
	level := slog.LevelWarn
	failureClass := "queue_pressure"
	switch {
	case failure.persistent:
		level = slog.LevelError
		failureClass = "persistent"
	case failure.active:
		failureClass = "transient"
	case failureChanged:
		message = "usage storage recovered"
		failureClass = "recovered"
		if !encodeChanged && !runtimeChanged && !queueChanged {
			level = slog.LevelInfo
		}
	case encodeChanged:
		failureClass = "encoding"
	}
	attrs := []any{
		slog.Uint64(logging.QueueFullDropsKey, report.QueueFullDrops),
		slog.Uint64(logging.EncodeLossesKey, report.EncodeLosses),
		slog.Uint64(logging.RuntimeWriteLossesKey, report.RuntimeWriteLosses),
		slog.String(logging.FailureClassKey, failureClass),
	}
	if failure.active && failure.err != nil {
		attrs = append(attrs, slog.Any(logging.ErrorKey, failure.err))
	}
	s.logger.Log(context.Background(), level, message, attrs...)
}

func (s *Store) publishFinal() Report {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	s.loggingSealed = true
	// Snapshot only after the bounded native wait and after all earlier logging
	// has left the gate. Calls completed while waiting are in this final scope.
	cleanupCompleted := false
	select {
	case <-s.cleanupDone:
		cleanupCompleted = s.cleanupSuccessful.Load()
	default:
	}
	report, failure := s.settleFinalReport(cleanupCompleted)
	level := slog.LevelInfo
	if report.QueueFullDrops != 0 || report.EncodeLosses != 0 || report.RuntimeWriteLosses != 0 || report.LateAfterCutoffDrops != 0 || report.FinalFlushLosses != 0 {
		level = slog.LevelWarn
	}
	if failure.persistent || !report.DriverCleanupCompleted {
		level = slog.LevelError
	}
	attrs := []any{
		slog.Uint64(logging.QueueFullDropsKey, report.QueueFullDrops),
		slog.Uint64(logging.EncodeLossesKey, report.EncodeLosses),
		slog.Uint64(logging.RuntimeWriteLossesKey, report.RuntimeWriteLosses),
		slog.Uint64(logging.LateAfterCutoffDropsKey, report.LateAfterCutoffDrops),
		slog.Uint64(logging.FinalFlushLossesKey, report.FinalFlushLosses),
		slog.Bool(logging.DriverCleanupCompletedKey, report.DriverCleanupCompleted),
	}
	if failure.active {
		failureClass := "transient"
		if failure.persistent {
			failureClass = "persistent"
		}
		attrs = append(attrs, slog.String(logging.FailureClassKey, failureClass))
		if failure.err != nil {
			attrs = append(attrs, slog.Any(logging.ErrorKey, failure.err))
		}
	}
	s.logger.Log(context.Background(), level, "usage store finalized", attrs...)
	return report
}

// With committed frames left by a previous process, SQLite checkpoints on
// the last writable close even after ROLLBACK. Keep a read-only connection
// open across admission so a refused writer cannot be that last connection.
// The pinned driver exposes PERSIST_WAL (which still checkpoints), not
// SQLITE_DBCONFIG_NO_CKPT_ON_CLOSE. The transient -shm can be rebuilt.
func pinExistingWAL(ctx context.Context, path string, deadline time.Time) (*sql.DB, error) {
	info, err := os.Stat(path + "-wal")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if info.Size() == 0 {
		return nil, nil
	}
	guard, err := sql.Open("sqlite", sqliteDSN(path, time.Until(deadline))+"&mode=ro")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	var mode string
	if err := guard.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		return nil, errors.Join(err, guard.Close())
	}
	return guard, nil
}

func admit(ctx context.Context, path string, openDB func(string, string) (*sql.DB, error)) (*sql.DB, *sql.Conn, error) {
	deadline := time.Now().Add(startupBudget)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	guard, err := pinExistingWAL(ctx, path, deadline)
	if err != nil {
		return nil, nil, fmt.Errorf("protect existing usage WAL: %w", err)
	}
	if guard != nil {
		defer guard.Close()
	}
	var lastBusy error
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if time.Until(deadline) <= 0 {
			return nil, nil, startupBudgetError(lastBusy)
		}
		db, conn, acquired, err := attemptAdmission(ctx, path, deadline, openDB)
		if err == nil {
			return db, conn, nil
		}
		if db != nil {
			if conn != nil {
				_ = conn.Close()
			}
			_ = db.Close()
		}
		if acquired {
			return nil, nil, err
		}
		if errors.Is(err, context.DeadlineExceeded) || time.Until(deadline) <= 0 {
			return nil, nil, startupBudgetError(errors.Join(lastBusy, err))
		}
		if !isBusy(err) {
			return nil, nil, err
		}
		lastBusy = err
		remaining := time.Until(deadline)
		if remaining <= 0 {
			continue
		}
		time.Sleep(min(setupRetryBackoff, remaining))
	}
}

func startupBudgetError(cause error) error {
	return fmt.Errorf("usage database startup contention budget exhausted after %s: %w", startupBudget, errors.Join(context.DeadlineExceeded, cause))
}

func attemptAdmission(startup context.Context, path string, deadline time.Time, openDB func(string, string) (*sql.DB, error)) (*sql.DB, *sql.Conn, bool, error) {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil, nil, false, context.DeadlineExceeded
	}
	db, err := openDB("sqlite", sqliteDSN(path, remaining))
	if err != nil {
		return nil, nil, false, fmt.Errorf("open usage database %q: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	ctx, cancel := context.WithDeadline(startup, deadline)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		return db, nil, false, fmt.Errorf("acquire usage database connection: %w", err)
	}

	if err := setDeadlineBusyTimeout(ctx, conn, deadline); err != nil {
		return db, conn, false, fmt.Errorf("configure usage database setup timeout: %w", err)
	}
	if err := checkBeforeWAL(ctx, conn); err != nil {
		return db, conn, false, err
	}
	if err := setDeadlineBusyTimeout(ctx, conn, deadline); err != nil {
		return db, conn, false, err
	}
	var journalMode string
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&journalMode); err != nil {
		return db, conn, false, fmt.Errorf("enable usage database WAL: %w", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		return db, conn, false, fmt.Errorf("enable usage database WAL: got journal_mode %q", journalMode)
	}

	if err := setDeadlineBusyTimeout(ctx, conn, deadline); err != nil {
		return db, conn, false, fmt.Errorf("recap usage database setup timeout before synchronous: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA synchronous=NORMAL"); err != nil {
		return db, conn, false, fmt.Errorf("set usage database synchronous NORMAL: %w", err)
	}

	if err := setDeadlineBusyTimeout(ctx, conn, deadline); err != nil {
		return db, conn, false, fmt.Errorf("recap usage database setup timeout before migration acquisition: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return db, conn, false, fmt.Errorf("acquire usage database migration transaction: %w", err)
	}
	// Only acquisition is charged to startupBudget. The write lock is ours.
	if err := migrateAcquired(startup, conn, requireUTF8); err != nil {
		return db, conn, true, err
	}
	if _, err := conn.ExecContext(context.Background(), fmt.Sprintf("PRAGMA busy_timeout=%d", runtimeBusyTimeout.Milliseconds())); err != nil {
		return db, conn, true, fmt.Errorf("set usage database runtime busy timeout: %w", err)
	}
	return db, conn, true, nil
}

// Enabling WAL changes the file header and cannot run inside a transaction.
// Refuse incompatible, nonempty rollback-journal databases before that change.
// This check is not the migration decision: re-read under the actual write lock.
func checkBeforeWAL(ctx context.Context, conn *sql.Conn) error {
	var mode string
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return err
	}
	if mode == "wal" {
		return nil
	}
	var pages int64
	if err := conn.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages); err != nil {
		return err
	}
	if pages == 0 {
		return nil
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	_, err := readVersion(ctx, conn)
	_, rollbackErr := conn.ExecContext(context.Background(), "ROLLBACK")
	return errors.Join(err, rollbackErr)
}

// CreateCurrentSchema brings the database on conn to the current writer schema
// by applying the writer's own pending migrations. It begins its own immediate
// transaction, commits it, and rolls it back after a failure. It never ends a
// transaction it did not begin: a canceled ctx or a connection already inside
// a transaction is rejected untouched. It changes no other connection state,
// so a caller may configure the connection first; for example, PRAGMA encoding
// must precede any DDL. It exists for fixtures: production reporting never
// creates or migrates a schema.
func CreateCurrentSchema(ctx context.Context, conn *sql.Conn) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("begin usage schema creation: %w", err)
	}
	// A deferred BEGIN takes no lock, and without a cancelable context its
	// result is exact: it fails only when the caller already has a transaction.
	if _, err := conn.ExecContext(context.Background(), "BEGIN"); err != nil {
		return fmt.Errorf("usage schema creation needs a connection outside any transaction: %w", err)
	}
	if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
		return fmt.Errorf("end usage schema creation probe: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		// The driver may report ctx.Err after BEGIN acquired the transaction.
		// No caller transaction existed, so any open transaction is ours; with
		// none, ROLLBACK harmlessly reports that no transaction is active.
		_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		return fmt.Errorf("begin usage schema creation: %w", err)
	}
	return migrateAcquired(ctx, conn, preserveFixtureEncoding)
}

type encodingPolicy int

const (
	requireUTF8 encodingPolicy = iota
	preserveFixtureEncoding
)

// migrateAcquired migrates inside an already acquired immediate transaction and
// always ends it: COMMIT after success, ROLLBACK after any failure.
func migrateAcquired(ctx context.Context, conn *sql.Conn, policy encodingPolicy) error {
	err := migrate(ctx, conn, policy)
	if err == nil {
		if _, commitErr := conn.ExecContext(ctx, "COMMIT"); commitErr != nil {
			err = fmt.Errorf("commit usage schema migration: %w", commitErr)
		}
	}
	if err != nil {
		_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
	}
	return err
}

// Read only under BEGIN IMMEDIATE: another opener may just have finished
// upgrading the same database while we waited for the write lock.
func readVersion(ctx context.Context, conn *sql.Conn) (int, error) {
	var version int
	if err := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, fmt.Errorf("read usage schema version: %w", err)
	}
	if version < 0 {
		return 0, fmt.Errorf("invalid usage database schema version %d", version)
	}
	if version > SchemaVersion() {
		return 0, fmt.Errorf("usage database schema version %d is newer than supported version %d", version, SchemaVersion())
	}
	return version, nil
}

func migrate(ctx context.Context, conn *sql.Conn, policy encodingPolicy) error {
	version, err := readVersion(ctx, conn)
	if err != nil {
		return err
	}
	var encoding string
	if err := conn.QueryRowContext(ctx, "PRAGMA encoding").Scan(&encoding); err != nil {
		return fmt.Errorf("read usage database encoding: %w", err)
	}
	if encoding != "UTF-8" && (policy == requireUTF8 || version > 0 && version < 4) {
		return fmt.Errorf("usage database encoding %q: expected UTF-8", encoding)
	}
	if version == SchemaVersion() {
		return validateWriterSchema(ctx, conn)
	}
	for index := version; index < SchemaVersion(); index++ {
		script, err := migrationFiles.ReadFile(migrationNames[index])
		if err != nil {
			return fmt.Errorf("read embedded usage migration %d: %w", index+1, err)
		}
		if _, err := conn.ExecContext(ctx, string(script)); err != nil {
			return fmt.Errorf("apply usage migration %d: %w", index+1, err)
		}
		if index+1 == 4 {
			if err := backfillV4(ctx, conn); err != nil {
				return fmt.Errorf("apply usage migration 4: %w", err)
			}
		}
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", SchemaVersion())); err != nil {
		return fmt.Errorf("set usage schema version %d: %w", SchemaVersion(), err)
	}
	return nil
}

// Fresh and upgraded stores have exactly the same table SQL. Check the
// frozen definition, not just column names: incompatible types, constraints
// or extra required columns could reject every write after we start serving.
func validateWriterSchema(ctx context.Context, conn *sql.Conn) error {
	ddl, err := migrationFiles.ReadFile("migrations/004_turn.sql")
	if err != nil {
		return err
	}
	var valid bool
	err = conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE type='table' AND name='turn' AND sql=?)
		AND NOT EXISTS (SELECT 1 FROM pragma_index_list('turn') WHERE "unique")`, strings.TrimSuffix(strings.TrimSpace(string(ddl)), ";")).Scan(&valid)
	if err != nil {
		return fmt.Errorf("validate usage schema: %w", err)
	}
	if !valid {
		return errors.New("incompatible usage schema: expected STRICT turn without unique indexes")
	}
	return checkTurnIndex(ctx, conn)
}

// discoverMigrations lists the embedded forward migrations in apply order.
// Their NNN_ file-name prefixes must count contiguously from 001, so the
// schema version is the number of migration files.
func discoverMigrations(files fs.FS) ([]string, error) {
	names, err := fs.Glob(files, "migrations/*.sql")
	if err != nil {
		return nil, fmt.Errorf("list embedded usage migrations: %w", err)
	}
	if len(names) == 0 {
		return nil, errors.New("no embedded usage migrations")
	}
	slices.Sort(names)
	for index, name := range names {
		if want := fmt.Sprintf("%03d_", index+1); !strings.HasPrefix(path.Base(name), want) {
			return nil, fmt.Errorf("usage migration %s is out of sequence; want prefix %s", name, want)
		}
	}
	return names, nil
}

func mustDiscoverMigrations(files fs.FS) []string {
	names, err := discoverMigrations(files)
	if err != nil {
		panic(err)
	}
	return names
}

func setDeadlineBusyTimeout(ctx context.Context, conn *sql.Conn, deadline time.Time) error {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return context.DeadlineExceeded
	}
	return setBusyTimeout(ctx, conn, remaining)
}

func setRemainingBusyTimeout(ctx context.Context, conn *sql.Conn) error {
	deadline, ok := ctx.Deadline()
	if !ok {
		return setBusyTimeout(ctx, conn, runtimeBusyTimeout)
	}
	return setDeadlineBusyTimeout(ctx, conn, deadline)
}

func setBusyTimeout(ctx context.Context, conn *sql.Conn, timeout time.Duration) error {
	_, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout=%d", busyTimeoutMilliseconds(timeout)))
	return err
}

func isBusy(err error) bool {
	var sqliteErr *sqlite.Error
	return errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff == 5
}
