# Observe shim hook overruns without controlling execution

**Status:** accepted; [ADR-0021](0021-protocol-specific-shim-contracts.md)
retires only the `stream_finalize` role.

copilotd detects a **Hook overrun** when one individual post-commit **Shim
registration** invocation remains in flight beyond one global threshold. The
framework emits a proactive structured warning at threshold crossing and, if
the invocation later ends, one matching warning describing that end. Detection
never cancels, interrupts, bounds, or tears down the hook.

The global `shim-hook-overrun-threshold` setting defaults to `1s`. Zero disables
monitoring; negative values are invalid. The threshold is intentionally
conservative for hooks whose contract is prompt CPU-bound work: it avoids
turning transient scheduler pressure into routine warnings while still surfacing
an overrun promptly. Per-role and per-registration overrides are not provided.

Under ADR-0021, time each participating registration’s full post-commit
invocation, including adapter decoding even when no feature callback fires.
Preparing an Endpoint’s factory list does not construct a Chain.

## Cross-transport record contract

Every threshold crossing produces one Warn record with:

- Component `internal/shim`;
- message `shim hook overrun`;
- `shim`, the stable registration name;
- `hook`, one of `event_transform`, `client_message_transform` or
  `server_message_transform` (stable labels, not permission to rewrite);
- `hook_state=in_flight`;
- `duration`, the actual monotonic elapsed time when the watchdog publishes the
  record, which may exceed the configured threshold because of scheduling; and
- `threshold`, the configured global duration.

A later normal return produces the same identifying and timing fields with
`hook_state=returned` and total elapsed duration. A later panic uses
`hook_state=panicked`, then re-panics the same value so the existing SSE or
WebSocket recovery boundary retains its established wire behavior and terminal
classification. For those two supported hook outcomes, a completion racing
threshold publication yields either no records or one crossing/ending pair. An
invocation that remains permanently in flight deliberately has only its crossing
record.

`runtime.Goexit` is neither a return nor a panic and terminates the caller's
goroutine after running defers. The monitor preserves that runtime behavior
instead of converting it to `panic(nil)`. Because the governed ending vocabulary
must not falsely label it `returned` or `panicked`, a Goexit after threshold
crossing retains only the crossing record; its caller cannot continue to a
transport terminal summary. This is a transparency edge case outside the shim
hook outcome contract, not a fourth `hook_state`.

The monitor receives a correlated logging context separately from the hook's
execution context. SSE supplies its correlated response context. WebSocket
supplies the correlated handshake response context, including the WebSocket
marker, while hooks continue to execute under the process-rooted session
cancellation context. Request cancellation and server drain therefore do not
disarm or retime a watchdog whose hook is still executing.

Records are metadata-only. They contain no request, frame, message, panic-value,
or stack payload. Warn filtering suppresses only output; it does not suppress
threshold detection or request-summary counting.

## Terminal request-summary boundary

Constructing a shim Chain is the sole applicability predicate for the terminal
`hook_overruns` field. Chain construction creates one thread-safe recorder
shared by every adapter for that request or session. Each winning threshold
publication increments it once. Both WebSocket directions can increment it
concurrently.

A returning request that constructed a Chain publishes the integer count,
including an explicit zero. Chain construction remains the predicate when the
threshold is zero or when no post-commit hook participates: zero records that the
summary is in the applicable Chain scope, not that a watchdog ran. A request that
never constructed a Chain omits the field as not applicable; examples include
probes, unmatched requests, Catalogs, raw passthrough forwarding, and WebSocket
failures before Chain construction.
An increment racing or following terminal-summary `Finish` is ignored. A
positive count does not independently alter access-record level.

The recorder, not a hook execution context or WebSocket session-result field,
bridges the count to the terminal access record. A hook that never returns still
prevents its handler and terminal summary from returning; manufacturing an
access record for that stuck handler belongs outside this decision and remains
the boundary established by issue #146.

## Reusable-watchdog cost model

Each active SSE adapter and each active WebSocket direction owns one reusable
watchdog whose single callback timer is reset per synchronous invocation. An
ordinary monitored invocation pays fixed synchronization and monotonic-clock
costs but creates no goroutine and allocates no timer. The threshold-zero path
creates no watchdog, and a Chain with no participating post-commit hook retains
its nil-adapter fast path. The timer callback only publishes the crossing and
returns, even for a hook that stays permanently in flight: monitoring adds no
second execution waiting on the hook and emits no periodic reminders.

Post-commit calls are synchronous and single-flight per SSE adapter or WebSocket
direction, so one direction produces at most one crossing/ending pair per
threshold interval. If a future caller violates that invariant, its concurrent
call runs unmonitored rather than letting observability manufacture a
transport-visible panic. Every overrun is reported, so a sufficiently long
stream may accumulate an unbounded number of pairs. That record-volume trade-off
is accepted so a finite earlier overrun can never suppress a later permanently
in-flight invocation.

Locking, reset-race handling, and benchmark coverage are documented beside the
implementation in `internal/shim/monitor.go` and its tests.

## Considered alternatives

- **Post-return duration histogram:** rejected. It adds hot-path observation but
  cannot report the case that matters most—a hook that never returns—and this
  repository has no operator-facing metric exporter.
- **In-flight gauge or counter:** rejected. It does not proactively identify a
  threshold crossing or the responsible registration, and there is no exporter
  through which an operator could inspect it.
- **Opt-in `pprof`:** rejected. It is a broad pull-based diagnostic, not a
  proactive correlated signal, and would add a new operational surface for a
  narrowly identifiable framework event.
- **Shim-facing logger, metrics, or observer API:** rejected. Hook timing is a
  framework-owned concern; expanding the shim contract would make every
  implementation participate in its own policing.
- **Execution timeout or cancellation:** rejected for the same reasons as closed
  issue #31. Enforcement mechanisms change execution semantics and introduce
  teardown and leaked-goroutine failure modes. This decision detects only.
- **Proactive structured warnings with a reusable framework watchdog** (chosen):
  they use the existing operator-visible logging surface, can report a hook that
  never returns, preserve hook and transport behavior, and bound normal-path
  cost.

## Consequences

- The three remaining roles share one Component across SSE and WebSocket.
- Pre-commit request and buffered-body hooks remain unmonitored.
- Existing stream and WebSocket metric shapes, access-level policy, and wire
  behavior are unchanged.
- Long-lived streams may legitimately emit many warning pairs; operators can
  disable monitoring globally with a zero threshold when that trade-off is not
  acceptable.
- A hook that remains permanently in flight produces its crossing warning but
  no ending warning, terminal access record, or terminal metric.

This decision extends
[ADR-0014](0014-infallible-post-commit-shim-hooks.md), which leaves post-commit
promptness review-enforced and execution unbounded, and follows
[ADR-0015](0015-govern-log-record-structure-with-ordinary-slog.md) for Component,
scope, level, and governed-key structure. ADR-0015's statement that access adds
no watchdog refers to the whole-handler access lifecycle: this decision adds only
an individual-hook watchdog, still no request start line or handler timeout, and
still no terminal access record when a hook prevents its handler from returning.
It does not supersede either decision.
