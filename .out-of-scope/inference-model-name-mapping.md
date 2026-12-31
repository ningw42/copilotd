# Restoring client model names in responses

[ADR-0020](../docs/adr/0020-request-only-model-overrides.md) permits request
substitution only. Revisit [#188](https://github.com/ningw42/copilotd/issues/188)
with a reproducible client failure that configuration or Catalog presentation
cannot fix. Identify the mapping authority, affected transports and exact
response fields that must retain the client's name.
