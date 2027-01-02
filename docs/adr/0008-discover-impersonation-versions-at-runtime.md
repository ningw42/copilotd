# Prefer discovered client versions to configured fallbacks

Pinned editor and extension versions silently go stale. Discover them on their
own cadence rather than tying discovery to Copilot token minting (startup still
primes caches before the warm-up mint). Successful discovery takes precedence
over operator-configured fallbacks; a deployment that needs fixed versions must
explicitly disable discovery.

As with other [public refreshes](0009-refresh-codex-models-from-latest-release-in-memory.md),
neither discovery nor its freshness gates readiness.
