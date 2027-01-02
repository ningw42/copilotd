# Keep Endpoint contracts typed and facts-only

An Endpoint pairs an inbound operation with an upstream dependency. Local
handlers are not Endpoints. Keep the contracts independent of handlers,
clients, auth, logging and rendering so consumers share facts without sharing
implementation.

A fact belongs on the Surface if uniform across its dialect, otherwise on the
Endpoint. Expose only inbound facts on the shared `Endpoint` interface; keep
upstream facts on opaque concrete contract kinds to exclude invalid
combinations. A new kind requires a decision explaining why existing kinds
cannot express its facts; a new operation or rendering variant does not.
