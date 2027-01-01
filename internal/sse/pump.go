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
	// OutcomeShimError means an observer panicked before a terminal reached the client.
	OutcomeShimError Outcome = "shim_error"
)

// FrameObserver runs synchronously before an upstream frame is written. It
// receives the advisory type and can read data, but cannot edit the wire.
type FrameObserver func(Frame)

// Result counts successfully flushed upstream frames, excluding local signals.
// Fallbacks counts upstream frames classified via the JSON fallback because
// their event line was absent or empty.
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
	// SuppressedShimErrors counts post-terminal observer panics hidden
	// from the wire by no-double-up when non-nil.
	SuppressedShimErrors *SuppressedShimErrorCounter
}

type readResult struct {
	frame Frame
	err   error
}

// Pump observes, writes and flushes each complete upstream frame verbatim.
// Every exit cancels the upstream context, closes the response body, then
// waits for the reader goroutine to exit.
func Pump(ctx context.Context, cancel context.CancelFunc, body io.ReadCloser, dst http.ResponseWriter, logger *slog.Logger, policy Policy, observe FrameObserver) (result Result) {
	clock := policy.Clock
	if clock == nil {
		clock = RealClock{}
	}
	writer := NewWriter(dst, policy.WriteTimeout, clock.Now)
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
			_ = writer.renewDeadline()
		}
	}()

	write := func(p []byte) bool {
		if err := writer.writeAndFlush(p); err != nil {
			result.Outcome = OutcomeClientCancel
			return false
		}
		return true
	}
	sawTerminal := false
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
		if !write([]byte(":\n\n")) {
			return false
		}
		result.Keepalives++
		resetTimer(keepalive, policy.KeepaliveInterval)
		return true
	}
	for {
		var read readResult
		var stallAt time.Time
		haveRead := false
		stallFired := false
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
			renderOutcome(OutcomeStall)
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
				renderOutcome(OutcomeSynthesized)
				return result
			}
			renderOutcome(OutcomeUpstreamError)
			return result
		}
		if observe != nil {
			panicked := invokeObserver(observe, read.frame)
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
		if !write(read.frame.raw) {
			return result
		}
		result.Frames++
		if reader.dataOnly {
			if read.frame.hasSingleDataValue(policy.TerminalData) {
				result.Outcome = OutcomeClean
				return result
			}
		} else if policy.Terminal(read.frame.Type) {
			sawTerminal = true
		}
		if sawTerminal && policy.AwaitTrailer {
			keepaliveC = nil
		} else if keepalive != nil {
			resetTimer(keepalive, policy.KeepaliveInterval)
		}
		if stall != nil {
			resetTimer(stall, policy.IdleTimeout)
		}
	}
}

func invokeObserver(observe FrameObserver, frame Frame) (panicked bool) {
	defer func() { panicked = recover() != nil }()
	observe(frame)
	return false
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
