# Mint Copilot tokens on demand

Warm up once at startup, then mint only when a request needs a fresh Copilot
token. Accept an occasional extra round trip instead of sending periodic
traffic while idle. Share one Exchange in flight across both paths, and bound
it independently so a disconnecting caller can stop waiting without cancelling
credential acquisition for other waiters. Keep Copilot tokens in memory. Only
the GitHub OAuth token may be saved to the owner-only credential file
(enforced on Unix; best-effort on Windows).

Readiness means local prerequisites are present. A failed mint affects that
attempt, never admission: refusing later requests would block the only way to
recover without restarting.
