# Refresh public data in memory over an embedded fallback

Ship a usable fallback, validate updates before accepting them, and retain the
last good value on failure. Public refreshes need no user credentials, disk
state or readiness dependency. Keep network work off the serving path.

For Codex, resolve a stable release to an immutable commit rather than tracking
unreleased changes to prompts. Reject the whole update if it cannot preserve
[complete entries](0005-codex-catalog-reemits-pinned-modelinfo.md).
