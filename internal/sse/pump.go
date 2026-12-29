package sse

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/ningw42/copilotd/internal/logging"
)

// Outcome describes how an SSE stream ended.
type Outcome string

const (
	OutcomeClean         Outcome = "clean"
	OutcomeSynthesized   Outcome = "synthesized"
	OutcomeStall         Outcome = "stall"
	OutcomeClientCancel  Outcome = "client_cancel"
	OutcomeUpstreamError Outcome = "upstream_error"
	// OutcomeShimError means the injected FrameTransformer panicked before a
	// terminal reached the client. In production, the transformer is the shim
	// chain's stream adapter.
	OutcomeShimError Outcome = "shim_error"
)

// FrameTransformer is the payload-opaque transform boundary owned by the SSE
// engine. Transform maps one upstream frame to zero or more client-facing
// frames; Finalize releases frames held until a pre-terminal stream teardown.
type FrameTransformer interface {
	Transform(context.Context, Frame) []Frame
	Finalize(context.Context) []Frame
}

// Result is the request-level summary returned by Pump. Frames counts
// successfully written client-facing frames; synthesized frames are not
// transformer output and are therefore not included. Fallbacks counts upstream
// frames classified via the JSON fallback because their event line was absent or empty.
type Result struct {
	Outcome    Outcome
	Frames     int
	Fallbacks  int
	Keepalives int // Injected comments flushed downstream, never upstream frames.
}

// Policy supplies the Endpoint-specific decisions while Pump owns only stream
// mechanics. RenderError must write surface-native bytes to the supplied
// deadline-bounded ResponseWriter.
type Policy struct {
	// TerminalData is the single data field value that identifies a data-only
	// terminal event. Flush it and close immediately, without awaiting EOF.
	TerminalData string
	// FallbackField selects a top-level JSON field for unnamed frames on
	// named-event streams. Empty defaults to "type".
	FallbackField string
	// AwaitTrailer waits for optional trailing frames until EOF or stall,
	// instead of closing on the next idle keepalive tick.
	AwaitTrailer bool
	Terminal     func(eventType string) bool
	RenderError  func(http.ResponseWriter, Outcome) error
	WriteTimeout time.Duration
	IdleTimeout  time.Duration
	// KeepaliveInterval is an idle-gap interval. Zero disables injection.
	KeepaliveInterval time.Duration
	Clock             Clock
	OnFallback        func()
	// SuppressedShimErrors counts post-terminal FrameTransformer panics hidden
	// from the wire by no-double-up when non-nil.
	SuppressedShimErrors *SuppressedShimErrorCounter
}

type readResult struct {
	frame Frame
	err   error
}

// Pump transforms complete upstream SSE frames when transformer is non-nil,
// writes and flushes each resulting client-facing frame, and preserves upstream
// frames verbatim when transformer is nil. Every exit follows cancel-then-join:
// cancel the upstream context, close the response body, then wait for the reader
// goroutine to exit.
func Pump(ctx context.Context, cancel context.CancelFunc, body io.ReadCloser, dst http.ResponseWriter, logger *slog.Logger, policy Policy, transformer FrameTransformer) (result Result) {
	clock := policy.Clock
	if clock == nil {
		clock = RealClock{}
	}
	writer := NewWriter(dst, policy.WriteTimeout, clock.Now)
	controller := http.NewResponseController(writer)
	var stall Timer
	var stallC <-chan time.Time
	if policy.IdleTimeout > 0 {
		// Pump is entered immediately after the forwarder commits the response,
		// so creating the timer here arms the stopwatch at the commit point.
		stall = clock.NewTimer(policy.IdleTimeout)
		stallC = stall.C()
		defer stopTimer(stall)
	}
	var keepalive Timer
	var keepaliveC <-chan time.Time
	if policy.KeepaliveInterval > 0 {
		keepalive = clock.NewTimer(policy.KeepaliveInterval)
		keepaliveC = keepalive.C()
		defer stopTimer(keepalive)
	}

	// Publish the completed read before sampling its timestamp: once Now has
	// observed progress, timer arbitration must be able to find that read even
	// if the reader is descheduled before Now returns. The unbuffered timestamp
	// handoff also acknowledges consumption, so only one result can be pending
	// and the reader cannot read ahead farther than the old direct handoff.
	reads := make(chan readResult, 1)
	readTimes := make(chan time.Time)
	readerExited := make(chan struct{})
	fallbacks := 0
	reader := NewReader(body, func() {
		fallbacks++
		if policy.OnFallback != nil {
			policy.OnFallback()
		}
	})
	reader.dataOnly = policy.TerminalData != ""
	reader.fallbackField = policy.FallbackField
	go func() {
		defer close(readerExited)
		defer close(reads)
		for {
			frame, err := reader.Read()
			select {
			case reads <- readResult{frame: frame, err: err}:
			case <-ctx.Done():
				return
			}
			select {
			case readTimes <- clock.Now():
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	defer func() {
		cancel()
		_ = body.Close()
		<-readerExited
		result.Fallbacks = fallbacks
		if policy.AwaitTrailer && result.Outcome == OutcomeClean {
			// net/http still has to write the final HTTP chunk on handler return.
			_ = controller.SetWriteDeadline(clock.Now().Add(policy.WriteTimeout))
		}
	}()

	sawTerminal := false
	// Return false when the stream is finished (disconnect or data-only terminal event).
	writeFrames := func(frames []Frame) bool {
		for _, frame := range frames {
			if _, err := writer.Write(frame.Raw); err != nil {
				result.Outcome = OutcomeClientCancel
				return false
			}
			if err := controller.Flush(); err != nil {
				result.Outcome = OutcomeClientCancel
				return false
			}
			result.Frames++
			if reader.dataOnly {
				if frame.hasSingleDataValue(policy.TerminalData) {
					result.Outcome = OutcomeClean
					return false
				}
			} else if policy.Terminal(frame.Type) {
				sawTerminal = true
			}
			if sawTerminal && policy.AwaitTrailer {
				keepaliveC = nil
				// The wait for a trailer or EOF may outlast this completed write.
				// Don't let its deadline expire while no writes are in progress.
				if err := controller.SetWriteDeadline(time.Time{}); err != nil {
					result.Outcome = OutcomeClientCancel
					return false
				}
			} else if keepalive != nil {
				resetTimer(keepalive, policy.KeepaliveInterval)
			}
		}
		return true
	}
	renderOutcome := func(outcome Outcome) {
		result.Outcome = outcome
		if err := policy.RenderError(writer, outcome); err != nil {
			result.Outcome = OutcomeClientCancel
		}
	}
	recordSuppressedShimPanic := func() {
		if policy.SuppressedShimErrors != nil {
			policy.SuppressedShimErrors.Increment()
		}
		logger.WarnContext(ctx, "suppressed post-terminal shim error", slog.String(logging.StageKey, "transform"))
	}
	writeKeepalive := func() bool {
		if _, err := writer.Write([]byte(":\n\n")); err != nil {
			result.Outcome = OutcomeClientCancel
			return false
		}
		if err := controller.Flush(); err != nil {
			result.Outcome = OutcomeClientCancel
			return false
		}
		result.Keepalives++
		resetTimer(keepalive, policy.KeepaliveInterval)
		return true
	}
	finishPreTerminal := func(cause Outcome) {
		if transformer != nil {
			frames, panicked := invokeFinalize(ctx, transformer)
			// A disconnect is authoritative even if it arrives while Finalize is
			// running. Its output is still held and must not reach the client.
			if ctx.Err() != nil {
				result.Outcome = OutcomeClientCancel
				return
			}
			if panicked {
				renderOutcome(OutcomeShimError)
				return
			}
			if !writeFrames(frames) {
				return
			}
			if sawTerminal {
				result.Outcome = OutcomeClean
				return
			}
		}
		renderOutcome(cause)
	}
	for {
		var read readResult
		var stallAt time.Time
		haveRead := false
		stallFired := false
		keepaliveFired := false
		select {
		case <-ctx.Done():
			result.Outcome = OutcomeClientCancel
			return result
		case tick := <-stallC:
			stallAt = tick
			// Client cancellation is authoritative when it races a stall tick.
			if ctx.Err() != nil {
				result.Outcome = OutcomeClientCancel
				return result
			}
			// A frame received no later than the stall tick proves upstream
			// progress even when a slow downstream keepalive write delayed this
			// loop from accepting the reader's handoff.
			select {
			case next, ok := <-reads:
				if !ok {
					if ctx.Err() != nil {
						result.Outcome = OutcomeClientCancel
					}
					return result
				}
				read = next
				haveRead = true
			default:
				stallFired = true
			}
		case <-keepaliveC:
			keepaliveFired = true
			// Client cancellation is authoritative when it races a keepalive tick.
			if ctx.Err() != nil {
				result.Outcome = OutcomeClientCancel
				return result
			}
			// If a real frame is already waiting, it ended the idle gap before
			// this tick. Prefer it even when select chose both ready arms fairly.
			select {
			case next, ok := <-reads:
				if !ok {
					if ctx.Err() != nil {
						result.Outcome = OutcomeClientCancel
					}
					return result
				}
				read = next
				haveRead = true
			default:
				if sawTerminal {
					result.Outcome = OutcomeClean
					return result
				}
				if !writeKeepalive() {
					return result
				}
				continue
			}
		case next, ok := <-reads:
			if !ok {
				if ctx.Err() != nil {
					result.Outcome = OutcomeClientCancel
				}
				return result
			}
			read = next
			haveRead = true
		}
		if haveRead {
			// This read is already complete; only its clock sample can still be
			// in flight. Never wait for an unfinished upstream Read on a timer.
			var receivedAt time.Time
			select {
			case receivedAt = <-readTimes:
			case <-ctx.Done():
				result.Outcome = OutcomeClientCancel
				return result
			}
			// If a read and stall tick were both ready and select chose the
			// read, order them by the captured time, not random case choice.
			if stall != nil && stallAt.IsZero() {
				select {
				case stallAt = <-stallC:
				default:
				}
			}
			stallFired = !stallAt.IsZero() && receivedAt.After(stallAt)
		}
		if stallFired {
			if ctx.Err() != nil {
				result.Outcome = OutcomeClientCancel
				return result
			}
			if sawTerminal {
				result.Outcome = OutcomeClean
				return result
			}
			finishPreTerminal(OutcomeStall)
			return result
		}
		if read.err == nil {
			// Stop the stopwatch at receipt, before any downstream work.
			stopTimer(stall)
		}
		// Cancellation can make both select arms ready at once. Re-checking it
		// here keeps the client-disconnect outcome authoritative and prevents a
		// concurrent upstream read error from rendering a terminal afterward.
		if ctx.Err() != nil {
			result.Outcome = OutcomeClientCancel
			return result
		}
		if read.err != nil {
			if sawTerminal {
				result.Outcome = OutcomeClean
				return result
			}
			if read.err == io.EOF {
				finishPreTerminal(OutcomeSynthesized)
				return result
			}
			finishPreTerminal(OutcomeUpstreamError)
			return result
		}
		frames := []Frame{read.frame}
		if transformer != nil {
			var panicked bool
			frames, panicked = invokeTransform(ctx, transformer, read.frame)
			if ctx.Err() != nil {
				result.Outcome = OutcomeClientCancel
				return result
			}
			if panicked {
				if sawTerminal {
					recordSuppressedShimPanic()
					result.Outcome = OutcomeClean
				} else {
					renderOutcome(OutcomeShimError)
				}
				return result
			}
		}
		if !writeFrames(frames) {
			return result
		}
		if keepaliveFired && len(frames) == 0 {
			if sawTerminal {
				result.Outcome = OutcomeClean
				return result
			}
			if !writeKeepalive() {
				return result
			}
		}
		if stall != nil {
			resetTimer(stall, policy.IdleTimeout)
		}
	}
}

func invokeTransform(ctx context.Context, transformer FrameTransformer, frame Frame) (frames []Frame, panicked bool) {
	defer recoverFrameTransformerPanic(&frames, &panicked)
	return transformer.Transform(ctx, frame), false
}

func invokeFinalize(ctx context.Context, transformer FrameTransformer) (frames []Frame, panicked bool) {
	defer recoverFrameTransformerPanic(&frames, &panicked)
	return transformer.Finalize(ctx), false
}

func recoverFrameTransformerPanic(frames *[]Frame, panicked *bool) {
	if recover() != nil {
		*frames = nil
		*panicked = true
	}
}

func stopTimer(timer Timer) {
	if timer == nil {
		return
	}
	if !timer.Stop() {
		select {
		case <-timer.C():
		default:
		}
	}
}

func resetTimer(timer Timer, d time.Duration) {
	stopTimer(timer)
	timer.Reset(d)
}
