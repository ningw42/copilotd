# Define daemon startup, public probes and shutdown

Resolve the GitHub OAuth token and, when metering is enabled, open and migrate
the private Usage store before binding. A failed prerequisite prevents serving.
Cancellation before serving is a clean stop unless setup has already failed.
Bind before launching cache priming and Copilot token warm-up so serving and
probes do not wait on remote work.

Keep `/healthz` (liveness) and `/readyz` (local readiness) observable without
authentication throughout serving, including during remote warm-up. Liveness
discloses no build identity. Readiness may expose only explicitly allowlisted
effective impersonation headers and non-secret cache freshness alongside its
local readiness state. Never expose credentials, raw refresh errors or upstream
URLs: probes are public operational signals, not diagnostic dumps.

Bound each operation according to its Transport rather than imposing a
server-wide request or response lifetime on healthy generations.

The first termination signal cancels startup or initiates graceful shutdown.
Restore default signal handling so another signal can terminate a wedged
process. Close WebSocket admission and drain HTTP requests and WebSocket
sessions concurrently under one shared grace period, force-closing survivors on
expiry. A forced drain caused solely by expiry of the grace period is an
operator-policy success: warn and exit `0`. Genuine startup, bind, serving or
drain failures exit `1`. Cut off Usage meter admission only after serving
stops, then grant SQLite finalization one fresh shutdown budget
([ADR-0017](0017-persist-usage-in-local-sqlite.md)); finalization results never
alter the process exit outcome.
