// Package shim projects protocol-specific registrations onto mounted Endpoints
// and executes the selected hooks in onion order. Hooks run synchronously and
// must be prompt and non-blocking. See ADR-0021. The raw transport interfaces
// below survive only for unmigrated Shims and transport tests (#323).
package shim

import (
	"context"
	"net/http"
	"slices"

	"github.com/ningw42/copilotd/internal/requestsummary"
	"github.com/ningw42/copilotd/internal/sse"
)

// Request carries the mutable inbound payload. Query is deliberately private:
// hooks may inspect it with Query but cannot replace the core-owned query.
type Request struct {
	Header http.Header
	Body   []byte
	query  string
}

// Query returns the inbound query exactly as received.
func (r *Request) Query() string { return r.query }

// Prelude carries the mutable response envelope before it is committed.
type Prelude struct {
	Status int
	Header http.Header
}

// Body carries a mutable buffered response body.
type Body struct {
	Bytes []byte
}

// MessageKind is the transport-neutral WebSocket message kind.
type MessageKind int

const (
	MessageText MessageKind = iota
	MessageBinary
)

// Message carries one mutable, reassembled WebSocket message. A transformer
// mutates Kind and/or Data in place.
type Message struct {
	Kind MessageKind
	Data []byte
}

// RequestTransformer transforms one inbound request before forwarding.
// Implementations should include a compile-time guard such as:
//
//	var _ shim.RequestTransformer = (*myShim)(nil)
type RequestTransformer interface {
	TransformRequest(context.Context, *Request) error
}

// PreludeTransformer transforms one response envelope before commit.
type PreludeTransformer interface {
	TransformPrelude(context.Context, *Prelude) error
}

// BufferedTransformer transforms one complete buffered response body.
type BufferedTransformer interface {
	TransformBuffered(context.Context, *Body) error
}

// ClientMessageTransformer transforms one client-to-upstream WebSocket
// message. It runs synchronously and must be prompt and non-blocking. Return
// emit=false to drop the message. A transformer that cannot interpret a message
// declines by leaving it unchanged and returning emit=true.
type ClientMessageTransformer interface {
	TransformClientMessage(context.Context, *Message) (emit bool)
}

// ServerMessageTransformer transforms one upstream-to-client WebSocket
// message under the same rules as ClientMessageTransformer.
type ServerMessageTransformer interface {
	TransformServerMessage(context.Context, *Message) (emit bool)
}

// MessageTransform folds the enabled directional hooks for one direction into
// one call. Nil means no shim participates in that direction.
type MessageTransform func(context.Context, *Message) (emit bool)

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
	request        func(context.Context, *Request) error
	observeRequest func([]byte)
	prelude        func(context.Context, *Prelude) error
	buffered       func(context.Context, *Body) error
	event          func(context.Context, sse.Frame) []sse.Frame
	finalize       func(context.Context) []sse.Frame
	client, server MessageTransform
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

// RunRequest applies the request half of the onion.
func (c *Chain) RunRequest(ctx context.Context, query string, header http.Header, body []byte) (http.Header, []byte, error) {
	request := &Request{Header: header, Body: body, query: query}
	for _, registered := range c.instances {
		if transform := registered.request; transform != nil {
			if err := transform(ctx, request); err != nil {
				return request.Header, request.Body, err
			}
		}
	}
	// Attribution observes the final upstream-bound bytes, even when a
	// later registration rewrites the model. Each observer decodes afresh.
	for _, registered := range c.instances {
		if observe := registered.observeRequest; observe != nil {
			observe(request.Body)
		}
	}
	return request.Header, request.Body, nil
}

// RunPrelude applies the response-envelope half of the onion.
func (c *Chain) RunPrelude(ctx context.Context, status int, header http.Header) (int, http.Header, error) {
	prelude := &Prelude{Status: status, Header: header}
	for i := len(c.instances) - 1; i >= 0; i-- {
		if transform := c.instances[i].prelude; transform != nil {
			if err := transform(ctx, prelude); err != nil {
				return prelude.Status, prelude.Header, err
			}
		}
	}
	return prelude.Status, prelude.Header, nil
}

// RunBuffered applies the complete buffered response half of the onion.
func (c *Chain) RunBuffered(ctx context.Context, body []byte) ([]byte, error) {
	buffered := &Body{Bytes: body}
	for i := len(c.instances) - 1; i >= 0; i-- {
		if transform := c.instances[i].buffered; transform != nil {
			if err := transform(ctx, buffered); err != nil {
				return buffered.Bytes, err
			}
		}
	}
	return buffered.Bytes, nil
}

// HasBufferedTransformer reports whether hook presence opts this response into
// whole-body buffering.
func (c *Chain) HasBufferedTransformer() bool {
	for _, registered := range c.instances {
		if registered.buffered != nil {
			return true
		}
	}
	return false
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

// WSClientAdapter runs client hooks in registration order.
func (c *Chain) WSClientAdapter(logCtx context.Context, monitor *Monitor) MessageTransform {
	return c.messageAdapter(logCtx, monitor, hookClientMessageTransform)
}

// WSServerAdapter runs server hooks in reverse registration order.
func (c *Chain) WSServerAdapter(logCtx context.Context, monitor *Monitor) MessageTransform {
	return c.messageAdapter(logCtx, monitor, hookServerMessageTransform)
}

func (c *Chain) messageAdapter(logCtx context.Context, monitor *Monitor, role hookRole) MessageTransform {
	type participant struct {
		name      string
		transform MessageTransform
	}
	var participants []participant
	for _, step := range c.instances {
		transform := step.client
		if role == hookServerMessageTransform {
			transform = step.server
		}
		if transform != nil {
			participants = append(participants, participant{step.name, transform})
		}
	}
	if len(participants) == 0 {
		return nil
	}
	if role == hookServerMessageTransform {
		slices.Reverse(participants)
	}
	watchdog := monitor.NewWatchdog(logCtx, c.overruns)
	return func(ctx context.Context, message *Message) bool {
		for _, p := range participants {
			var emit bool
			watchdog.Invoke(p.name, role, func() { emit = p.transform(ctx, message) })
			if !emit {
				return false
			}
		}
		return true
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
			if a.watchdog == nil {
				pending = append(pending, finalize(ctx)...)
				continue
			}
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
		if a.watchdog == nil {
			transformed = append(transformed, step.event(ctx, frame)...)
			continue
		}
		var output []sse.Frame
		a.watchdog.Invoke(step.name, hookEventTransform, func() {
			output = step.event(ctx, frame)
		})
		transformed = append(transformed, output...)
	}
	return transformed
}
