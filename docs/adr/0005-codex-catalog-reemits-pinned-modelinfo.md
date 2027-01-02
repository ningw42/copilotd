# Preserve complete Codex model entries

Keep the provider-shaped Catalog as the default on `/openai/v1/models`.
Select the Codex catalog only when enabled and the request contains the
`client_version` query key.

Codex replaces a model entry wholesale by slug. A partial patch can silently
erase instructions or change behavior. Enabling this Catalog opts into all
metadata from the [accepted release](0009-refresh-codex-models-from-latest-release-in-memory.md),
even when it differs from the client's bundle.

Only explicit add-ons may substitute a live alias slug, route review to an
emitted reviewer, or overlay live context limits. Otherwise preserve official
fields, including an unavailable reviewer. Prefer exact metadata over an alias.
Catalog aliases advertise real Copilot IDs; they do not rewrite inference.
See [#287](https://github.com/ningw42/copilotd/issues/287).
