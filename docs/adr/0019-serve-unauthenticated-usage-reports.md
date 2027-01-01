# Serve usage reports on the existing listener without authentication

The maintainer chose one daemon-owned read interface over an offline SQLite
client or separate listener. Enabling metering deliberately exposes aggregate
history to **anyone who can reach the listener**, including on public binds.
Inference keys and private files do not protect it. Operators control access
at the network boundary.

Report the configured database, not the lifetime of this process. Use bounded,
consistent read-only access without forcing a flush or changing readiness.
The daemon owns aggregation; the CLI supplies the user's named timezone.
Ambiguous detection requires an explicit choice, never a silent UTC or daemon
fallback. Disabled reporting is not empty history.

Serve [unified reports](0024-account-by-protocol-report-by-model.md) only at
`GET`/`HEAD /usage/v2/report`, independently of readiness. Keep request and
completion IDs, Requested models and raw service tiers out of the response.
The old Surface split cannot represent the new totals. Even with metering off,
`/usage/v1/report` returns `410 Gone` with upgrade guidance in the v1 error
format, never history. A new CLI encountering a v2 `404` suggests upgrading
the daemon rather than retrying v1.
