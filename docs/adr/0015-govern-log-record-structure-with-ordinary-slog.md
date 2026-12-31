# Govern log structure, not prose

Operators query attributes, not message wording. Use ordinary `log/slog` with
explicit loggers and a shared key vocabulary, checked in tests rather than
by a wrapper or runtime policy. The emitting package owns the Component;
request context carries correlation, not ownership. Add upstream IDs without
replacing local ones. Keep secrets and raw client paths out of logs.

Choose severity by impact. A failed request alone does not warrant Error.
Use Debug for details, Info for normal milestones, Warn for contained failures
and Error for broken invariants, stopped commands or required intervention.

Report each milestone once. Access owns the terminal summary per returning
handler; opening a WebSocket is a separate milestone. A client disconnect
makes the upstream cancellation a Debug detail, not the whole access record.
