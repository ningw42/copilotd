# Working on copilotd

- Use native Go from the series in [go.mod](go.mod): `go build ./...`,
  `go fmt ./...` and `go test ./...`. On supported targets, run
  `go test -race ./... -count=1` separately. Linux and Windows require cgo
  and a C compiler for `-race`; macOS requires neither. See
  [race prerequisites](README.md#develop-with-go).
- Keep verification and release packaging runnable locally.
  Go owns what to execute. CI owns where and when to execute it.
  Nix provides an optional reproducible environment in which to
  execute it.
- With [Nix](README.md#optional-nix-workflow) on x86-64 Linux or Apple Silicon
  macOS, prefix Go commands with `nix develop -c` and format with `nix fmt`.
  `nix flake check` does not run the race detector.
- Prefer the Go standard library unless a dependency offers a clear advantage.
- Start with [CONTEXT.md](CONTEXT.md) for project terms. Read relevant
  [ADRs](docs/adr/) before changing an area. Flag conflicts explicitly.
  Record durable human decisions and their rationale in ADRs. Keep other
  docs to information the source doesn't readily explain.
- When publishing or triaging work, follow the [GitHub Issues conventions](docs/agents/issue-tracker.md).
- When updating vendored data, follow the adjacent `PROVENANCE.md`.
