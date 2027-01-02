# Serve usage reports on the existing listener without authentication

The maintainer chose one daemon-owned read interface over an offline SQLite
client or separate listener. Enabling metering deliberately exposes aggregate
history to **anyone who can reach the listener**, including on public binds.
Inference keys and private files do not protect it. Operators control access
at the network boundary.

Report the configured database, not the lifetime of this process. Use bounded,
consistent read-only access without forcing a flush or changing readiness.
Bound admission, history scans, retained identities, encoding and delivery.
Shed excess report demand rather than queueing it. The CLI issues one request
without redirects or transparent replay: retries can multiply expensive daemon
work. Validate the complete report and its coverage before presenting it,
without reconstructing the daemon's calendar, subtotals or pricing. See
[ADR-0025](0025-cli-named-timezones-and-daemon-calendar-membership.md) for CLI
timezone selection and daemon-owned calendar membership. Disabled reporting is
not empty history.

Serve [unified reports](0024-account-by-protocol-report-by-model.md) only at
`GET`/`HEAD /usage/v2/report`, independently of readiness. Keep request and
completion IDs, Requested models and raw service tiers out of the response.
The old Surface split cannot represent the new totals. Even with metering off,
`/usage/v1/report` returns `410 Gone` with upgrade guidance in the v1 error
format, never history. A new CLI encountering a v2 `404` suggests upgrading
the daemon rather than retrying v1.
