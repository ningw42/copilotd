// Package shim projects protocol-specific registrations onto mounted Endpoints
// and executes the selected hooks in onion order. Hooks run synchronously and
// must be prompt and non-blocking. See ADR-0021.
package shim

import (
	"context"
	"slices"

	"github.com/ningw42/copilotd/internal/protocol/responses"
	"github.com/ningw42/copilotd/internal/requestsummary"
	"github.com/ningw42/copilotd/internal/sse"
)

// hooks is the private execution step, not a feature-facing contract.
type hooks struct {
	rewriteModel    func([]byte) []byte
	observeRequest  func([]byte)
	observeBuffered func([]byte)
	observeFrame    sse.FrameObserver
	ws              responses.WSHooks
}

type namedInstance struct {
	name string
	hooks
}

// Chain holds one request's or session's ordered instances.
type Chain struct {
	instances []namedInstance
	overruns  *requestsummary.HookOverrunRecorder
}

// RunRequest rewrites eligible model values in order, then observes the
// final upstream-bound Requested model. Each step decodes its own input.
func (c *Chain) RunRequest(body []byte) []byte {
	for _, step := range c.instances {
		if step.rewriteModel != nil {
			body = step.rewriteModel(body)
		}
	}
	for _, step := range c.instances {
		if step.observeRequest != nil {
			step.observeRequest(body)
		}
	}
	return body
}

// HasBufferedObserver reports whether any active hook needs a complete body.
func (c *Chain) HasBufferedObserver() bool {
	for _, step := range c.instances {
		if step.observeBuffered != nil {
			return true
		}
	}
	return false
}

// ObserveBuffered offers the same response bytes to each observer in reverse
// order before the Forwarder commits them.
func (c *Chain) ObserveBuffered(body []byte) {
	for i := len(c.instances) - 1; i >= 0; i-- {
		if observe := c.instances[i].observeBuffered; observe != nil {
			observe(body)
		}
	}
}

// StreamAdapter observes each frame in reverse registration order. Time the
// entire adapter step, even when decoding yields no completion.
func (c *Chain) StreamAdapter(logCtx context.Context, monitor *Monitor) sse.FrameObserver {
	var steps []namedInstance
	for _, step := range slices.Backward(c.instances) {
		if step.observeFrame != nil {
			steps = append(steps, step)
		}
	}
	if len(steps) == 0 {
		return nil
	}
	watchdog := monitor.NewWatchdog(logCtx, c.overruns)
	return func(frame sse.Frame) {
		for _, step := range steps {
			watchdog.Invoke(step.name, hookEventTransform, func() {
				step.observeFrame(frame)
			})
		}
	}
}
