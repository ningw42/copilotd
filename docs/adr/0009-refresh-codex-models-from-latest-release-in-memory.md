# Refresh public data in memory over local fallbacks

Ship a usable local fallback, validate updates before accepting them, and
retain the last good value on failure. Keep public refreshes credential-free
and independent of disk state and readiness. Network refresh work stays off the
serving path.

Apply this policy to [impersonation discovery](0008-discover-impersonation-versions-at-runtime.md),
Codex models and [pricing snapshots](0022-value-usage-at-report-time.md).

For Codex, resolve a stable release to an immutable commit rather than tracking
unreleased changes to prompts. Reject the whole update if it cannot preserve
[complete entries](0005-codex-catalog-reemits-pinned-modelinfo.md).
