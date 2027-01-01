package shim

// Only SSE test probes still need hook discovery.
func bridgeHTTP(instance any) hooks {
	var h hooks
	if t, ok := instance.(EventTransformer); ok {
		h.event = t.TransformEvent
	}
	if t, ok := instance.(StreamFinalizer); ok {
		h.finalize = t.Finalize
	}
	return h
}
