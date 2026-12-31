# Windows timezone mapping provenance

[identity.json](identity.json) pins the CLDR release, XML and license. The
XML's Windows and TZDB version fields are not the CLDR release. The mapping
data is covered by the [Unicode License V3](LICENSE); the separate LDML
specification restriction does not apply to it.

Treat upgrades as reviewed data changes. Resolve the release tag to its
commit and tree. Copy the XML and entire license from that commit, verify Git
blob IDs, byte sizes and SHA-256 values, then update the manifest. Builds and
tests must work offline.

Regenerate with `nix develop -c go generate ./internal/usage/reportcli/windowszonesdata`.
Review territory changes, global `001` defaults and candidate order. The first
candidate is a representative zone, not proof of the user's city. Never sort
those candidates. Check with `nix develop -c go run ./scripts/generate-windows-zones -check`.
