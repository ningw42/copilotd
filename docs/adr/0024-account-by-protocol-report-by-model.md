# Account by Protocol and report by Reported model

Supersedes [historical ADR-0018](https://github.com/ningw42/copilotd/blob/401c534163d8384ee2887614dc7bfee038ee1146/docs/adr/0018-store-per-surface-native-usage.md)
([#342](https://github.com/ningw42/copilotd/issues/342)). The same model can
complete Turns on different Protocols. Splitting history by Surface both
fragments that model's usage and ties each new Protocol to a table layout.

Use one [SQLite](0017-persist-usage-in-local-sqlite.md) table, `turn`, tagged
with the Protocol of each Turn's native usage. Record Transport separately.
Keep the [read-only observer](0021-protocol-specific-shim-contracts.md).
Store scalar counts and optional evidence in versioned JSON. This preserves
absence separately from zero and lets the format evolve without rebuilding
the table. Adding a Protocol whose native counts and evidence fit the existing
table and v1 JSON layout requires no DDL change or schema version bump; older
binaries still read known Protocols and fail closed if a scan encounters an
unrecognized Protocol row. Document each native count's meaning and review
storage and report compatibility before adding or changing it: avoiding a SQL
migration does not make unknown JSON members readable by older binaries.
Variable-length iteration data needs its own schema decision. One SQLite owner
handles migration, writing and bounded snapshot reads; reports consume Turns,
not the private storage format.

Declare each Protocol's native count projection and rules once so wire
decoding, SQLite encoding, comparable accounting, report native metrics, wire
validation and CLI Protocol selection stay aligned without maintaining parallel
lists.

On 2026-09-06 Ning Wang accepted the scalar projection, read-only observer and
[synthetic Messages fixtures](../../internal/shim/testdata/usage/README.md)
based on the official contract in lieu of live evidence. They test the parser
against the published contract but cannot establish live Copilot behavior.

Each Protocol's native usage payload computes predefined comparable accounting
properties (input basis, complete input, ordinary uncached input, output and
optional cache counts) before grouping by calendar period and exact Reported
model. Exclusive-input Protocols (Messages) exclude cache reads and writes from
native input, so complete input requires adding both. Inclusive-input Protocols
(Responses, and Chat Completions once
[implemented](0021-protocol-specific-shim-contracts.md)) already include them,
so ordinary uncached input requires subtracting both. Adding native fields
directly would undercount; filling gaps with zero would hide uncertainty.
Comparable counts stay independent of pricing tariffs — an omitted cache count
remains uncovered in comparable usage even when the Turn is priceable under a
tariff without that cache rate. Report each sum with its coverage and keep
native breakdowns with their own Protocol's Turn counts.

Value each Turn independently [at reporting time](0022-value-usage-at-report-time.md).
A shared Pricing model does not merge distinct Reported models. The daemon
owns subtotals and totals so all [v2 report clients](0019-serve-unauthenticated-usage-reports.md)
see the same coverage and exact amounts before display rounding.
