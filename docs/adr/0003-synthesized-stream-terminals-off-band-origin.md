# Signal SSE truncation in the native dialect

After HTTP commit, a client needs an in-stream failure rather than an ambiguous
EOF. If the upstream fails before a terminal, emit a native-shaped error when
still writable. Never invent success or synthesize a second terminal after one
has been written. The Endpoint owns what counts as terminal: `[DONE]` ends
Chat Completions immediately. For Interactions, `interaction.completed` or
`error` establishes the terminal; a subsequent `[DONE]` is optional.

Strict clients may reject extra fields. Never add a payload field to mark
origin. Use the proxy's request ID and logs to identify local signals.
Record every wire divergence in the
[divergence ledger](../divergence-ledger.md).
