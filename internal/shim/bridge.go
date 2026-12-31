package shim

// Only HTTP transport test probes still need hook discovery.
func bridgeHTTP(instance any) hooks {
	var h hooks
	if t, ok := instance.(RequestTransformer); ok {
		h.request = t.TransformRequest
	}
	if t, ok := instance.(PreludeTransformer); ok {
		h.prelude = t.TransformPrelude
	}
	if t, ok := instance.(BufferedTransformer); ok {
		h.buffered = t.TransformBuffered
	}
	if t, ok := instance.(EventTransformer); ok {
		h.event = t.TransformEvent
	}
	if t, ok := instance.(StreamFinalizer); ok {
		h.finalize = t.Finalize
	}
	return h
}
