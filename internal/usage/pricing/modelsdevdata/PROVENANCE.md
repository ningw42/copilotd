# models.dev pricing provenance

[identity.json](identity.json) records two independent observations.
The live API is mutable and supplies no commit ID. The source audit establishes
the schema and MIT license, **not** which commit produced the response.

1. Fetch the recorded artifact URL outside builds and tests. Save `api.json`
   byte-for-byte, including any terminal newline. Record the UTC observation
   time, size and SHA-256.
2. Independently pin the source commit, review its schema and copy the exact
   [license](LICENSE). Update the source audit and license digest separately.
3. Review pricing changes against [ADR-0022](../../../../docs/adr/0022-value-usage-at-report-time.md).
   Structured context tiers take precedence: the legacy `context_over_200k`
   label can conceal a higher threshold. Treat new explicit Fast context
   tiers as a policy change, not a routine refresh.
4. Keep synthetic prices fixed. Check the embedded bytes and license with
   `nix develop -c go test ./internal/usage/pricing/... ./cmd/copilotd -count=1`.
