# Configuration

Configuration precedence runs left to right in the tables below: command-line
flag > environment variable > selected TOML file > built-in default.

Flags must follow `copilotd serve`, `copilotd login`, or `copilotd usage`. No
configuration file is loaded automatically; select one with `--config` or
`COPILOTD_CONFIG` using the flat TOML keys below. Durations accept any Go
duration syntax (e.g. `500ms`, `30s`, `5m`, `24h`); quote durations and other
strings in TOML. Defaults below match `copilotd serve --help`.

Comma-separated `KEY=VALUE` map settings (`--model-overrides`,
`--codex-catalog-model-aliases`, `--codex-auto-review-model-overrides`) ignore
surrounding whitespace and empty comma segments, split each pair on its first
`=`, validate every supplied layer eagerly before binding (failing on syntax
errors or duplicate keys), and replace the full map at the winning precedence
layer rather than merging across layers.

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

One-shot HTTP client that queries a running daemon's `GET /usage/v2/report`
handler rather than reading SQLite directly. It ignores unrelated keys in a
shared `--config` file, takes no positional arguments, and exits `0` on a
complete report (including empty) or `1` on error.

**Upgrading from v1?** [Back up the database](#--usage-db-path) before
starting the new daemon. Upgrade the CLI too: `/usage/v1/report` now returns
`410 Gone` with upgrade instructions. A new CLI that gets `404` on v2 asks you
to upgrade the daemon or check `--endpoint`; it never falls back to v1.
Replace `--surface anthropic` with `--protocol messages` and `--surface openai`
with `--protocol responses`. The removed `--surface` flag is an error;
`COPILOTD_SURFACE` and TOML `surface` are ignored, so update them too or the
report may include both Protocols.

| CLI flag | Environment variable | TOML key | Default |
| --- | --- | --- | --- |
| `--endpoint <URL>` | `COPILOTD_ENDPOINT` | `endpoint` | `http://127.0.0.1:8080` |
| `--period <PERIOD>` | `COPILOTD_PERIOD` | `period` | `day` |
| `--since <DATE>` | `COPILOTD_SINCE` | `since` | Omitted |
| `--until <DATE>` | `COPILOTD_UNTIL` | `until` | Omitted |
| `--timezone <NAME>` | `COPILOTD_TIMEZONE` | `timezone` | Omitted |
| `--protocol <PROTOCOL>` | `COPILOTD_PROTOCOL` | `protocol` | `all` |
| `--model <MODEL>` | `COPILOTD_MODEL` | `model` | Omitted |
| `--details=<BOOL>` | `COPILOTD_DETAILS` | `details` | `false` |
| `--json=<BOOL>` | `COPILOTD_JSON` | `json` | `false` |
| `--timeout <DURATION>` | `COPILOTD_TIMEOUT` | `timeout` | `15s` |
| `--config <PATH>` | `COPILOTD_CONFIG` | — | No file |

Start the daemon with metering enabled, then query it from another terminal:

```sh
copilotd serve --shim-usage-meter-enabled

copilotd usage                         # Current month, daily groups, local timezone
copilotd usage --timezone Europe/Berlin --protocol responses --details
copilotd usage --timezone UTC --period month --since 2026-01-01 --until 2027-01-01 --json
```

- **Selection (`--protocol`, `--period`, `--since`, `--until`, `--model`)**:
  `--protocol` accepts `all` (default), `messages`, or `responses` (Chat
  Completions and Google Interactions are unmetered). `--period` accepts `day`,
  `week` (Monday-start), `month`, or `year` and changes grouping only.
  `--since` (inclusive) and `--until` (exclusive) use `YYYY-MM-DD`; each omitted
  bound independently defaults to the first day of the current or next month in
  the requested timezone, so pass both bounds for historical ranges. `--model`
  is an exact, case-sensitive **Reported model** filter (verbatim UTF-8,
  independent of Requested model or Catalog aliases); no matches give an
  empty report.
- **Timezone (`--timezone`)**: accepts `UTC` or an IANA slash-style name (e.g.
  `Europe/Berlin`, `US/Eastern`); `Local`, bare abbreviations, and numeric
  offsets are rejected. When omitted, the CLI detects the local process timezone
  (`TZ` or `/etc/localtime` on Linux/macOS; Windows dynamic timezone mapped via
  CLDR). There is no silent fallback to `UTC` or the daemon's timezone — if
  detection fails, pass `--timezone Area/City` or `--timezone UTC`.
- **Endpoint and timeout (`--endpoint`, `--timeout`)**: absolute HTTP(S) base
  URL (optional path prefix preserved, e.g. `https://host/copilotd/` →
  `https://host/copilotd/usage/v2/report`). Set it explicitly when `serve --addr`
  changes. No credentials, cookies, redirects, or retries are used. `--timeout`
  must be positive.
- **Output**: one table groups Turns by calendar period and exact Reported
  model across Protocols and Transports. The daemon supplies period subtotals
  and the grand total. **Input** is complete input. For Messages, the
  daemon adds cache reads and writes to uncached input. Responses already
  includes both. Don't add the cache columns to Input. Estimated cost is rounded to three decimal
  places only for display.
- **Coverage**: `—` means no stored Turn in a nonempty group covers that cell;
  `*` marks a partial sum. Notes give the number of covered or priced Turns
  and reasons for exclusions. Missing counts are not zeros. For example, a
  Messages Turn missing either cache count still contributes to Output but
  not to Input or Estimated cost.
- **Details and JSON**: `--details` appends the Protocol and Transport mix,
  uncached input, native counts for each Protocol present (including Messages
  thinking and 5m/1h cache creation, Responses reasoning and reported total),
  and Reported → Pricing model resolutions. `--json` emits the validated v2
  response verbatim plus a newline, regardless of `--details`. In
  `schema_version: 2`, counts and exact USD amounts are decimal strings.
- **HTTP handler**: `GET`/`HEAD /usage/v2/report` on `serve --addr` is
  [unauthenticated](docs/adr/0019-serve-unauthenticated-usage-reports.md).
  Direct queries require `timezone`; `period`, `since`, `until`, `protocol` and
  `model` are optional. The old `surface` parameter returns `400 invalid_query`.
  Disabled metering returns `503 usage_meter_disabled` (not empty history).
  Fixed query, concurrency, timeout, and response-size caps apply (`400`, `422`,
  `429`, `503`, `504`). Reports reflect committed best-effort SQLite history,
  not a Copilot bill or completeness guarantee.

## `serve`

**Before upgrading**, remove `--shim-responses-item-id-stabilizer-enabled` from
`copilotd serve` commands — it is now an unknown flag and blocks startup even
with `=false`. The former TOML key and env var are ignored. Responses SSE and
WebSocket clients now receive Copilot's item IDs unchanged.

| CLI flag (highest precedence) | Environment variable | TOML key | Default (lowest precedence) |
| --- | --- | --- | --- |
| [`--config <PATH>`](#--config) | `COPILOTD_CONFIG` | — | No file |
| [`--shim-model-override-enabled=<BOOL>`](#--shim-model-override-enabled) | `COPILOTD_SHIM_MODEL_OVERRIDE_ENABLED` | `shim-model-override-enabled` | `false` |
| [`--model-overrides <MAP>`](#--model-overrides) | `COPILOTD_MODEL_OVERRIDES` | `model-overrides` | Empty |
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
| [`--vscode-version <VERSION>`](#--vscode-version) | `COPILOTD_VSCODE_VERSION` | `vscode-version` | `1.151.1` |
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

Sets the positive grace period for draining in-flight HTTP/SSE requests and
WebSocket sessions together before force-closing survivors (which logs a warning
and still exits `0`). When the Usage meter is enabled, SQLite flush and cleanup
receive one additional timeout of the same length after server drain finishes.

### `--apikey`

Sets the secret clients send as `Authorization: Bearer <KEY>` on any Surface, or
as `x-goog-api-key` on Google Interactions and `x-api-key` elsewhere. On Google,
`Authorization: Bearer` takes precedence even if empty or invalid. Do not pass
credentials in URLs: `?key=` cannot authenticate and is rejected on Google
requests before forwarding; other query parameters (such as `?alt=sse`) pass
through unchanged.

### `--outbound-timeout`

Sets the positive total backstop for buffered upstream responses and
model-catalog fetches.

### `--stream-idle-timeout`

Limits genuine upstream silence on a streaming response.

### `--stream-keepalive-interval`

Sets the positive idle interval before copilotd emits a keepalive comment
(`:\n\n`) on SSE dialects without native pings: OpenAI Responses, Chat
Completions, and Google Interactions. Comments stop after a Terminal event and
do not reset `--stream-idle-timeout`. Anthropic Messages forwards native pings.

### `--write-timeout`

Limits each downstream HTTP write and each WebSocket write in either direction.

### `--response-header-timeout`

Limits how long HTTP forwarding waits for upstream response headers.

### `--ws-handshake-timeout`

Limits the upstream WebSocket handshake.

### `--max-request-bytes`

Caps inbound HTTP request bodies and each WebSocket message in either direction;
must be positive.

### `--max-buffered-response-bytes`

Caps Catalog responses and buffered inference responses; must be positive.
Only the Usage meter enables inference buffering: non-SSE,
identity-encoded responses on Anthropic Messages and OpenAI Responses return
`502` if over this limit, even if no Turn would qualify.

### `--anthropic-catalog-model-id-normalization-enabled`

Replaces dots with hyphens in `/anthropic/v1/models` IDs (including `first_id`
and `last_id`) when Copilot reports `vendor:"Anthropic"` and the ID begins with
`claude-` (e.g. `claude-opus-4.8` → `claude-opus-4-8`). Inference requests and
responses are unchanged. Fails closed with HTTP `502` if normalization would
create duplicate IDs.

### `--shim-nop-enabled`

Includes `nop` in the startup log without installing any hooks or buffering
responses. Enabled Shims are listed once, in order: `nop`, `model-override`,
`usage-meter`.

### `--shim-model-override-enabled`

Enables the opt-in, request-only Model override Shim using
[`--model-overrides`](#--model-overrides)
([ADR-0020](docs/adr/0020-request-only-model-overrides.md)). An empty map
leaves requests unchanged but the Shim still participates when enabled.

### `--model-overrides`

Sets `SOURCE_MODEL_ID=TARGET_MODEL_ID` pairs (standard map parsing rules;
self-mappings are allowed; rules are not checked against live Copilot models):

```toml
shim-model-override-enabled = true
model-overrides = "gpt-5.6-sol=gpt-5.6-sol-fast"
```

- **Matching**: exact, case-sensitive, single-pass (no chaining, wildcards, or
  per-Surface scoping). Applies even when the source is a live Copilot model;
  if Copilot rejects the target, its error is forwarded without retry or
  fallback.
- **Scope**: rewrites only the top-level string `model` field on Anthropic
  Messages and Count Tokens, OpenAI Responses (HTTP and WebSocket Text
  `response.create` Messages), OpenAI Chat Completions, and all three Google
  Interactions paths (skipped for any top-level `agent`, even `null`).
- **Passthrough, not enforcement**: malformed payloads or missing/ambiguous
  `model` fields pass through unchanged. Catalogs, `/models`, and upstream
  responses are never altered. With usage metering enabled, HTTP `requested_model`
  records the substituted ID while `model` stays Copilot's Reported model.
- **Gemini note**: existing rules also apply to Google Interactions; verify that
  targets support all APIs you use and avoid switching targets mid-conversation
  when signed thought steps are replayed.

### `--shim-usage-meter-enabled`

Enables best-effort recording of native token counts to
[`--usage-db-path`](#--usage-db-path) and loads models.dev pricing in memory.
Off by default (no database files, writer, hooks, or pricing fetches).

**Anyone who can reach `serve --addr` can read aggregate Usage reports at
`/usage/v2/report` (`GET`/`HEAD`) when metering is enabled.** Inference API keys
and SQLite permissions do not protect this path. Restrict access via bind
address, firewall or reverse proxy.

- **Coverage**: meters Messages (buffered/SSE) and Responses
  (buffered/SSE/WebSocket). Chat Completions, Google Interactions, Count Tokens,
  and Catalogs are unmetered. The private [Turn history](docs/adr/0024-account-by-protocol-report-by-model.md)
  includes native counts and completion metadata, never prompts, output or
  credentials. Reports omit request and completion IDs, the HTTP Requested
  model and raw `service_tier` evidence.
- **Valuation**: the daemon matches each Reported model to current original-provider
  rates in the in-memory `models.dev/api.json` snapshot (OpenAI, Anthropic,
  Google, xAI). Grok over Responses uses xAI rates. Only an OpenAI Pricing
  model with a Fast schedule and a Reported service tier of `fast` or
  `priority` uses Fast rates. [Estimated cost](docs/adr/0022-value-usage-at-report-time.md)
  can change when prices refresh; it is not Copilot billing.
- **Forwarding & accuracy**: non-SSE identity-encoded responses on metered
  Endpoints are buffered under `--max-buffered-response-bytes` before
  forwarding. The meter observes upstream completions before writing to the
  client, without changing any response bytes. It never infers a Requested
  model for WebSocket Turns. Persistence is asynchronous and best-effort:
  crashes, full queues, or downstream write failures can cause recorded Turns
  to differ from delivered completions.

To inspect recent Turns, set `USAGE_DB` to the database path. In schema v4,
`turn` replaces `anthropic_turn` and `openai_turn` without compatibility views.
These are **native** counts, not the comparable Input column above:

```sh
sqlite3 -readonly -header "$USAGE_DB" <<'SQL'
SELECT at_utc, protocol, transport, json_quote(model) AS model,
       json_quote(requested_model) AS requested_model,
       json_extract(native_usage, '$.input_tokens') AS native_input,
       json_extract(native_usage, '$.output_tokens') AS output,
       json_quote(json_extract(evidence, '$.service_tier')) AS service_tier
FROM turn ORDER BY at_ms DESC, id DESC LIMIT 20;
SQL
```

### `--usage-db-path`

Selects the Usage meter's private local SQLite file (treated as a literal
filename, not a DSN). Defaults to `<os.UserConfigDir()>/copilotd/usage.db` on
Unix and `%LOCALAPPDATA%\copilotd\usage.db` on Windows (never roaming AppData).
Must reside on genuinely local storage — network shares and synchronized folders
are unsupported.

When metering is enabled, startup validates the path and runs forward schema
migrations before binding (fatal on failure; older binaries refuse newer
schemas). On Unix, missing parent directories are created at `0700` and new
files at `0600`; symlinks and permissive permissions are rejected.

The store uses WAL with `synchronous=NORMAL` and batched asynchronous writes
([ADR-0017](docs/adr/0017-persist-usage-in-local-sqlite.md)). External readers
are safe while serving. There is no automatic retention.

**Before upgrading, stop all writers and back up the database.** Use SQLite's
backup tooling or copy the stopped database together with any `-wal` and
`-shm` sidecars. Keep the backup private. Stop writers before pruning too.

On first metered startup, schema versions 1–3 upgrade to v4 automatically.
Allow extra disk space for the copy and WAL. Copying and verifying the full
history can take longer than the five-second lock acquisition budget. The
upgrade is atomic: if it fails before commit, correct the reported problem
and retry. There is no down-migration. To return to an older binary, restore
the pre-upgrade backup; it will not include Turns recorded since then.

### `--usage-pricing-refresh-interval`

Sets the best-effort refresh cadence for `https://models.dev/api.json` while the
Usage meter is enabled (default `24h`; `0` pins the embedded snapshot without
outbound requests; negative values are rejected). Refresh failures retain the
last good snapshot and do not block readiness, inference, or native reports.

### `--shim-hook-overrun-threshold`

Sets the global duration after which a still-running post-commit Shim hook logs
an overrun warning (default `1s`; `0` disables monitoring; negative values are
rejected). Timing includes protocol decoding, even when no Turn qualifies.
Monitoring never cancels or interrupts hooks. The historical `*_transform`
log labels do not imply response rewriting (see
[ADR-0016](docs/adr/0016-observe-shim-hook-overruns-without-controlling-execution.md)).

### `--codex-catalog-enabled`

Serves a Codex-shaped catalog on `/openai/v1/models` whenever the request
includes a `client_version` query key; requests without it keep the
provider-shaped OpenAI catalog. Emits the intersection of picker-visible,
Responses-forwardable Copilot models and the accepted official Codex catalog
field-for-field in Copilot order
([ADR-0005](docs/adr/0005-codex-catalog-reemits-pinned-modelinfo.md)). Alias,
reviewer, and live-limit flags are inert while this is `false`.

### `--codex-catalog-model-aliases`

Sets `LIVE_COPILOT_MODEL_ID=OFFICIAL_CODEX_METADATA_SOURCE` pairs (standard
map parsing rules; self-aliases are rejected; inert while
`--codex-catalog-enabled=false`):

```sh
copilotd serve \
  --codex-catalog-enabled \
  --codex-catalog-model-aliases 'gpt-example-alias=gpt-example' \
  --codex-auto-review-model-overrides 'gpt-example-alias=gpt-example-alias'
```

Advertises a live Copilot model using another official Codex entry's complete
metadata (prompts, client gates, limits, ranking) without rewriting inference
requests. An alias is emitted only while Copilot reports it as picker-visible
and Responses-forwardable and its source exists in the accepted Codex catalog;
exact official entries win if Codex later publishes the alias slug. Unapplied
mappings log a `Warn` with `skip_reason` (`alias_not_forwardable`,
`metadata_source_missing`, or `shadowed_by_official`). Operators own
compatibility between the borrowed metadata and the live model.

### `--codex-auto-review-model`

Sets the default `auto_review_model_override` slug across emitted Codex catalog
entries when that slug is itself emitted (including aliases). If unavailable,
leaves each entry's official field unchanged and logs a warning.

### `--codex-auto-review-model-overrides`

Sets per-main-model `MAIN=REVIEWER` pairs (standard map parsing rules; inert
while `--codex-catalog-enabled=false`):

```sh
copilotd serve --codex-auto-review-model-overrides \
  'gpt-5.4=gpt-5.4-mini,gpt-5.6-sol=gpt-5.4'
```

Overrides take precedence over `--codex-auto-review-model`. If a configured
reviewer is not emitted, copilotd leaves that entry's official field unchanged
and warns rather than falling back to the global reviewer.

### `--codex-catalog-override-limits`

Reports live Copilot prompt and context limits in the Codex catalog instead of
the vendored Codex limits.

### `--codex-catalog-refresh-interval`

Sets the best-effort cadence for checking the latest stable `openai/codex`
release's `models.json` while `--codex-catalog-enabled=true` (default `24h`;
`0` pins the embedded fallback; negative values are rejected).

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

## Client setup

### Google Gemini Interactions

Point a Google GenAI SDK at `http://127.0.0.1:8080/google` with API version
`v1` or `v1beta`. In Pi, use `api: "google-interactions"`,
`baseUrl: "http://127.0.0.1:8080/google/v1beta"`, and `authHeader: true`.
Select a Copilot model that accepts `/interactions`, such as `gemini-4-neon`.
All three paths (`/google/v1/interactions`, `/google/v1beta/interactions`, and
`/google/v1beta/interactions:createPerUserQuota`) forward to
`POST /interactions` without a version or quota suffix. Authenticate with
headers (see [`--apikey`](#--apikey)), not `?key=`:

```sh
curl -N 'http://127.0.0.1:8080/google/v1/interactions?alt=sse' \
  -H "x-goog-api-key: $COPILOTD_APIKEY" -H 'Content-Type: application/json' \
  -d '{"model":"gemini-4-neon","input":"Hello","store":false,"stream":true}'
```

Interactions is foreground-only: `background: true` is rejected and there are
no management paths or Google model catalog. Send `store: false` and replay
steps (including thought signatures and tool call IDs) on subsequent turns.
copilotd does not store interactions, invent IDs, or rewrite `store`,
`previous_interaction_id`, or `Api-Revision`. Copilot errors pass through
unchanged. An SSE `interaction.completed` or `error` ends the turn; `[DONE]`
alone does not.

### OpenAI Chat Completions

In Pi, use `api: "openai-completions"`, a base URL such as
`http://127.0.0.1:8080/openai/v1`, the copilotd API key, and an explicit model
ID that accepts `/chat/completions` on Copilot. Check `supported_endpoints` in
`GET /models` for compatible IDs. Chat-only models are not added to
`/openai/v1/models`. This Endpoint does not translate Google-native requests or
support WebSockets.

### OpenAI Responses

HTTP requests with `background: true` are rejected. Retrieve, delete, cancel,
and input-item management operations are
[out of scope](.out-of-scope/responses-management-operations.md). On SSE and
WebSocket, copilotd forwards Copilot's item IDs unchanged (see the
[`serve`](#serve) upgrade note if migrating from the removed item-ID Shim).

### Catalogs and local handlers

Provider-shaped Catalogs (`/anthropic/v1/models`, `/openai/v1/models`) use
provider schemas with Copilot's values, not a promise of direct-provider
capabilities. The [Codex catalog](#--codex-catalog-enabled) is selected on
`/openai/v1/models` by `?client_version=` when enabled.

`GET /healthz` reports liveness. `GET /readyz` checks local serving
prerequisites, not GitHub or Copilot reachability.
