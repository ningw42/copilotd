# Decline by passthrough after commit

An unrecognized event or message is not a transport failure. Once HTTP has
committed, a Shim error cannot replace the response; failing a WebSocket would
also destroy unrelated turns. Make post-commit hooks infallible and pass
uncertain input through unchanged.

[ADR-0021](0021-protocol-specific-shim-contracts.md) supersedes the generic
hook signatures and pre-commit rejection policy. HTTP could render a Shim
rejection before commit, but neither feature needs that power. Request checks
and failures remain with the Forwarder.

A panic is a bug. Contain it at the pump without exposing panic details.
Before an SSE terminal, signal the native failure (`shim_error`) if writable.
After a written terminal, warn and count the suppressed panic without a
second terminal. A WebSocket panic closes both peers with 1011 and records
an error unless shutdown already won.
