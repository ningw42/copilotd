# Use provider schemas with Copilot values

A provider-shaped Catalog describes what Copilot can forward. Advertise only
picker-visible models that support the required Route, regardless of Model
vendor. The OpenAI Catalog requires HTTP `/responses` support; Chat
Completions or WebSocket support alone does not qualify a model. Report
Copilot's limits, use a neutral placeholder only for mandatory creation
metadata Copilot omits, and omit unsupported capability claims rather than
inventing direct-provider capabilities to satisfy a schema.

The opt-in Claude spelling change is presentation only, and a spelling
collision fails rendering rather than silently choosing or dropping a model.
Copilot accepted both dotted and hyphenated IDs in the original probe; that
justified neither a static alias list nor an inference rewrite.
