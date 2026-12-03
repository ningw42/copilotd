# Configuration

Configuration precedence is shown from left to right in the tables below: an
explicit command-line flag overrides an environment variable, which overrides
the selected TOML file, which overrides the built-in default.

Flags must follow `copilotd serve`, `copilotd login`, or `copilotd usage`. No configuration file is
loaded automatically; select one with `--config` or `COPILOTD_CONFIG`. The file
uses the flat TOML keys shown below. Durations use Go duration syntax such as
`500ms`, `30s`, or `24h`; quote duration and other string values in TOML.

Each duration default below is stated in that setting's canonical unit —
seconds for timeouts and monitoring thresholds, hours for refresh intervals —
and `copilotd serve --help` prints the same string. The canonical unit is
presentation only: any Go duration
form is accepted as input, so `--stream-idle-timeout 5m` and
`--stream-idle-timeout 300s` are equivalent.

## `login`

| CLI flag (highest precedence) | Environment variable | TOML key | Default (lowest precedence) |
| --- | --- | --- | --- |
| [`--config <PATH>`](#--config) | `COPILOTD_CONFIG` | — | No file |
| [`--log-level <LEVEL>`](#--log-level) | `COPILOTD_LOG_LEVEL` | `log-level` | `info` |
| [`--log-format <FORMAT>`](#--log-format) | `COPILOTD_LOG_FORMAT` | `log-format` | `text` |
| [`--log-file <PATH>`](#--log-file) | `COPILOTD_LOG_FILE` | `log-file` | Empty (stderr) |
| [`--github-oauth-token-file <PATH>`](#--github-oauth-token-file) | `COPILOTD_GITHUB_OAUTH_TOKEN_FILE` | `github-oauth-token-file` | `<user config dir>/copilotd/github-oauth-token` |
| [`--github-client-id <ID>`](#--github-client-id) | `COPILOTD_GITHUB_CLIENT_ID` | `github-client-id` | `Iv1.b507a08c87ecfe98` |
| [`--github-scope <SCOPE>`](#--github-scope) | `COPILOTD_GITHUB_SCOPE` | `github-scope` | `read:user` |

## `usage`

This one-shot HTTP client has an isolated flag set: no API key, GitHub OAuth
token, database-path, logging, or inference settings. Shared TOML files may have
unrelated keys; only these descriptors are resolved. Help/root/version do not
load a configuration file, discover a timezone, open SQLite, or use the network.
No positional operands are accepted. Errors, cancellation, and output failures
exit 1; complete reports (including empty reports) exit 0.

| CLI flag | Environment variable | TOML key | Default |
| --- | --- | --- | --- |
| `--endpoint <URL>` | `COPILOTD_ENDPOINT` | `endpoint` | `http://127.0.0.1:8080` |
| `--period <PERIOD>` | `COPILOTD_PERIOD` | `period` | `day` |
| `--since <DATE>` | `COPILOTD_SINCE` | `since` | Omitted |
| `--until <DATE>` | `COPILOTD_UNTIL` | `until` | Omitted |
| `--timezone <NAME>` | `COPILOTD_TIMEZONE` | `timezone` | Omitted |
| `--surface <SURFACE>` | `COPILOTD_SURFACE` | `surface` | `all` |
| `--model <MODEL>` | `COPILOTD_MODEL` | `model` | Omitted |
| `--details=<BOOL>` | `COPILOTD_DETAILS` | `details` | `false` |
| `--json=<BOOL>` | `COPILOTD_JSON` | `json` | `false` |
| `--timeout <DURATION>` | `COPILOTD_TIMEOUT` | `timeout` | `15s` |
| `--config <PATH>` | `COPILOTD_CONFIG` | — | No file |

**Currently supported:** `--surface all` (the default), `anthropic`, or `openai`,
with `--period day|week|month|year` and a named timezone. Omitted `--timezone`
selects supported terminal-local configuration on Linux/macOS or a representative
pinned-CLDR mapping from native Windows evidence.
`--since` (inclusive) and `--until` (exclusive) are strict `YYYY-MM-DD`, between
`1970-01-01` and `9999-01-01`, with since before until. Each omitted bound
**independently** selects the current month's first day or the next month's first
day from one daemon clock capture expressed in the requested zone. Period changes
grouping only. A historical until alone can precede the default since and is
invalid: provide both bounds, rather than expecting a rolling range.

Accept `UTC` or loadable slash-style names/aliases, for example `Europe/Berlin`,
`US/Eastern`, `Etc/UTC`, and `Etc/GMT+5`. Slash segments must be nonempty ASCII
letters/digits/`_`/`-`/`+`/`.` and cannot be `.` or `..`. Empty overrides, `Local`,
bare abbreviations/legacy names, offsets, absolute/backslash paths, unknown names,
and POSIX rule expressions are invalid and never silently become UTC. Client and
daemon share name validation. The executable embeds fallback timezone data,
including with CGO disabled; no companion asset is required. Go can prefer
operator `ZONEINFO` or platform data. The daemon's loaded rules are authoritative;
equal names do not certify pristine IANA data or equal tzdata revisions.

Weeks start Monday and use that Monday's date even across December/January;
months and years use first-of-month and January 1 labels. Edges use the earliest
instant of a date: first repeated midnight, or first valid instant after a skipped
midnight. A skipped whole date is invalid as an explicit bound; internal skipped
edges advance, omitting coincident daily buckets while retaining larger-period
nominal labels. Unsupported/non-monotonic transition behavior fails rather than
fabricating an interval; calendar traversal is context-checked and bounded for
custom operator data. UTC half-open intervals govern both selection and grouping,
even if a historical clock reversal later displays yesterday. The JSON report
retains server-computed `range_partial` and `in_progress` flags; static terminal
labels show only the bucket start date. JSON `in_progress` tests
the captured instant against the unclipped interval. Empty/future buckets invent no model rows,
and future-dated stored Turns are not filtered out by generation time.

**Terminal-local timezone:** the configuration visible to the CLI process,
including inside SSH, containers, and WSL, not the remote daemon or physical
workstation outside that environment. Flags > environment > selected TOML >
defaults still apply; explicitly empty report-timezone/model settings are errors,
not omission. Valid explicit timezone overrides bypass discovery but still use
shared name validation. Discovery never rereads `COPILOTD_TIMEZONE` to invent a
second precedence order.

- On Linux/macOS, nonempty OS `TZDIR` or `ZONEINFO` is accepted when its
  cleaned value names one of the platform zoneinfo root paths below; this
  includes NixOS's system-exported `TZDIR=/etc/zoneinfo`. Other values make
  automatic discovery unsupported; set an explicit report timezone instead.
- With OS `TZ` present, exactly empty means configured `UTC`. Otherwise at most
  one leading colon is removed; a named value must validate/load unchanged, or
  an absolute zone-file path must establish a supported name. Invalid/rule/custom
  values error without falling back to `/etc/localtime`.
- With OS `TZ` absent, inspect `/etc/localtime`. A name-bearing symlink must lead
  to a readable TZif file. Relative links and directory/root aliases share a
  fixed 40-hop traversal bound. Linux recognizes `/usr/share/zoneinfo`,
  `/usr/share/lib/zoneinfo`, `/usr/lib/locale/TZ`, `/etc/zoneinfo`, and their
  verified resolved roots (including NixOS store layouts), not arbitrary paths
  containing `zoneinfo`. macOS additionally recognizes Apple's final `zoneinfo`
  directory component in versioned/resolved layouts. Preserve the name suffix;
  distinct candidate names are ambiguous rather than silently canonicalized.
- Reject `right/` and `posix/` subtrees, loops, missing/unreadable targets, and
  ordinary copied/custom files. Initial discovery checks every recognized root
  for unreadable evidence, candidate ambiguity, and forbidden provenance.
- Read at most 1 MiB of TZif evidence. After selecting one name, recheck its
  filename path and the root alias that established it: selected symlink and TZif
  changes, or selected directory identity/type changes, fail. Unrelated directory
  size/mtime activity and later changes to unused roots do not. Do not reverse-match
  bytes, current offsets/abbreviations, `time.Local`, or stale `/etc/timezone` metadata.
- On native Windows, call `GetDynamicTimeZoneInformation` directly and require
  a nonempty registry key with dynamic daylight behavior enabled. Read a user
  ISO territory through `GetUserDefaultGeoName` when available and usable. Select
  the first ordered CLDR 49 candidate for the exact key/territory mapping; if
  territory lookup is unavailable, malformed, or unmapped for the key, select
  the first candidate from that key's `001` mapping. The result is representative,
  not a claim about the user's unique city, and it is accepted only after shared
  timezone loading succeeds. Dynamic-timezone API failures, empty/custom/unmapped
  keys, disabled dynamic daylight behavior, missing `001` defaults, and unloadable names require
  an explicit override before HTTP. Production does not infer from Windows `TZ`,
  current offsets, localized names, `time.Local`, PowerShell, or .NET, and never
  silently selects UTC. WSL follows Linux. CLDR 49 source, Unicode license,
  immutable identity, generator, and upgrade procedure live under
  `internal/usage/reportcli/windowszonesdata`; a data upgrade is separately
  reviewed. Explicit named loading retains the embedded fallback on every
  supported target.

Failure exits 1 before HTTP with bounded guidance such as
`cannot determine a named local timezone (unidentifiable or ambiguous zone file); pass --timezone Area/City (or --timezone UTC)`.
There is no silent UTC or daemon-local fallback. Every successful invocation
transmits the accepted name; raw HTTP still requires `timezone` (missing is
400). Traversal/read bounds cover normal filesystem work, not arbitrary stuck
I/O or an atomic guarantee against concurrent OS reconfiguration.
Native Linux static-executable isolation covers discovery and embedded loading.
Policy fixtures and cross-builds are not native runtime certification. The
[verification guide](docs/verification/usage-reporting.md) describes native image
observations, separately controlled discovery, embedded-fallback evidence, and
revision-specific results on #213.

`--model` is an exact, case-sensitive **Reported model** filter, independent of
Requested model and Catalog aliases. Its value must be non-empty valid UTF-8;
whitespace and Unicode are preserved without trimming, normalization, or repair.
Omission selects all identities, while an explicitly empty winning flag/env/TOML
value is invalid rather than clearing a lower-precedence selection. Invalid
resolved CLI values fail before HTTP. The raw route rejects invalid UTF-8 as
`400 invalid_query` during admitted semantic validation, before SQL. Unknown
identities succeed with selected empty sections. A guarded bound binary SQLite
predicate excludes unrelated oversized identities before full identity transfer;
unfiltered oversized identities fail rather than being truncated or hidden.

```sh
# Model names are examples, not a promise of Catalog contents.
copilotd usage --timezone UTC --surface anthropic --model claude-example --details
copilotd usage --timezone UTC --surface openai --model gpt-example --json
copilotd usage --timezone UTC --model 'exact model with spaces' --details --json
```

The endpoint is an absolute HTTP(S) base URL. Its optional path prefix is
preserved: `https://host/copilotd/` becomes
`https://host/copilotd/usage/v1/report`. Set it explicitly when `serve --addr`
changes. Userinfo, query strings, fragments, non-HTTP schemes, and invalid ports
are rejected. TLS verification and standard HTTP proxies remain enabled. No
credentials, cookies, redirects, retries, daemon discovery, or local-file
fallback are used. `--timeout` must be positive and bounds the request/read.

The schema-version-1 HTTP response contains all seven Anthropic and/or six
OpenAI native metrics for the selected Surfaces, period/model rows, per-model
and separate section totals, and effective selections. An omitted Surface
selects both. Unselected sections are omitted; selected empty sections contain
empty arrays, required zeros, and optional NULL sums. Anthropic input stays the
uncached remainder, while OpenAI input stays complete input. Cache TTL and
thinking/reasoning counts remain subsets of their native parent counts, never
extra input/output or an inferred total. No cross-Surface token total is added.
Counts/coverage are exact decimal strings (or null for an absent sum), never
floating point. The client validates case-sensitive required fields, duplicate
names, Unicode, integer ranges, and metric coverage before any output, while
allowing additive fields. Text derives terminal-only period totals from the
validated period/model rows without changing JSON or reconstructing calendar
rules. Their Turns, sum, and coverage arithmetic is checked int64; overflow of
inconsistent rows fails the complete text rendering before stdout, while JSON
continues to emit the independently validated original bytes. Text uses
comma-separated exact counts and ASCII-escaped model identities. Every primary
Surface table places `Est. Cost ($)` after `Model(s)` and before `Turns`; numeric
amounts carry a `$` prefix and round supplied exact amounts half up to three
fractional digits. Terminal period totals add exact amounts before rounding, and
each primary table ends with a per-Surface whole-range row containing `Total` in
the period column and `All` in `Model(s)`, from the validated section total
regardless of period. No cross-Surface total is introduced. A partial monetary
subtotal has `*`; an entirely unpriced nonempty group has `—`; period/model,
period/`All`, and `Total`/`All` notes list priced/total stored Turns and each
nonzero exclusion reason. Native `—`
still means unreported, and native `*` still denotes partial optional-count
coverage. Anthropic renders first with
Turns, Uncached input, Output, Cache create, and Cache read; OpenAI follows with
Turns, Input, Output, Cache write, and Cache read.
Each text section groups Reported-model rows by period and labels the first
column as `Day`, `Week`, `Month`, or `Year`. A period starts with `All` in
`Model(s)`, followed by a horizontal rule and its model breakdown; another rule
separates the next period. Whole-range per-model totals remain JSON-only, while
each primary text table ends with its section's whole-range `Total` in the first
column and `All` in `Model(s)`. A reported zero stays zero; an empty selection is
explicitly labeled, not represented as proof of no consumption.

`--details` adds secondary native tables for the same period totals and
Reported-model breakdowns, plus one de-duplicated terminal-safe list of distinct
Reported-model → Pricing-model resolutions, matched methods, and explicit
unknown/ambiguous outcomes. A match alone does not promise usable rates or native
usage. OpenAI secondary columns are **Reasoning** (`reasoning_tokens`) and
**Reported total** (`total_tokens`, never inferred); Anthropic **Thinking**
(`thinking_tokens`),
**Cache create 5m** (`ephemeral_5m_input_tokens`), and **Cache create 1h**
(`ephemeral_1h_input_tokens`). All retain NULL/zero and reporting coverage, without
normalizing or adding subsets to their parent counts. Static tables show bucket
start dates without clipping or in-progress remarks; those flags remain available
as `range_partial` and `in_progress` in JSON. Optional-count `*` coverage is not a
completeness claim. Identities are ASCII-escaped without surrounding quotes or
truncation; boundary spaces use `\x20` so distinct identities remain visible and
terminal controls or bidi text cannot inject presentation.

`--json` validates the same bounded complete response as text, then writes its
original bytes plus a final newline. Whitespace, valid Unicode, exact decimal
counts, and additive fields survive unchanged. JSON always includes every native
metric; `--details` has no effect on it. Neither switch changes report selection
or adds HTTP parameters, requests, or client aggregation. Case variants cannot
replace required member names, duplicate names after unescaping are rejected at
every level, and invalid UTF-8/unpaired surrogates are errors rather than repaired
identities. Schema, effective selections, native metric presence, arrays, int64
counts, and sum/coverage relationships (including empty sections) must validate
before any stdout output. Pricing provenance, cost coverage at every aggregate,
and row/model matches form one atomic additive extension. A wholly absent
extension identifies an older daemon; partial or dangling recognized pricing
fields are protocol errors. The current pricing object omits the former
presentation-only `context_policy`; clients preserve that legacy member as
unknown additive data. Amounts are canonical exact nonnegative decimal
strings (or the governed `null` for nonempty groups with zero priceable Turns),
and the six canonical int64 coverage strings must partition stored Turns exactly.
Unknown additive fields remain compatible. Errors use stderr and exit 1,
including partial/short writes or failure to write the final newline; success,
including empty, exits 0. Text condenses available pricing provenance to a
`Pricing snapshot` line containing the models.dev content SHA-256 and successful
sync time when present; fetched/fallback and valuation-policy labels are omitted.
No estimated-cost caveat is appended after the tables. A wholly absent pricing
extension produces the exact older-daemon unavailable explanation and `—` cost
cells without fabricated exclusions or local pricing. Raw-Turn export, HTML,
charts, and cross-Surface totals are not provided.

The same listener serves exactly `GET`/`HEAD /usage/v1/report` without inference
authentication or readiness/upstream work. A disabled meter returns
`503 usage_meter_disabled`; an enabled empty report is successful, not disabled.
Failures include `400 invalid_query`, `405 method_not_allowed`,
`422 report_too_large`/`aggregation_overflow`, `429 report_busy`,
`503 usage_unavailable`, and `504 report_timeout`. Responses are JSON with
`Cache-Control: no-store`, `nosniff`, and the ordinary request ID. HEAD follows
the same work/validation contract without a response body.

Fixed safeguards are not flags: 16 KiB raw query; 3,660 selected dates; 4,096
buckets; two admitted handlers with no queue; five seconds of report/encoding
work; native lock waits capped at 100 ms and remaining work; 1,000,000 examined
Turns; 10,000 period/Surface/model groups; 1 MiB per model before transfer and
1 MiB retained distinct model bytes; 8 MiB encoded response/client read; five
seconds for route-local response writing. Admission remains held through writes,
but SQLite is released first. These caps do not isolate inference from shared
CPU/disk or an internet flood, and cannot preempt arbitrary stuck filesystem I/O.
Both native sections share one committed snapshot and all row/group/model/body
budgets apply across the whole request. A failure in either selected section
fails the report, never returning the other as complete. Reports describe
committed best-effort database history (including other writers/process runs),
not a freshness or completeness watermark. Specifically, `generated_at` is the
captured query clock, not a database commit timestamp or freshness/completeness
guarantee. Metric coverage is only within stored Turns, not all consumption.
No writer flush, migration, extra index, or read worker is introduced. Live
file/schema replacement remains unsupported.

## `serve`

| CLI flag (highest precedence) | Environment variable | TOML key | Default (lowest precedence) |
| --- | --- | --- | --- |
| [`--config <PATH>`](#--config) | `COPILOTD_CONFIG` | — | No file |
| [`--shim-responses-item-id-stabilizer-enabled=<BOOL>`](#--shim-responses-item-id-stabilizer-enabled) | `COPILOTD_SHIM_RESPONSES_ITEM_ID_STABILIZER_ENABLED` | `shim-responses-item-id-stabilizer-enabled` | `false` |
| [`--shim-model-override-enabled=<BOOL>`](#--shim-model-override-enabled) | `COPILOTD_SHIM_MODEL_OVERRIDE_ENABLED` | `shim-model-override-enabled` | `false` |
| [`--model-overrides <MAP>`](#--model-overrides) | `COPILOTD_MODEL_OVERRIDES` | `model-overrides` | Empty |
| [`--responses-chat-models <IDS>`](#--responses-chat-models) | `COPILOTD_RESPONSES_CHAT_MODELS` | `responses-chat-models` | Empty |
| [`--shim-usage-meter-enabled=<BOOL>`](#--shim-usage-meter-enabled) | `COPILOTD_SHIM_USAGE_METER_ENABLED` | `shim-usage-meter-enabled` | `false` |
| [`--usage-db-path <PATH>`](#--usage-db-path) | `COPILOTD_USAGE_DB_PATH` | `usage-db-path` | Unix: `<user config dir>/copilotd/usage.db`; Windows: `%LOCALAPPDATA%\\copilotd\\usage.db` |
| [`--usage-pricing-refresh-interval <DURATION>`](#--usage-pricing-refresh-interval) | `COPILOTD_USAGE_PRICING_REFRESH_INTERVAL` | `usage-pricing-refresh-interval` | `24h` |
| [`--shim-nop-enabled=<BOOL>`](#--shim-nop-enabled) | `COPILOTD_SHIM_NOP_ENABLED` | `shim-nop-enabled` | `false` |
| [`--shim-hook-overrun-threshold <DURATION>`](#--shim-hook-overrun-threshold) | `COPILOTD_SHIM_HOOK_OVERRUN_THRESHOLD` | `shim-hook-overrun-threshold` | `1s` |
| [`--anthropic-catalog-model-id-normalization-enabled=<BOOL>`](#--anthropic-catalog-model-id-normalization-enabled) | `COPILOTD_ANTHROPIC_CATALOG_MODEL_ID_NORMALIZATION_ENABLED` | `anthropic-catalog-model-id-normalization-enabled` | `false` |
| [`--codex-catalog-enabled=<BOOL>`](#--codex-catalog-enabled) | `COPILOTD_CODEX_CATALOG_ENABLED` | `codex-catalog-enabled` | `false` |
| [`--codex-catalog-model-aliases <MAP>`](#--codex-catalog-model-aliases) | `COPILOTD_CODEX_CATALOG_MODEL_ALIASES` | `codex-catalog-model-aliases` | Empty |
| [`--codex-auto-review-model <SLUG>`](#--codex-auto-review-model) | `COPILOTD_CODEX_AUTO_REVIEW_MODEL` | `codex-auto-review-model` | Empty |
| [`--codex-auto-review-model-overrides <MAP>`](#--codex-auto-review-model-overrides) | `COPILOTD_CODEX_AUTO_REVIEW_MODEL_OVERRIDES` | `codex-auto-review-model-overrides` | Empty |
| [`--codex-catalog-override-limits=<BOOL>`](#--codex-catalog-override-limits) | `COPILOTD_CODEX_CATALOG_OVERRIDE_LIMITS` | `codex-catalog-override-limits` | `false` |
| [`--codex-catalog-refresh-interval <DURATION>`](#--codex-catalog-refresh-interval) | `COPILOTD_CODEX_CATALOG_REFRESH_INTERVAL` | `codex-catalog-refresh-interval` | `24h` |
| [`--log-level <LEVEL>`](#--log-level) | `COPILOTD_LOG_LEVEL` | `log-level` | `info` |
| [`--log-format <FORMAT>`](#--log-format) | `COPILOTD_LOG_FORMAT` | `log-format` | `text` |
| [`--log-file <PATH>`](#--log-file) | `COPILOTD_LOG_FILE` | `log-file` | Empty (stderr) |
| [`--github-oauth-token-file <PATH>`](#--github-oauth-token-file) | `COPILOTD_GITHUB_OAUTH_TOKEN_FILE` | `github-oauth-token-file` | `<user config dir>/copilotd/github-oauth-token` |
| [`--addr <HOST:PORT>`](#--addr) | `COPILOTD_ADDR` | `addr` | `127.0.0.1:8080` |
| [`--shutdown-timeout <DURATION>`](#--shutdown-timeout) | `COPILOTD_SHUTDOWN_TIMEOUT` | `shutdown-timeout` | `10s` |
| [`--apikey <KEY>`](#--apikey) | `COPILOTD_APIKEY` | `apikey` | Required |
| [`--outbound-timeout <DURATION>`](#--outbound-timeout) | `COPILOTD_OUTBOUND_TIMEOUT` | `outbound-timeout` | `600s` |
| [`--stream-idle-timeout <DURATION>`](#--stream-idle-timeout) | `COPILOTD_STREAM_IDLE_TIMEOUT` | `stream-idle-timeout` | `600s` |
| [`--stream-keepalive-interval <DURATION>`](#--stream-keepalive-interval) | `COPILOTD_STREAM_KEEPALIVE_INTERVAL` | `stream-keepalive-interval` | `15s` |
| [`--write-timeout <DURATION>`](#--write-timeout) | `COPILOTD_WRITE_TIMEOUT` | `write-timeout` | `90s` |
| [`--response-header-timeout <DURATION>`](#--response-header-timeout) | `COPILOTD_RESPONSE_HEADER_TIMEOUT` | `response-header-timeout` | `600s` |
| [`--ws-handshake-timeout <DURATION>`](#--ws-handshake-timeout) | `COPILOTD_WS_HANDSHAKE_TIMEOUT` | `ws-handshake-timeout` | `10s` |
| [`--max-request-bytes <BYTES>`](#--max-request-bytes) | `COPILOTD_MAX_REQUEST_BYTES` | `max-request-bytes` | `33554432` (32 MiB) |
| [`--max-buffered-response-bytes <BYTES>`](#--max-buffered-response-bytes) | `COPILOTD_MAX_BUFFERED_RESPONSE_BYTES` | `max-buffered-response-bytes` | `33554432` (32 MiB) |
| [`--github-oauth-token <TOKEN>`](#--github-oauth-token) | `COPILOTD_GITHUB_OAUTH_TOKEN` | `github-oauth-token` | Empty |
| [`--startup-mint-retries <COUNT>`](#--startup-mint-retries) | `COPILOTD_STARTUP_MINT_RETRIES` | `startup-mint-retries` | `3` |
| [`--vscode-version <VERSION>`](#--vscode-version) | `COPILOTD_VSCODE_VERSION` | `vscode-version` | `1.148.0` |
| [`--plugin-version <VERSION>`](#--plugin-version) | `COPILOTD_PLUGIN_VERSION` | `plugin-version` | `0.48.1` |
| [`--copilot-integration-id <ID>`](#--copilot-integration-id) | `COPILOTD_COPILOT_INTEGRATION_ID` | `copilot-integration-id` | `vscode-chat` |
| [`--github-api-version <VERSION>`](#--github-api-version) | `COPILOTD_GITHUB_API_VERSION` | `github-api-version` | `2025-04-01` |
| [`--impersonation-refresh-interval <DURATION>`](#--impersonation-refresh-interval) | `COPILOTD_IMPERSONATION_REFRESH_INTERVAL` | `impersonation-refresh-interval` | `24h` |

## Options

### `--config`

Selects the optional TOML configuration file. The flag path overrides the
environment path.

### `--log-level`

Sets the minimum log level: `debug`, `info`, `warn`, or `error`.

### `--log-format`

Selects `text` or `json` structured logs.

### `--log-file`

Writes logs to this file; an empty value writes to standard error.

### `--github-oauth-token-file`

Sets the raw GitHub OAuth token file that `login` writes and `serve` reads.

### `--addr`

Sets the proxy listen address. Port `0` requests an automatically assigned
port.

### `--shutdown-timeout`

Sets the positive grace period for shutdown drain before a forced close. On
shutdown, in-flight HTTP requests (including SSE streams) and WebSocket sessions
drain together under this one grace period, so a long SSE stream does not delay
WebSocket `1001` close frames. If the period expires with only timeouts, the
surviving connections are force-closed, a warning is logged, and the process
still exits `0`; a genuine shutdown error exits `1`. When the Usage meter is
enabled, the store receives one fresh timeout of the
same length only after server drain returns. The default can therefore allow
about `20s` of HTTP/WebSocket plus SQLite coordinator wait in total: up to `10s`
for drain and then up to `10s` for final usage flush and native cleanup. The
terminal structured log write is synchronous; a stuck configured log destination
can extend return beyond this native-work bound.

### `--apikey`

Sets the secret clients must send as `Authorization: Bearer <KEY>` or
`x-api-key: <KEY>`.

### `--outbound-timeout`

Sets the positive total backstop for buffered upstream responses and
model-catalog fetches.

### `--stream-idle-timeout`

Limits genuine upstream silence on a streaming response. The default is `600s`,
matching the other two upstream bounds.

### `--stream-keepalive-interval`

Sets the idle interval before copilotd emits an OpenAI stream keepalive.

### `--write-timeout`

Limits each downstream HTTP write and each WebSocket write in either direction.

### `--response-header-timeout`

Limits how long HTTP forwarding waits for upstream response headers.

### `--ws-handshake-timeout`

Limits the upstream WebSocket handshake.

### `--max-request-bytes`

Caps inbound HTTP request bodies and each WebSocket message in either direction;
values must be positive.

### `--max-buffered-response-bytes`

Caps model-catalog response bodies and upstream response bodies processed by a
buffered-response shim; values must be positive. Enabling the Usage meter adds a
buffered hook to Anthropic Messages and OpenAI Responses, so an over-cap
qualifying or non-qualifying non-SSE identity-encoded response on either Route
returns `502` before commitment. With no other buffered hook and the meter
disabled, the same response remains on the unbuffered passthrough path.

### `--anthropic-catalog-model-id-normalization-enabled`

Replaces dots with hyphens in provider-shaped Anthropic catalog IDs when Copilot
reports `vendor:"Anthropic"` and the ID begins `claude-`; for example,
`claude-opus-4.8` becomes `claude-opus-4-8`. Other vendors and non-Claude IDs
remain verbatim. The catalog's `first_id` and `last_id` use the same normalized
IDs. This setting affects only `/anthropic/v1/models`; inference requests and
responses remain unchanged. If normalization would produce duplicate model IDs,
the catalog fails closed with HTTP `502` instead of emitting ambiguous IDs.
Disabled by default, preserving Copilot's IDs.

### `--shim-nop-enabled`

Enables the canonical no-op response shim.

### `--shim-responses-item-id-stabilizer-enabled`

Enables the opt-in OpenAI Responses item-id stabilizer shim. When enabled, it
pins one genuine upstream item `id` per `output_index` on the `/responses` SSE
and WebSocket transports and rewrites the later id-bearing events on that index
to it; no id is minted, and any payload it cannot confidently rewrite is
forwarded verbatim. Scoped to the OpenAI `/responses` endpoint, so every other
surface is untouched. Disabled by default, leaving both transports
byte-for-byte verbatim.

### `--shim-model-override-enabled`

Enables the opt-in, request-only Model override Shim (`model-override`), which
sends an operator-selected upstream model ID in place of the model a client
requests, according to [`--model-overrides`](#--model-overrides). Disabled by
default: no request changes, even when the map holds rules. Enabled with an empty
map, it also changes nothing. The policy is recorded in
[ADR-0020](docs/adr/0020-request-only-model-overrides.md).

### `--responses-chat-models`

Comma-separated, case-sensitive Copilot model IDs for which
`POST /openai/v1/responses` uses Copilot's `/chat/completions`. Selection uses
the unique top-level `model` after any request-only Model override. An empty
list disables the adapter. Use the raw `GET /models` catalog to check the
upstream ID and its advertised routes.

```toml
responses-chat-models = "gemini-4-neon"
```

Use the ordinary copilotd OpenAI base URL and inbound API key. For Codex set
`wire_api = "responses"` and `supports_websockets = false` on its provider.
With the Codex catalog enabled, start `codex` and choose **Gemini 4 Neon** from
`/model`. The inline command `/model gemini-4-neon --reasoning=medium` switches
the current session. You can also start directly with
`codex -m gemini-4-neon -c model_reasoning_effort=medium`.
The picker lists each configured ID that Copilot marks selectable and advertises
on Chat Completions. Added entries use Codex's generic coding instructions,
Copilot's model name, available reasoning levels and limits, and HTTP transport.
Provider-shaped catalogs and WebSocket sessions use their native contracts.

The adapter handles full-history input, text and image messages, function and
custom tools, namespaces, tool outputs, buffered JSON and streaming. It
allocates stable IDs for the Responses objects in a turn and preserves Copilot
tool-call IDs for replay. It reports token counts when supplied by Chat.
Translated turns share Chat's unmetered policy. The buffered response cap also
bounds the output retained to assemble a translated stream.

Clients must supply the conversation history on each request. On an in-session
model switch, Chat receives the current tool definitions and the earlier
messages, function calls and results. Historical tool registry lookups and
provider-private reasoning tokens are omitted. Stored responses,
`previous_response_id`, background work, and hosted tool execution are
unavailable on this route. Optional hosted web search is omitted from automatic
tool selection. Explicit requests for hosted tools receive HTTP 400. Each
accepted turn makes one upstream inference call. See [ADR-0021](docs/adr/0021-chat-backed-http-responses.md).

### `--model-overrides`

Sets the Model override map as a comma-separated string of
`SOURCE_MODEL_ID=TARGET_MODEL_ID` pairs. The default is an empty map. For
example, to send requests for Sol to its Fast variant:

```toml
shim-model-override-enabled = true
model-overrides = "gpt-5.6-sol=gpt-5.6-sol-fast"
```

The map can also be supplied through `COPILOTD_MODEL_OVERRIDES` or
`--model-overrides`, and the switch through
`COPILOTD_SHIM_MODEL_OVERRIDE_ENABLED` or `--shim-model-override-enabled`.

Parsing follows the other map settings. Surrounding whitespace and empty comma
segments are ignored, and each non-empty segment splits on its first `=`. A
missing `=`, an empty source or target, a source repeated after trimming, or an
ID that is not valid UTF-8 fails configuration resolution before the server
binds, even while the Shim is disabled. Every supplied TOML, environment, and
flag layer is parsed eagerly; among valid layers, flag > environment > TOML >
default precedence replaces the complete map, and layers are never merged.
Self-mappings are accepted no-ops. Rules are not checked against Copilot's
models.

**Matching.** Each request receives one exact, case-sensitive lookup of its
decoded model ID, and the result is never looked up again. With `A=B,B=C`, a
request for `A` is sent as `B` and a request for `B` as `C`; reciprocal rules
cannot loop. The request's model string is not trimmed or normalized before the
lookup. There are no wildcard, prefix, pattern, or per-Surface rules.

**Where it applies.** The rule replaces the unique top-level string `model` in:

- Anthropic Messages (`/anthropic/v1/messages`) and Count Tokens
  (`/anthropic/v1/messages/count_tokens`) requests;
- OpenAI Responses (`/openai/v1/responses`) and Chat Completions
  (`/openai/v1/chat/completions`) HTTP requests, buffered or streaming;
- OpenAI Responses WebSocket Text Messages whose unique top-level `type` is
  `response.create`.

Only that JSON value changes. Field order, whitespace, unknown and duplicate
fields, numeric spellings, nested `model` fields, and prompt text are forwarded
byte-for-byte. Each request and Message is handled independently: a WebSocket
turn without a model is never given one from an earlier turn.

**Passthrough, not enforcement.** A request is forwarded unchanged when it is
malformed, is not a single JSON object, has trailing content, nests JSON deeper
than the decoder's 10,000-level limit (as RFC 8259 section 9 permits), or lacks
a unique, losslessly decodable string `model` (missing, `null`, non-string, or
duplicated). Other WebSocket events, ambiguous or missing `type` fields, and
Binary Messages are also unchanged. The Shim never rejects a request, drops a
Message, retries, or ends a session. It is a convenience, not an access-control
or routing-enforcement boundary: a request it cannot interpret reaches Copilot
exactly as the client sent it.

**Authoritative rules, no fallback.** A rule applies even when its source is
itself a live Copilot model, which is then shadowed under that ID for supported
requests. Targets are not checked for availability or compatibility. When
Copilot rejects a target, its error is forwarded under the existing transport
behavior; the source is never retried. Changing a model ID does not translate a
request between protocols, so a target must accept the requesting Surface's
payload.

**Catalogs and responses are unchanged.** Rules do not add, hide, or alter any
catalog entry, Codex catalog alias, metadata, limits, or reviewer field, or the
raw `/models` response; a rule neither advertises its source nor hides its
target. A Codex reviewer selection is simply subject to the same rule when a
client later requests it. Operators own any mismatch between advertised metadata
or limits and their chosen target. Responses, including model IDs, native usage,
service tier, and errors, are Copilot's. With the Usage meter enabled, an HTTP
Turn's Requested model is the substituted ID sent upstream, while its Reported
model and service tier still come from the completion; WebSocket Turns still
have no Requested model. No tier is inferred from a rule or a target's name.

### `--shim-usage-meter-enabled`

Enables best-effort recording of native token counts to the SQLite file selected
by [`--usage-db-path`](#--usage-db-path). It is off by default: disabled `serve`
and `login` do not open a database, create usage files, start a usage writer,
install a metering hook, register pricing, or make a models.dev request.

When enabled, `serve` registers the memory-only `usage_prices` cached value before
cache priming. It starts from the identified vendored `models.dev/api.json` floor,
refreshes best effort, and retains last-good on fetch or validation failure. The
selected original-provider namespaces are OpenAI, Anthropic, Google, and xAI.
Context selection is data-driven rather than provider-specific: every Turn
selects the Pricing model vector at the greatest threshold strictly below
complete native input. Structured `tiers[].tier.size` is authoritative;
deprecated `context_over_200k` is a strict 200,000-token fallback only when
structured tiers are absent. OpenAI uses complete `input_tokens`; Anthropic uses
checked uncached input plus cache creation plus cache read. Selected rows never
inherit omitted optional rates from another row.

For OpenAI only, the accepted models.dev projection also admits at most one Fast
declaration from `experimental.modes`. A completed response tier equal to `fast`
or `priority` under ASCII-only case folding selects that declaration; `default`,
missing, empty, unrecognized, or Fast evidence without a declaration uses normal
base/context rates. Base-band Fast rates are explicit. At a selected context
tier, each available category is derived exactly from the same model and snapshot
as `Fast base × normal context / normal base`; no cross-category/model factor is
borrowed and no result is rounded. Missing operands, zero normal-base
denominators, non-terminating decimals, or results outside the Rate bounds leave
the category unavailable and use existing `missing_rate` coverage when required.
This can estimate combinations without published OpenAI comparators and does not
claim provider availability or billing. Flex, Scale, Ultrafast, Batch, and other
modes remain normal-pricing fallback.

Prices are current benchmark inputs, never persisted tariff history or Copilot
billing. Refresh failure is visible in `/readyz` but does not change readiness,
inference, or native Usage report availability. The existing version-1 report
protocol exposes the captured dataset/content identity/source/success time,
exact USD priced-Turn subtotals and exclusion coverage at all aggregate levels,
and row/model pricing matches. Report requests use the already captured local
value and never fetch pricing.

**Enabling this flag also exposes unauthenticated aggregate Usage reports on
`serve --addr`, including non-loopback/public bindings.** Anyone with network
reachability can read models, activity history, estimated current valuation, and
pricing coverage at `/usage/v1/report`. Inference API keys do not protect this
local path, and neither missing CORS nor
private SQLite files are HTTP access controls. Other local users, DNS rebinding,
and reachable browser/local-network actors remain part of this deliberate
exposure. Protect the listener/path with binding, firewall, or reverse-proxy
policy; inference-only reverse-proxy authentication does not automatically
protect reports. See [`usage`](#usage) for supported selections and presentations.

**The Usage meter covers buffered and SSE Anthropic Messages plus buffered, SSE,
and WebSocket OpenAI Responses.** Chat Completions is unmetered even when this
flag is enabled. Upstream usage passes through; copilotd neither adds
`stream_options.include_usage` nor records Chat Turns. Requested-model
attribution covers only the four HTTP buffered/SSE paths; WebSocket rows always
have `requested_model IS NULL`. Each of the three OpenAI paths also observes the
same completed Response's optional top-level `service_tier`.

Both native tables keep `model` as the unchanged **Reported model** from the
upstream completion. The nullable `requested_model` is the **Requested model**:
the exact decoded string in the top-level, case-sensitive `model` property of
the final upstream-bound HTTP request, after earlier request-side Shims. It is
not necessarily the original client selection and is not proof of upstream
receipt or acceptance. For example, a request for `gpt-5.6-sol-fast` can complete
with reported `model = 'gpt-5.6-sol'`; both names are retained independently.

Strings are not trimmed, case-folded, normalized, or resolved through Catalogs,
Codex aliases, or metadata sources. An explicit `""` is stored as an empty string,
not SQL `NULL`. Missing, null, wrong-typed, malformed/non-object requests
(including invalid UTF-8), and ambiguous duplicate top-level `model` members yield
`NULL`, as does a `model` string that cannot be decoded losslessly, such as one
with a lone surrogate escape; nested or differently
cased keys are not sources. Unknown attribution does not reject the request,
backfill a required response field, or prevent an otherwise-eligible row. The
meter observes once and retains only the optional model string, never the prompt
or full request body. Every qualifying observation for that HTTP request shares
that metadata, without inheriting from another request.

`openai_turn.service_tier` is separate nullable completion evidence. A unique
exact top-level Response string is decoded and stored verbatim: `""` remains an
empty SQL string, and unknown future values, whitespace, controls, and Unicode
are not normalized. Missing or JSON `null` is SQL `NULL`; wrong types, duplicate
exact decoded keys, invalid UTF-8, and malformed surrogate escapes also make only
this optional evidence unavailable. Nested and differently cased members do not
count. The response is authoritative: `service_tier = 'default'` is retained even
when the request selected priority/Fast or the Requested model ends in `-fast`.
There is no fallback from request intent, Requested/Reported model, Catalogs,
aliases, or configuration, and no earlier-event or WebSocket client-message
state.

A buffered Anthropic row requires one self-contained object whose `type` is
`"message"`, with its own non-empty `id` and reported `model`, a non-empty string
`stop_reason`, and valid nonnegative integer `usage.input_tokens` and
`usage.output_tokens`. Stop reasons are not enumerated: `tool_use`, `max_tokens`,
and unfamiliar future non-empty reasons remain eligible. The meter preserves
these Anthropic-native values without normalization:

- `input_tokens`, the uncached remainder;
- `cache_creation_input_tokens` and `cache_read_input_tokens`, which are additive
  to that remainder;
- `cache_creation.ephemeral_5m_input_tokens` and
  `cache_creation.ephemeral_1h_input_tokens`, TTL subsets inside cache creation;
- `output_tokens`, the complete output count; and
- `output_tokens_details.thinking_tokens`, a re-tokenized subset already inside
  output.

Anthropic SSE keeps one accumulator per HTTP Shim instance. It routes only
`message_start`, `message_delta`, `message_stop`, and `error` frames by advisory
frame type, decodes their joined `data:` payload, and requires the decoded type
to agree. The start supplies the upstream message identity and reported model;
usage may be absent there and completed by later deltas. Each field is cumulative:
the last numeric report wins, while omission or explicit `null` preserves an
earlier report including zero. A valid `message_stop` submits only an active,
unpoisoned candidate with both required counts and then clears that candidate;
a duplicate stop or a stream without a stop submits nothing. Malformed relevant
events, invalid reported counts, conflicting starts, and upstream errors
permanently poison only that HTTP instance. They do not fault or rewrite the
stream, and no stream finalizer manufactures a completion.

Live Anthropic-through-Copilot compatibility remains unverified because the
evidence account lacked Anthropic model access. This parser is grounded in the
exact official Messages Create contract and explicitly generated fixtures; those
fixtures are not recorded Copilot responses. Beta variable-cardinality
`usage.iterations[]` remains excluded pending a separate schema/cardinality
review.

An OpenAI row requires a self-contained response object with its own non-empty
`id` and reported `model`, `status: "completed"`, and valid nonnegative integer
`usage.input_tokens` and `usage.output_tokens`. Buffered JSON validates that
object directly. SSE observes only `response.completed` frames, extracts their
joined `data:` payload (including repeated fields and CRLF framing), requires the
decoded event type to agree, and validates the nested `response` with the same
predicate. WebSocket observes each upstream server Message directly, validates
the same self-contained `response.completed` envelope without using the SSE pump,
and installs no client-message hook. Neither streaming observer fills fields
from an earlier event or the client request.
The meter also preserves these OpenAI-native fields when reported:

- top-level `service_tier` as separately scoped nullable response metadata;
- `input_tokens_details.cached_tokens` and
  `input_tokens_details.cache_write_tokens`, both subsets already inside complete
  `input_tokens`;
- `output_tokens_details.reasoning_tokens`, a subset already inside complete
  `output_tokens`; and
- provider-reported `total_tokens`, without recalculation.

For both Surfaces, optional numeric reports remain nullable: omitted or `null`
values become SQL `NULL`, while a reported zero stays zero. Eligibility validates
JSON types, required presence, nonnegative values, and the signed 64-bit range;
it does not add cross-field arithmetic consistency checks. Malformed, incomplete,
error, or irrelevant payloads simply produce no row. The reported response model
is stored verbatim; requested model names, Catalog normalization, Codex aliases,
and metadata sources are never used as fallback or mapping inputs.

Each row also records local completion-observation time as canonical `at_ms` plus
generated millisecond UTC `at_utc`, inbound `request_id` (empty only when
unavailable), upstream object identity as `message_id` or `response_id`, the
applicable `transport` (`buffered` or `sse` for Anthropic; `buffered`, `sse`, or
`websocket` for OpenAI), and a zero-based submission-attempt `turn_index`. One
WebSocket shim instance captures the handshake `request_id` once and uses it for
every qualifying Turn even though
message execution uses a session-rooted context; unavailable construction
correlation stays empty. It does not store prompts, generated content, API keys,
GitHub OAuth tokens, or Copilot tokens.

The GitHub Copilot Surface, raw `/models`, provider/Codex Catalogs, and
`/v1/messages/count_tokens` are not metered. Built-in calendar native-Surface aggregation
is available through [`usage`](#usage); Copilot billing reconciliation,
historical tariffs, automatic pruning, per-key attribution, and other non-token
usage projection remain out of scope. Reports project only in-range text
`service_tier` values of at most eight bytes as ephemeral pricing lookup evidence;
they neither export nor group the raw tier. Longer/non-text/unknown values use
normal fallback and remain unchanged for external SQLite inspection.
External SQLite tooling still supports either native table, for example:

```sh
sqlite3 "$USAGE_DB" \
  'SELECT at_utc, quote(requested_model) AS requested_model, model, input_tokens, output_tokens FROM anthropic_turn ORDER BY at_ms DESC;
   SELECT at_utc, quote(requested_model) AS requested_model, model, quote(service_tier) AS service_tier, input_tokens, output_tokens FROM openai_turn ORDER BY at_ms DESC;'
```

`quote(...)` makes SQL `NULL` visibly different from the empty string `''` in
ordinary SQLite text output. Use a SQLite API and scan `service_tier` as TEXT when
inspecting embedded NUL exactly; `quote()` display is not faithful for that case.

Enabling this setting changes non-SSE forwarding even when a body is an error or
is not JSON: every non-SSE response with no `Content-Encoding`, or exactly one
trimmed case-insensitive `identity` value, is read in full under
`--max-buffered-response-bytes` before the parser can decline it. This delays
response commitment and recomputes `Content-Length`. An ordinary buffered read
failure returns `502`, timeout returns `504`, and client cancellation adds no new
response. Unsupported, repeated, list-valued, or explicitly empty encodings
bypass the buffered meter and remain opaque. Payload bytes are unchanged when a
hook runs; whole-wire neutrality is not promised.

For both SSE paths, transport selection follows the typed Endpoint and upstream
`Content-Type`, not the inbound `stream` field. An unsupported SSE
`Content-Encoding` still returns the existing pre-hook `502`. Each observer
returns every frame with its exact original `Raw` bytes and structure; neither
holds, drops, coalesces, rewrites, or finalizes frames. The OpenAI WebSocket
observer likewise always emits each original server Message with the same kind
and data. It retains only captured correlation plus a submission ordinal: no
response map, usage accumulator, overlap guard, or per-session sum. Interleaved,
malformed, failed, incomplete, and error Messages cannot contaminate a later
valid completion.

Observation happens before downstream writing. A row can remain after a client
write failure or an outer Shim failure, and duplicate qualifying observations
are not deduplicated. A clean SSE terminal may instead be `response.failed`,
`response.incomplete`, or `error` and produce no row; a WebSocket session can fail
after preserving earlier successful-completion rows. Conversely, failed,
incomplete, cancelled, malformed, or unparseable responses and queue/storage
loss can omit real consumption. Application completion, usage availability, and
downstream delivery are independent; WebSocket summaries describe a session, not
every inference Turn, and the database and logs are not exhaustive or
billing-grade accounting.

### `--usage-db-path`

Selects the Usage meter's private local SQLite main file. On Unix the default is
`<os.UserConfigDir()>/copilotd/usage.db`; on Windows it is
`%LOCALAPPDATA%\\copilotd\\usage.db`, deliberately not roaming AppData. If the
OS base cannot be resolved, the default is relative `copilotd/usage.db`.
Changing `--github-oauth-token-file` does not move the usage database. If the
default is network-mounted or synchronized, override it with a genuinely local
path: network shares and live roaming/synchronized copies are unsupported. The
resolved path is treated as a literal filename, not a driver DSN; punctuation
such as `?`, `%`, or `file:` cannot introduce SQLite query parameters.

When metering is enabled, startup validates the destination and migrates before
binding. Failure is fatal rather than silently disabling requested recording.
Schema version 3 retains migration 2's nullable `requested_model TEXT` on both
STRICT native tables and appends nullable `service_tier TEXT` only to
`openai_turn`. Historical rows keep all values and acquire `NULL`; Anthropic
schema is unchanged by migration 3. Fresh, v1-upgraded, and v2-upgraded databases
reach the same schema, and reopening is a no-op. All pending DDL and the version bump
commit atomically or roll back together. **Stop all existing writers before
starting a binary that upgrades the schema**; mixed-version online upgrades are
not supported. An older binary refuses a newer schema rather than writing to it.
On Unix, a missing final parent is created at `0700`, a missing main file is
exclusively pre-created at `0600`, and existing shared parents, permissive main
files, symlinks, and non-regular destinations are refused without chmod or
truncation. The private parent protects SQLite-created `usage.db-wal` and
`usage.db-shm` sidecars. Windows uses best-effort exclusive creation and regular
file checks; Go mode bits do not establish or certify Windows ACLs, sidecar ACL
inheritance, reparse-point handling, or native runtime behavior.

The store uses one dedicated connection, WAL, and `synchronous=NORMAL`. External
readers are supported while serving; stop every writer for upgrades, retention,
or backup. Back up a consistent stopped database or use SQLite-aware backup
tooling—never copy a live main file without its WAL state. No down migration or
automatic retention exists; operators own growth, pruning, backups, and restore.
Keep the main, WAL, and SHM artifacts together.

A 1024-record in-memory queue, bounded transaction batches, and an approximately
one-second timer keep SQLite work outside hooks. The timer is a flush target, not
a one-second loss bound: backlog or an uncommitted transaction can exceed it,
and WAL/NORMAL does not guarantee recent commits survive process kill, OS crash,
or power loss. Full queues, runtime write failure, forced shutdown, and stuck
storage can lose rows. Failed or ambiguously committed batches are counted and
not replayed; the writer continues with later batches. Runtime levels describe
live consequence rather than cumulative history: contained loss/queue pressure
is `Warn`, consecutive current write failure is `Error`, and a later confirmed
commit records recovery instead of leaving future reports at `Error`. Shutdown
cuts off
admission after server drain, attempts a bounded final flush under the fresh
`--shutdown-timeout`, and publishes aggregate queue, write, late, final-flush,
and cleanup status while logging remains alive. Runtime and final store records
are serialized so the final aggregate is terminal. Its counters are snapped
immediately before publication; calls completed while waiting for native cleanup
or an earlier runtime log are included, while later calls are outside that
snapshot. The SQLite/native wait is bounded, but synchronous `slog.Handler` I/O
is not deadline-aware. There are no public queue-depth or flush-interval tuning
settings.

### `--usage-pricing-refresh-interval`

Sets the best-effort cadence for refreshing the public
`https://models.dev/api.json` pricing cached value while the Usage meter is
enabled. The default is `24h`; `0` pins the identified embedded floor and makes
no pricing request. Negative values are rejected before binding. When
`--shim-usage-meter-enabled=false`, no pricing value is registered and no
pricing request or report extension is produced.

Each attempt uses a dedicated credential-free, redirect-refusing HTTP client, a
five-second request context, and an 8 MiB decoded-body limit. Accepted bytes must
contain all four selected original-provider sections and satisfy the bounded
identity, decimal, and tier projection. Failure holds last-good (or the floor
when cold), remains non-readiness-gating, and does not persist runtime bytes.

### `--shim-hook-overrun-threshold`

Sets the one global duration after which a still-running post-commit Shim hook
becomes a **Hook overrun**. The default is `1s`; `0` disables monitoring, and
negative values are rejected before the server binds. This setting applies to
all monitored SSE and WebSocket hook roles — there are no per-role or
per-registration overrides. Monitoring reports threshold crossings but never
bounds, interrupts, or cancels hook execution.

### `--codex-catalog-enabled`

Serves a Codex-shaped model catalog on `/openai/v1/models` when the request has
a `client_version` query key; an empty or valueless key also counts. Requests
without the key keep the provider-shaped OpenAI catalog. This is the only
switch: no alias, reviewer, or live-limit setting is required.

The native entries are the intersection of picker-visible,
Responses-forwardable Copilot models and the accepted official Codex catalog,
in Copilot order. Each selected entry is re-emitted field-for-field, including
its official `auto_review_model_override`. Models enabled through
[`responses-chat-models`](#--responses-chat-models) can add picker entries using
Codex's generic model settings. An empty membership returns
`{"models":[]}`. Enabling the catalog opts into the accepted release's complete
prompt and behavior metadata, even when it differs from the client's bundled
catalog.

Catalog aliases, reviewer settings, and the live-limit overlay are optional
add-ons that alter only their own fields. They are inert while this setting is
`false`. While it is `true`, the Codex models cached value is registered,
refreshed on `--codex-catalog-refresh-interval`, and reported by `/readyz`.

### `--codex-catalog-model-aliases`

Sets explicit Codex catalog aliases as a comma-separated string of
`LIVE_COPILOT_MODEL_ID=OFFICIAL_CODEX_METADATA_SOURCE` pairs. The default is an
empty map. For example:

```sh
copilotd serve \
  --codex-catalog-enabled \
  --codex-catalog-model-aliases 'gpt-example-alias=gpt-example' \
  --codex-auto-review-model-overrides \
    'gpt-example-alias=gpt-example-alias'
```

The left side is a real Copilot model ID that Codex selects and sends unchanged
to `/responses`; this setting itself never rewrites an inference request, though
an enabled [Model override](#--model-overrides) rule naming the alias still
applies. The right
side is used only as a metadata source. It must name a complete entry in the
current accepted official Codex catalog, but it need not be live in Copilot.
The example's per-main-model override also demonstrates valid self-review by
the served alias.

The same map can be supplied through
`COPILOTD_CODEX_CATALOG_MODEL_ALIASES` or the flat TOML string key:

```toml
codex-catalog-model-aliases = "gpt-example-alias=gpt-example"
```

Matching is exact and case-sensitive. Surrounding whitespace and empty comma
segments are ignored, and each non-empty segment splits on its first `=`. A
missing `=`, empty alias, empty source, duplicate alias, or alias-to-itself map
fails configuration resolution before the server binds. Every supplied TOML,
environment, and flag layer is parsed eagerly, so a malformed lower-precedence
value remains an error even when a higher layer is valid. Among valid layers,
flag > environment > TOML > default precedence replaces the complete map;
layers are never merged. A non-empty map is valid but inert while
`--codex-catalog-enabled=false`, allowing staged rollout.

An alias is emitted only while Copilot reports it as picker-visible and
Responses-forwardable and its metadata source exists in the accepted Codex
catalog. Exact official metadata wins if Codex later publishes the alias slug.
Every configured mapping that is not applied produces one `Warn` record per
Codex catalog request with `model`, `metadata_source`, and `skip_reason`:

- `alias_not_forwardable`: the live Copilot-forwardable set lacks the alias;
- `metadata_source_missing`: the accepted Codex catalog lacks its source; or
- `shadowed_by_official`: Codex now has an exact entry for the alias, so that
  official entry is still served with ordinary reviewer/live-limit mutations.

A `shadowed_by_official` warning repeats on every Codex catalog request until
the superseded mapping is removed. The other two conditions omit only the
affected alias. An accepted source's own client gates and behavior remain
authoritative, including `minimal_client_version`, visibility, priority,
reasoning presets, service tiers, prompts, tool policy, and model messages.
The operator owns the compatibility assertion between those values and the
real alias model; copilotd validates source existence and completeness, not
behavioral suitability. Because those gates come from the source, they can
leave an alias hidden or unsuitable for a particular Codex client even though
the mapping applied successfully; that condition produces no `skip_reason`
warning.

Complete-source fidelity can give the source and alias duplicate picker labels
and ranking. Under client/catalog version skew, an alias can therefore change
the default selected model. Operators should choose compatible sources and
account for both effects during rollout. The alias also disappears safely if
live eligibility or source availability is later lost; no official cached
Codex bytes are edited or persisted.

### `--codex-auto-review-model`

Injects the model slug as Codex's auto-review model when its served slug belongs
to the complete emitted Codex membership, including resolved exact official
entries and Codex catalog aliases. The injected value replaces the entry's
official `auto_review_model_override` and takes precedence over Codex's provider
default. If the reviewer is not emitted, copilotd leaves the official field
unchanged and warns once per affected main model on each Codex catalog request.
Without a configured reviewer, every entry keeps its official field. As of Codex
0.153.4, command-auth providers default to `gpt-5.6-luna`; an explicit value
remains useful for stable routing across Codex versions and changing Copilot
lineups.

### `--codex-auto-review-model-overrides`

Sets per-main-model reviewers as a comma-separated string of `MAIN=REVIEWER`
pairs. The default is the empty string. For example:

```sh
copilotd serve --codex-auto-review-model-overrides \
  'gpt-5.4=gpt-5.4-mini,gpt-5.6-sol=gpt-5.4'
```

For each advertised main model, its per-model override wins; models without an
override fall back to `--codex-auto-review-model`, and keep their official
reviewer field when that is empty. A configured per-model entry is
authoritative: if its reviewer cannot be advertised, copilotd skips that
injection, leaves the official field unchanged, and warns instead of silently
using the global reviewer.

The exact configuration precedence is flag > environment variable > TOML file >
default. Every supplied layer must contain a valid override string; a malformed
TOML or environment value fails configuration resolution even when a valid
higher-precedence value is also supplied. Among valid layers, the
highest-precedence layer supplies the complete map, which is replaced wholesale
rather than merged across layers. The environment variable is
`COPILOTD_CODEX_AUTO_REVIEW_MODEL_OVERRIDES`, and the flat TOML string key is
`codex-auto-review-model-overrides`.

Surrounding whitespace is ignored, and empty comma-separated segments are
tolerated, including a trailing or doubled comma. Any non-empty segment with a
missing `=`, empty main-model slug, or empty reviewer slug fails configuration
resolution before the server binds; duplicate main-model slugs also fail fast.

### `--codex-catalog-override-limits`

Reports live Copilot prompt and context limits in the Codex catalog instead of
the vendored Codex limits.

### `--codex-catalog-refresh-interval`

Sets the best-effort cadence for checking the latest stable `openai/codex`
release, resolving its tag to a commit, and refreshing Codex's `models.json`
cached value from that commit. The default is `24h`;
`0` disables outbound refresh and pins the enabled catalog to its embedded
fallback. Negative values are rejected. When `--codex-catalog-enabled=false`,
the cached value is not registered and no Codex release request is made.

### `--github-oauth-token`

Supplies the GitHub OAuth token inline. This secret takes precedence over the
token file.

### `--startup-mint-retries`

Sets retries after the initial Copilot-token mint attempt for transient
failures; `0` disables retries.

### `--vscode-version`

Sets the bare VS Code version fallback used for Copilot client impersonation
when runtime discovery has no value.

### `--plugin-version`

Sets the bare Copilot Chat extension version fallback used for impersonation
when runtime discovery has no value.

### `--copilot-integration-id`

Sets the upstream `Copilot-Integration-Id` header.

### `--github-api-version`

Sets the upstream `X-GitHub-Api-Version` header.

### `--impersonation-refresh-interval`

Sets the runtime VS Code and Copilot Chat version rediscovery cadence; `0`
disables discovery.

### `--github-client-id`

Sets the GitHub device-flow OAuth application client ID, typically overridden
for GitHub Enterprise Server.

### `--github-scope`

Sets the non-empty OAuth scope requested during GitHub device flow.
