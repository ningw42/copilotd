# Frame SSE without rewriting payloads

The Endpoint's streaming policy and the upstream response determine whether
SSE applies. Neither the request's `stream` flag nor a content type alone is
sufficient: an error may be JSON. Reject non-identity encoding before
committing an eligible SSE response. Raw passthrough stays opaque.

Parse just enough framing to recognize terminals and insert idle comments
between events. Forward original bytes so new event types and unknown fields
survive. Bound upstream silence and blocked client writes separately, not the
lifetime of a healthy generation. Local keepalives are not upstream progress.
