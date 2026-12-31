# Codex catalog provenance

[release.json](release.json) pins the stable release, peeled commit, catalog,
bundled default and executable audit. GitHub's release can change; the tag
and `target_commitish` alone are not source pins. The catalog, Apache-2.0
[license](LICENSE) and [notice](NOTICE) come from the same commit.

## Client behavior to recheck on upgrade

Source paths below are relative to `codex-rs/` at `release.peeled_commit` in
`release.json`.

With ordinary command auth (API-key mode), `models-manager/src/manager.rs`
retains bundled models on an empty response, replaces matching slugs wholesale
and appends unknown ones. The first picker-visible entry by ascending priority
becomes the default. An alias can be available without displacing its equally
ranked source. Explicit provider catalogs do not share this fallback.

In `protocol/src/openai_models.rs`, required `ModelInfo` fields are non-optional
without Serde defaults. Check that list independently of the Go types: absence
and explicit null are not equivalent for defaulted fields.

Codex prefers `model_messages.instructions_template`
to legacy `base_instructions`. An empty template can deserialize but leaves the
client without instructions. We require nonempty effective instructions and
preserve unknown fields under [ADR-0005](../../../docs/adr/0005-codex-catalog-reemits-pinned-modelinfo.md).
Guardian (`ext/guardian-reviewer/src/model.rs`) honors a reviewer override
before the auth-dependent default in `model-provider/src/provider.rs`.

## Updating the snapshot

1. Resolve the latest stable release tag to its commit. Copy `models.json`,
   `LICENSE` and `NOTICE` unmodified from that commit. Verify the catalog's
   Git blob ID, size and SHA-256 against that commit. Recheck the contracts
   above and the bundled default at the new revision.
2. Verify the release manifest and executable archive against GitHub's asset
   digests. Then update `release.json`, including the extracted executable's
   digest. Set `CODEX_CATALOG_AUDIT_BINARY` to that executable, ensure `printf`
   is on PATH and run `nix develop -c go test ./internal/catalog -count=1 -v`.
   Confirm the opt-in checks ran. Explicit model selection alone does not
   prove the catalog merged; check the client's model list.
3. Investigate failures as possible contract changes. Keep independent schema
   expectations and synthetic fixtures fixed on routine data bumps.
