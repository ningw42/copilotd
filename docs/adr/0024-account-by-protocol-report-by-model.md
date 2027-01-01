# Account by Protocol and report by Reported model

Supersedes [ADR-0018](0018-store-per-surface-native-usage.md)
([#342](https://github.com/ningw42/copilotd/issues/342)). The same model can
complete Turns on different Protocols. Splitting history by Surface both
fragments that model's usage and ties each new Protocol to a table layout.

Use one [SQLite](0017-persist-usage-in-local-sqlite.md) table, `turn`, tagged
with the Protocol of each Turn's native usage. Record Transport separately.
Keep the [read-only observer](0021-protocol-specific-shim-contracts.md).
Store scalar counts and optional evidence in versioned JSON. This preserves
absence separately from zero and lets the format evolve without rebuilding
the table. One SQLite owner handles migration, writing and bounded snapshot
reads; reports consume Turns, not the private storage format.

Keep the [synthetic Messages fixtures](../../internal/shim/testdata/usage/README.md)
accepted in ADR-0018. They test the parser against the published contract
but cannot establish live Copilot behavior.

Compute comparable counts per Turn before grouping by calendar period and
exact Reported model. Messages input excludes cache reads and writes, so
complete input requires adding both. Responses input already includes them.
Adding the native fields directly would undercount; filling gaps with zero
would hide uncertainty. Report each sum with its coverage and keep native
breakdowns with their own Protocol's Turn counts.

Value each Turn independently [at reporting time](0022-value-usage-at-report-time.md).
A shared Pricing model does not merge distinct Reported models. The daemon
owns subtotals and totals so all [v2 report clients](0019-serve-unauthenticated-usage-reports.md)
see the same coverage and exact amounts before display rounding.
