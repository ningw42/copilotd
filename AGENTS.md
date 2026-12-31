# Working on copilotd

- Run Go through Nix: `nix develop -c go test ./...`. Format with `nix fmt`.
  `nix flake check` does not run the race detector; run it separately with
  `nix develop -c go test -race ./... -count=1`.
- Prefer the Go standard library unless a dependency offers a clear advantage.
- Start with [CONTEXT.md](CONTEXT.md) for project terms. Read relevant
  [ADRs](docs/adr/) before changing an area. Flag conflicts explicitly.
  Record durable human decisions and their rationale in ADRs. Keep other
  docs to information the source doesn't readily explain.
- When publishing or triaging work, follow the [GitHub Issues conventions](docs/agents/issue-tracker.md).
- When updating vendored data, follow the adjacent `PROVENANCE.md`.
