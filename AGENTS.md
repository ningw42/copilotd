# Working on copilotd

- Use native Go from the series in [go.mod](go.mod): `go build ./...`,
  `go fmt ./...` and `go test ./...`. On supported targets, run
  `go test -race ./... -count=1` separately. Linux and Windows require cgo
  and a C compiler for `-race`; macOS requires neither. See
  [race prerequisites](README.md#develop-with-go).
- [Nix is optional](README.md#optional-nix-workflow) on x86-64 Linux and
  Apple Silicon macOS. With Nix, prefix Go commands with `nix develop -c` and
  format with `nix fmt`. `nix flake check` does not run the race detector.
- Prefer the Go standard library unless a dependency offers a clear advantage.
- Start with [CONTEXT.md](CONTEXT.md) for project terms. Read relevant
  [ADRs](docs/adr/) before changing an area. Flag conflicts explicitly.
  Record durable human decisions and their rationale in ADRs. Keep other
  docs to information the source doesn't readily explain.
- When publishing or triaging work, follow the [GitHub Issues conventions](docs/agents/issue-tracker.md).
- When updating vendored data, follow the adjacent `PROVENANCE.md`.
