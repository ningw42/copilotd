package shim

import (
	"context"
	"slices"

	"github.com/ningw42/copilotd/internal/shim/internal/wire"
	"github.com/ningw42/copilotd/internal/usage"
)

// MessageKind is an input to creation eligibility, never a hook result.
type MessageKind int

const (
	MessageText MessageKind = iota
	MessageBinary
)

// WSClientAdapter applies creation model lookups in registration order.
type WSClientAdapter struct {
	steps    []namedInstance
	watchdog *Watchdog
}

// WSClientAdapter is nil when no registration rewrites creation models.
func (c *Chain) WSClientAdapter(logCtx context.Context, monitor *Monitor) *WSClientAdapter {
	var steps []namedInstance
	for _, step := range c.instances {
		if step.ws.RewriteCreationModel != nil {
			steps = append(steps, step)
		}
	}
	if len(steps) == 0 {
		return nil
	}
	return &WSClientAdapter{steps, monitor.NewWatchdog(logCtx, c.overruns)}
}

// RewriteCreationModel passes each registration the result of the previous
// step. Time eligibility checks too, even when a Message passes through.
func (a *WSClientAdapter) RewriteCreationModel(kind MessageKind, payload []byte) []byte {
	for _, step := range a.steps {
		a.watchdog.Invoke(step.name, hookClientMessageTransform, func() {
			if kind == MessageText {
				payload = wire.RewriteCreationModel(payload, step.ws.RewriteCreationModel)
			}
		})
	}
	return payload
}

// WSServerAdapter observes completed Responses in reverse registration order.
type WSServerAdapter struct {
	steps    []namedInstance
	watchdog *Watchdog
}

// WSServerAdapter is nil when no registration observes completions.
func (c *Chain) WSServerAdapter(logCtx context.Context, monitor *Monitor) *WSServerAdapter {
	var steps []namedInstance
	for _, step := range slices.Backward(c.instances) {
		if step.ws.ObserveCompletion != nil {
			steps = append(steps, step)
		}
	}
	if len(steps) == 0 {
		return nil
	}
	return &WSServerAdapter{steps, monitor.NewWatchdog(logCtx, c.overruns)}
}

// Observe decodes each Text or Binary Message afresh for each observer.
func (a *WSServerAdapter) Observe(payload []byte) {
	for _, step := range a.steps {
		a.watchdog.Invoke(step.name, hookServerMessageTransform, func() {
			if completion, ok := wire.ResponseEvent(payload, usage.TransportWebSocket); ok {
				step.ws.ObserveCompletion(completion)
			}
		})
	}
}
