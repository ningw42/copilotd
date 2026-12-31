# Prefer discovered client versions to configured fallbacks

Pinned editor and extension versions silently go stale. Discover them
independently of token minting; a successful discovery takes precedence over
operator values. A deployment that needs fixed versions must explicitly disable
discovery. Neither discovery nor its freshness gates readiness.
