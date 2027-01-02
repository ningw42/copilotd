# copilotd

A single-binary proxy for Anthropic Messages, OpenAI Responses, OpenAI Chat
Completions, and Google Gemini Interactions, backed by one GitHub Copilot
subscription and protected by an operator-managed API key. copilotd does not
translate between API families.

## Quick start

Download a [release](https://github.com/ningw42/copilotd/releases) for Linux
x86-64, macOS arm64, or Windows x86-64/arm64 and put `copilotd` on your `PATH`:

```sh
copilotd login
export COPILOTD_APIKEY='replace-with-a-long-random-secret'
copilotd serve
```

`login` saves a GitHub OAuth token locally via GitHub's device flow. `serve`
listens on `127.0.0.1:8080`. Clients send your API key as
`Authorization: Bearer <KEY>` (or `x-goog-api-key` on Google, `x-api-key`
elsewhere); it is never sent upstream.

See [CONFIGURATION.md](CONFIGURATION.md) for flags, environment variables, TOML
settings, client setup, and opt-in usage reporting (`copilotd usage`).

## API surfaces

| Method | Path | Behavior |
| --- | --- | --- |
| POST | `/anthropic/v1/messages` | Anthropic Messages, JSON or SSE |
| POST | `/anthropic/v1/messages/count_tokens` | Anthropic token counting |
| POST | `/openai/v1/chat/completions` | OpenAI Chat Completions, JSON or SSE; unmetered |
| POST | `/openai/v1/responses` | OpenAI Responses, JSON or SSE |
| GET (WebSocket) | `/openai/v1/responses` | OpenAI Responses over WebSocket |
| POST | `/google/v1/interactions` | Google Gemini Interactions, JSON or SSE; unmetered |
| POST | `/google/v1beta/interactions` | Same, for beta clients |
| POST | `/google/v1beta/interactions:createPerUserQuota` | Same, for Pi |
| GET / HEAD | `/models` | Raw GitHub Copilot model data |
| GET / HEAD | `/anthropic/v1/models` | Provider-shaped Anthropic catalog |
| GET / HEAD | `/openai/v1/models` | Provider-shaped OpenAI catalog, or opt-in [Codex catalog](CONFIGURATION.md#--codex-catalog-enabled) |

Local handlers: `GET /healthz` (liveness), `GET /readyz` (local readiness, not
upstream reachability), and unauthenticated `GET`/`HEAD` on `/usage/v2/report`
when [usage metering](CONFIGURATION.md#--shim-usage-meter-enabled) is enabled.
`/usage/v1/report` returns `410 Gone`. [Back up history before upgrading](CONFIGURATION.md#--usage-db-path).

Not supported: embeddings, multi-tenant keys or quotas, multi-account pooling,
`background: true` requests, and Responses/Interactions management operations.
See [client setup](CONFIGURATION.md#client-setup) for per-surface notes.

## Principles

- **Raw passthrough first.** Preserve payloads, unknown fields, and upstream
  errors without cross-family translation ([ADR-0023](docs/adr/0023-forward-without-translation.md)).
- **Opt-in [Shims](docs/adr/0021-protocol-specific-shim-contracts.md).** Shims
  can substitute a request model or observe usage, never rewrite responses,
  call Copilot or invent upstream data. See the [divergence ledger](docs/divergence-ledger.md).
- **Minimal local state.** No external database or companion service. Only the
  local GitHub OAuth token file (unless injected) and, when enabled, a private
  local SQLite usage database persist on disk; Copilot tokens and refreshed
  caches stay in memory.

## Limitations and risks

- **Unofficial integration.** copilotd impersonates the VS Code Copilot client;
  GitHub's terms and abuse controls apply.
- **Upstream drift.** Copilot endpoints, headers, models, and streaming behavior
  can change without notice; no parity with direct provider APIs is guaranteed.
- **Plain HTTP listener.** Terminate TLS and enforce access control at a reverse
  proxy or firewall — especially when usage metering is enabled, which exposes
  `/usage/v2/report` without authentication on the same listener.

## Documentation and development

- [CONFIGURATION.md](CONFIGURATION.md): operator manual, client setup, and usage
  reporting.
- [CONTEXT.md](CONTEXT.md): canonical project terminology.
- [docs/adr/](docs/adr/): architectural decisions and invariants.
- [docs/divergence-ledger.md](docs/divergence-ledger.md): intentional departures
  from verbatim forwarding.
- [AUTOMATION_SETUP.md](AUTOMATION_SETUP.md): release dispatch setup.
- [GitHub Issues](https://github.com/ningw42/copilotd/issues): proposed and
  planned work.

### Develop with Go

On Windows, macOS or Linux, [install Go](https://go.dev/doc/install) for the
series in [go.mod](go.mod). You don't need Nix or WSL. From the repository
root, run:

```sh
go build ./...
go fmt ./...
go test ./...
```

To write a runnable binary, use `go build ./cmd/copilotd` (`copilotd.exe` on
Windows). On a fresh checkout, [.gitattributes](.gitattributes) preserves
vendored data and fixtures even with `core.autocrlf=true`. No global Git
configuration change is needed.

Run the [race detector](https://go.dev/doc/articles/race_detector)
separately on supported targets (see `go help build`):

```sh
go test -race ./... -count=1
```

On Linux and Windows, `-race` requires a C compiler and cgo (`go env CGO_ENABLED`
must print `1`). On Windows, it supports x86-64 with mingw-w64 runtime libraries
v8 or newer, not arm64. On macOS, `-race` needs neither cgo nor a C compiler.
Ordinary tests don't require cgo on any of these hosts.

For Shim changes, check the [typed bindings](internal/shim/binding_test.go)
and production imports as well as wire behavior. The served tests use local
upstreams. Keep [fixture provenance](internal/shim/testdata/usage/README.md)
and the [native verification inventory](scripts/verify/native.go) in sync
when moving tests or captures. A focused check before the full suite:

```sh
go test ./internal/shim/... ./cmd/copilotd ./scripts/verify -count=1
```

### Replay CI checks

With Git and the same Go series, run from the repository root in a native
terminal (including PowerShell). No Actions variables or credentials are needed.

```sh
go run ./scripts/verify
go run ./scripts/verify -static
go run ./scripts/verify -race
go run ./scripts/verify -native
```

- No flags: check formatting without writing, vet and build all packages,
  then run the ordinary suite once without the test cache. `-static` stops
  before testing. Both replace `.scratch/verify/`.
- `-race`: run just the uncached race suite (prerequisites above). Raw events
  and command status go to `.scratch/race-evidence/`.
- `-native`: check protected Git bytes and the actual host, build a
  cgo-disabled executable, run a focused preflight and the full uncached
  suite, and account for mandatory Usage tests in `.scratch/native-usage/`.
  Use a supported target listed below, native Go, and permission to make file
  and directory symlinks. Windows needs PowerShell 7 (`pwsh`); Linux needs
  `unshare -Ur true` and `chroot` for filesystem isolation. Missing prerequisites
  fail the check. Don't change global Git settings or relax host policy to
  replay a failure.

Check out the logged revision on a matching host with the logged Go version
and paste the line after **Local replay**. Compare `result.json`,
`commands.json`, stderr and the named step log. Save evidence elsewhere
before rerunning; CI retains failure artifacts for 90 days. A race need not
recur. Linux CI runs static and race separately. Each native job runs the
ordinary suite once. Only disposable hosted runners use `-native-ci` with
explicit target and runner checks: CI prepares/restores Linux namespace
policy and Windows checkout settings, and the verifier tests controlled
system timezones and Windows home locations. Re-run hosted-only failures
there, not on a workstation.

### Rehearse a release

Run the driver on the host; don't export a cross-target `GOOS` or `GOARCH`.
Supported native and release targets are `linux/amd64`, `darwin/arm64`,
`windows/amd64` and `windows/arm64`. Cross-building doesn't certify native
execution. These commands never tag, publish or dispatch anything.

```sh
go run ./scripts/release -target windows/arm64
go run ./scripts/release -all -version v0.0.0-local
go run ./scripts/release -checksums -version v0.0.0-local
```

Choose one mode. `-version` defaults to `dev`; start with an ASCII letter or
number and use only letters, numbers, dots, underscores, plus and minus.
`-target` writes one binary-only archive under `.scratch/release/`, preserving
siblings. `-all` replaces the directory with four archives and the sorted
SHA-256 `checksums.txt`. To replay manifest assembly alone, start with an
empty directory there and copy in exactly the four logged archives for the
same version. `-checksums` validates them and writes the manifest without
rebuilding. A new build or assembly invalidates the previous manifest.

### Optional Nix workflow

On x86-64 Linux or Apple Silicon macOS, use Nix with flakes enabled. From this
checkout, `nix profile add .` installs copilotd, `nix build` builds it under
`result/bin/`, and `nix run . -- --help` runs it without installing.

`nix develop` opens a reproducible shell and installs Git hooks. Run the same
Go commands there, or prefix a single command with `nix develop -c`. The shell
and package take the Go major/minor series from `go.mod` and the patch from
locked nixpkgs. If that series is unavailable, update the lock rather than
adding a separate version pin.

```sh
nix develop -c go test ./...
nix fmt
nix flake check
```

`nix fmt` formats Go and Nix files. `nix flake check` checks formatting, hooks
and the package build with ordinary tests. It does **not** run the race
detector; run `nix develop -c go test -race ./... -count=1` separately.
