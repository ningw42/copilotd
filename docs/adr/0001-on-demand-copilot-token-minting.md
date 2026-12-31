# Mint Copilot tokens on demand

Warm up once at startup, then mint only when a request needs a fresh token.
Share one exchange in flight across both paths. This accepts an occasional
extra round trip instead of sending periodic traffic while idle. Keep Copilot
tokens in memory. Only the GitHub OAuth token may be saved to the owner-only
credential file.

Readiness means local prerequisites are present. A failed mint affects that
attempt, never admission: refusing later requests would block the only way to
recover without restarting.
