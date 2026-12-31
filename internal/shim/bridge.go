package shim

// Only unmigrated features and transport probes need discovery. Never install
// hooks for the other transport, even when one old instance implements both.
func bridgeHTTP(instance any) hooks {
	var h hooks
	if m, ok := instance.(*legacyMessagesMeter); ok {
		// The legacy type implements both response interfaces even if this
		// instance has no completion observer. Select only active hooks.
		if observe := m.hooks.ObserveRequestedModel; observe != nil {
			h.observeRequest = requestedModelObserver(observe)
		}
		if m.hooks.ObserveCompletion == nil {
			return h
		}
	}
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

func bridgeWS(instance any) hooks {
	var h hooks
	if t, ok := instance.(ClientMessageTransformer); ok {
		h.client = t.TransformClientMessage
	}
	if t, ok := instance.(ServerMessageTransformer); ok {
		h.server = t.TransformServerMessage
	}
	return h
}
