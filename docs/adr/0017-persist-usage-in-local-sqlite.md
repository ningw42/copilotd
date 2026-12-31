# Allow private local SQLite only for opt-in usage history

The Usage meter is the exception to the no-database policy. SQLite provides
concurrent access and crash recovery without a service; a pure Go driver keeps
release builds independent of cgo. Keep the database and its sidecars together
on private local storage. Store completion evidence, never prompts or output.

Prefer losing observations to blocking inference or double counting. Never
replay an uncertain commit. Admit Turns through server drain, then cut off
atomically and allow the writer one fresh shutdown budget for finalization.
This bounds the wait for native cleanup, not logging or process exit.

Ning Wang accepted these limits on 2026-09-06 in the follow-up to
[PR #202](https://github.com/ningw42/copilotd/pull/202).
