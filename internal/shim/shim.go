// Package shim projects protocol-specific registrations onto mounted Endpoints
// and executes the selected hooks in onion order. Hooks run synchronously and
// must be prompt and non-blocking. See ADR-0021. Only SSE tests still use the raw
// transport interfaces below (#330).
package shim

import (
	"context"

	"github.com/ningw42/copilotd/internal/protocol/responses"
	"github.com/ningw42/copilotd/internal/requestsummary"
	"github.com/ningw42/copilotd/internal/sse"
)

// EventTransformer transforms one upstream SSE frame into zero or more frames.
// It runs synchronously in the SSE pump and must be prompt and non-blocking
// (CPU-bound transformation only; no I/O or waiting). A transformer that cannot
// interpret a frame declines by returning that frame unchanged. A transformer
// that holds content must also hold its terminal so Finalize can release both in
// order; terminal position is the shim author's obligation, not framework
// policing.
type EventTransformer interface {
	TransformEvent(context.Context, sse.Frame) []sse.Frame
}

// StreamFinalizer releases frames held by a stream shim at stream end. It runs
// synchronously in the SSE pump and must be prompt and non-blocking. Held
// content and its terminal must be released together in valid wire order;
// terminal position is the shim author's obligation.
type StreamFinalizer interface {
	Finalize(context.Context) []sse.Frame
}

// hooks is the private execution step, not a feature-facing contract.
type hooks struct {
	rewriteModel    func([]byte) []byte
	observeRequest  func([]byte)
	observeBuffered func([]byte)
	event           func(context.Context, sse.Frame) []sse.Frame
	finalize        func(context.Context) []sse.Frame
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

// StreamAdapter composes the enabled stream hooks into the SSE engine's single
// transformer seam. Nil selects the engine's byte-verbatim fast path.
func (c *Chain) StreamAdapter(logCtx context.Context, monitor *Monitor) sse.FrameTransformer {
	var streamInstances []namedInstance
	for _, registered := range c.instances {
		if registered.event != nil || registered.finalize != nil {
			streamInstances = append(streamInstances, registered)
		}
	}
	if len(streamInstances) == 0 {
		return nil
	}
	return &sseAdapter{
		instances: streamInstances,
		watchdog:  monitor.NewWatchdog(logCtx, c.overruns),
	}
}

type sseAdapter struct {
	instances []namedInstance
	watchdog  *Watchdog
}

var _ sse.FrameTransformer = (*sseAdapter)(nil)

// Transform folds one frame from the innermost shim to the outermost. Each
// output from one hook is independently fed to the next outer hook.
func (a *sseAdapter) Transform(ctx context.Context, frame sse.Frame) []sse.Frame {
	frames := []sse.Frame{frame}
	for i := len(a.instances) - 1; i >= 0; i-- {
		if a.instances[i].event == nil {
			continue
		}
		frames = a.transformFrames(ctx, a.instances[i], frames)
	}
	return frames
}

// Finalize sweeps inner to outer. Pending output from inner finalizers passes
// through each outer event hook before that outer shim appends its own finalizer
// output, so every emitted frame completes the whole onion.
func (a *sseAdapter) Finalize(ctx context.Context) []sse.Frame {
	var pending []sse.Frame
	for i := len(a.instances) - 1; i >= 0; i-- {
		if a.instances[i].event != nil {
			pending = a.transformFrames(ctx, a.instances[i], pending)
		}
		if finalize := a.instances[i].finalize; finalize != nil {
			var output []sse.Frame
			a.watchdog.Invoke(a.instances[i].name, hookStreamFinalize, func() {
				output = finalize(ctx)
			})
			pending = append(pending, output...)
		}
	}
	return pending
}

func (a *sseAdapter) transformFrames(ctx context.Context, step namedInstance, frames []sse.Frame) []sse.Frame {
	var transformed []sse.Frame
	for _, frame := range frames {
		var output []sse.Frame
		a.watchdog.Invoke(step.name, hookEventTransform, func() {
			output = step.event(ctx, frame)
		})
		transformed = append(transformed, output...)
	}
	return transformed
}
