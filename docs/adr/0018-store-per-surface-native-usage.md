# Preserve native usage evidence per Surface

The same field can mean different things: OpenAI input includes cache counts;
Anthropic input excludes them. Keep separate native counts, not a unified total.
Missing is not zero. A new count requires a forward migration, documented field
semantics and a report compatibility review. Variable-length iteration data
needs its own schema decision.

The meter observes successful completions without changing delivery. Keep the
post-override HTTP Requested model distinct from the Reported model. Only the
completed Response can establish an OpenAI service tier, not a request or
model suffix ([#247](https://github.com/ningw42/copilotd/issues/247)).

On 2026-09-06 Ning Wang accepted the scalar projection and read-only observer,
including [synthetic Anthropic fixtures](../../internal/shim/testdata/usage/README.md)
based on the official contract in lieu of live evidence.
