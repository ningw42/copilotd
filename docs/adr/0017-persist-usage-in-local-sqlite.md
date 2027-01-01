# Allow private local SQLite only for opt-in usage history

The Usage meter is the exception to the no-database policy. SQLite provides
concurrent access and crash recovery without a service; a pure Go driver keeps
release builds independent of cgo. Keep the database and its sidecars together
on private local storage. Store completion evidence, never prompts or output.

Prefer losing observations to blocking inference or double counting. The Shim
only attempts a non-blocking enqueue. The writer validates and encodes Turns
before taking the SQLite write lock, so a bad Turn need not discard its peers.
Never replay an uncertain commit. Admit Turns through server drain, then cut off
atomically and allow the writer one fresh shutdown budget for finalization.
This bounds the wait for native cleanup, not logging or process exit.

Ning Wang accepted these limits on 2026-09-06 in the follow-up to
[PR #202](https://github.com/ningw42/copilotd/pull/202).

The [schema v4 upgrade](0024-account-by-protocol-report-by-model.md) copies and verifies
history before dropping the old tables in one transaction. This costs extra
disk space for the copy and WAL and can delay binding. The five-second startup
budget bounds contention, not the acquired migration: a fixed copy deadline
would make large histories impossible to upgrade. Cancellation still rolls back
the transaction.
