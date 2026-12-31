# Decline by passthrough after commit

An unrecognized event or message is not a transport failure. Once HTTP has
committed, a Shim error cannot replace the response; failing a WebSocket would
also destroy unrelated turns. Make post-commit hooks infallible and pass
uncertain input through unchanged.

A panic is a bug. Contain it at the pump without exposing panic details or
emitting a second terminal.
