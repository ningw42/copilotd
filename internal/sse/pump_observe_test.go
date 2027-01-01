package sse

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestPumpNilAndActiveObserversPreserveReaderCorpusFrameForFrame(t *testing.T) {
	const (
		lfFrame       = "event: message_start\ndata: {\"type\":\"ignored\"}\n\n"
		commentFrame  = ": upstream keepalive\n\n"
		unknownFrame  = ": vendor metadata\r\nevent: vendor.future_event\r\ndata: {\"unknown\":true,\r\ndata: \"kept\":\"verbatim\"}\r\n\r\n"
		terminalFrame = "data: {\r\ndata: \"type\": \"response.completed\",\r\ndata: \"unknown\": true\r\ndata: }\r\n\r\n"
	)
	wantOps := []string{
		"write:" + lfFrame, "flush",
		"write:" + commentFrame, "flush",
		"write:" + unknownFrame, "flush",
		"write:" + terminalFrame, "flush",
	}

	for _, name := range []string{"nil", "observed"} {
		t.Run(name, func(t *testing.T) {
			dst := &operationResponseWriter{header: make(http.Header)}
			var observe FrameObserver
			var types []string
			if name == "observed" {
				observe = func(f Frame) {
					if len(dst.ops) != 2*len(types) {
						t.Errorf("observed %q out of order: operations %q", f.Type, dst.ops)
					}
					types = append(types, f.Type)
					data, _ := f.Data()
					clear(data) // An observer owns its evidence, never the wire.
				}
			}
			ctx, cancel := context.WithCancel(context.Background())

			result := Pump(ctx, cancel, io.NopCloser(strings.NewReader(lfFrame+commentFrame+unknownFrame+terminalFrame)), dst, discardLogger(), Policy{
				Terminal: func(eventType string) bool { return eventType == "response.completed" },
				RenderError: func(http.ResponseWriter, Outcome) error {
					t.Fatal("complete corpus unexpectedly synthesized an error")
					return nil
				},
				WriteTimeout: time.Second,
				Clock:        RealClock{},
			}, observe)

			if result != (Result{Outcome: OutcomeClean, Frames: 4, Fallbacks: 2}) {
				t.Errorf("result = %+v, want four frames and two fallbacks", result)
			}
			if observe != nil && strings.Join(types, " ") != "message_start message vendor.future_event response.completed" {
				t.Errorf("observed types = %q", types)
			}
			if len(dst.ops) != len(wantOps) {
				t.Fatalf("operations = %#v, want %#v", dst.ops, wantOps)
			}
			for i := range wantOps {
				if dst.ops[i] != wantOps[i] {
					t.Errorf("operation %d = %q, want %q", i, dst.ops[i], wantOps[i])
				}
			}
		})
	}
}

func TestPumpOptionalTrailerDelivery(t *testing.T) {
	const terminal = "event: interaction.completed\ndata: {}\n\n"
	const trailer = "event: done\r\ndata: [DONE]\r\n\r\n"
	for _, tc := range []struct {
		name     string
		writeErr error
		wantWire string
		want     Result
	}{
		{"clean EOF", nil, terminal + trailer, Result{Outcome: OutcomeClean, Frames: 2}},
		{"trailer write fails", io.ErrClosedPipe, terminal, Result{Outcome: OutcomeClientCancel, Frames: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				body, send := io.Pipe()
				defer send.Close()
				dst := &deadlineResponseWriter{header: make(http.Header)}
				var observed []string
				done := make(chan Result, 1)
				go func() {
					done <- Pump(ctx, cancel, body, dst, discardLogger(), Policy{
						AwaitTrailer:      true,
						Terminal:          func(kind string) bool { return kind == "interaction.completed" },
						KeepaliveInterval: time.Second,
						IdleTimeout:       time.Minute,
						RenderError: func(http.ResponseWriter, Outcome) error {
							t.Error("rendered a second terminal")
							return nil
						},
					}, func(f Frame) { observed = append(observed, f.Type) })
				}()
				if _, err := io.WriteString(send, terminal); err != nil {
					t.Fatal(err)
				}
				time.Sleep(2 * time.Second) // Advance past a keepalive tick in fake time.
				synctest.Wait()
				if string(dst.written) != terminal || dst.flushes != 1 || strings.Join(observed, " ") != "interaction.completed" {
					t.Fatalf("before trailer: wire=%q flushes=%d observed=%q", dst.written, dst.flushes, observed)
				}
				dst.writeErr = tc.writeErr
				if _, err := io.WriteString(send, trailer); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if string(dst.written) != tc.wantWire || dst.flushes != tc.want.Frames || len(dst.deadlineAtWrite) != 2 || strings.Join(observed, " ") != "interaction.completed done" {
					t.Errorf("before EOF: wire=%q writes=%d flushes=%d observed=%q", dst.written, len(dst.deadlineAtWrite), dst.flushes, observed)
				}
				if tc.writeErr == nil {
					if ctx.Err() != nil {
						t.Error("pump stopped before EOF")
					}
					send.Close()
				}
				if got := <-done; got != tc.want {
					t.Errorf("result = %+v, want %+v", got, tc.want)
				}
			})
		})
	}
}

func TestPumpStopsStallStopwatchBeforeSlowObserver(t *testing.T) {
	const frame = "event: response.output_text.delta\ndata: {}\n\n"
	body := newBlockingAfterFrameBody(frame)
	clock := newManualClock()
	entered := make(chan struct{})
	release := make(chan struct{})
	observe := func(Frame) {
		close(entered)
		<-release
	}
	dst := &operationResponseWriter{header: make(http.Header)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan Result, 1)
	go func() {
		done <- Pump(ctx, cancel, body, dst, discardLogger(), Policy{
			Terminal:     func(string) bool { return false },
			RenderError:  func(http.ResponseWriter, Outcome) error { return nil },
			WriteTimeout: time.Minute,
			IdleTimeout:  10 * time.Second,
			Clock:        clock,
		}, observe)
	}()
	<-clock.timerCreated
	<-entered
	clock.Advance(time.Minute)
	select {
	case <-clock.timerFired:
		t.Error("stall stopwatch fired while the observer was running")
	default:
	}
	close(release)
	<-clock.timerReset
	cancel()
	result := <-done

	if result.Outcome != OutcomeClientCancel {
		t.Errorf("Outcome = %q, want %q", result.Outcome, OutcomeClientCancel)
	}
}

func TestPumpCancellationDuringObservationWinsBeforeWriteOrPanicHandling(t *testing.T) {
	const terminal = "event: message_stop\ndata: {}\n\n"
	const trailing = "event: vendor.trailing\ndata: {}\n\n"
	for _, tc := range []struct {
		name, prefix string
		panics       bool
	}{
		{"before terminal", "", false},
		{"after terminal", terminal, false},
		{"before terminal panic", "", true},
		{"after terminal panic", terminal, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			dst := &deadlineResponseWriter{header: make(http.Header)}
			counter := NewSuppressedShimErrorCounter()
			body := newBlockingAfterFrameBody(tc.prefix + trailing)
			result := Pump(ctx, cancel, body, dst, discardLogger(), Policy{
				Terminal:             func(kind string) bool { return kind == "message_stop" },
				RenderError:          func(http.ResponseWriter, Outcome) error { t.Error("disconnect synthesized an error"); return nil },
				SuppressedShimErrors: counter,
			}, func(f Frame) {
				if f.Type == "vendor.trailing" {
					cancel()
					if tc.panics {
						panic("canceled observer")
					}
				}
			})
			if result.Outcome != OutcomeClientCancel || result.Frames != strings.Count(tc.prefix, "\n\n") || string(dst.written) != tc.prefix || counter.Count() != 0 {
				t.Errorf("result=%+v wire=%q suppressed=%d; want client_cancel after %q", result, dst.written, counter.Count(), tc.prefix)
			}
		})
	}
}

func TestPumpObserverPanicBeforeTerminalRendersShimError(t *testing.T) {
	const input = "event: response.output_text.delta\ndata: SECRET-FRAME-CONTENT\n\n"
	const nativeTerminal = "native shim terminal"
	dst := &operationResponseWriter{header: make(http.Header)}
	ctx, cancel := context.WithCancel(context.Background())

	result := Pump(ctx, cancel, io.NopCloser(strings.NewReader(input)), dst, discardLogger(), Policy{
		Terminal: func(string) bool { return false },
		RenderError: func(w http.ResponseWriter, outcome Outcome) error {
			if outcome != OutcomeShimError {
				t.Errorf("render outcome = %q, want %q", outcome, OutcomeShimError)
			}
			if _, err := io.WriteString(w, nativeTerminal); err != nil {
				return err
			}
			return http.NewResponseController(w).Flush()
		},
		WriteTimeout: time.Second,
		Clock:        RealClock{},
	}, func(Frame) { panic("SECRET-PANIC-VALUE") })

	if result.Outcome != OutcomeShimError || result.Frames != 0 {
		t.Errorf("Result = %#v, want shim_error with no upstream frames", result)
	}
	if got := strings.Join(dst.ops, "|"); got != "write:"+nativeTerminal+"|flush" {
		t.Errorf("operations = %#v, want only the native shim terminal", dst.ops)
	}
}

func TestPumpObserverPanicAfterTerminalIsSuppressed(t *testing.T) {
	const terminal = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	const trailing = "event: vendor.trailing\ndata: SECRET-FRAME-CONTENT\n\n"
	var logs bytes.Buffer
	counter := NewSuppressedShimErrorCounter()
	dst := &operationResponseWriter{header: make(http.Header)}
	ctx, cancel := context.WithCancel(context.Background())

	logger := slog.New(slog.NewTextHandler(&logs, nil))
	result := Pump(ctx, cancel, io.NopCloser(strings.NewReader(terminal+trailing)), dst, logger, Policy{
		Terminal: func(eventType string) bool { return eventType == "message_stop" },
		RenderError: func(http.ResponseWriter, Outcome) error {
			t.Error("post-terminal panic rendered a second terminal")
			return nil
		},
		WriteTimeout:         time.Second,
		Clock:                RealClock{},
		SuppressedShimErrors: counter,
	}, func(frame Frame) {
		if frame.Type != "message_stop" {
			panic("SECRET-PANIC-VALUE")
		}
	})

	if result.Outcome != OutcomeClean || result.Frames != 1 {
		t.Errorf("Result = %#v, want one terminal frame and clean outcome", result)
	}
	if got := strings.Join(dst.ops, "|"); got != "write:"+terminal+"|flush" {
		t.Errorf("operations = %#v, want only the upstream terminal", dst.ops)
	}
	if counter.Count() != 1 {
		t.Errorf("suppressed shim error count = %d, want 1", counter.Count())
	}
	logText := logs.String()
	if !strings.Contains(logText, "suppressed post-terminal shim error") || !strings.Contains(logText, "stage=transform") {
		t.Errorf("warning = %q, want suppression message and transform stage", logText)
	}
	for _, secret := range []string{"SECRET-PANIC-VALUE", "SECRET-FRAME-CONTENT"} {
		if strings.Contains(logText, secret) {
			t.Errorf("warning leaked %q: %s", secret, logText)
		}
	}
}

type operationResponseWriter struct {
	header http.Header
	ops    []string
}

func (w *operationResponseWriter) Header() http.Header              { return w.header }
func (w *operationResponseWriter) WriteHeader(int)                  {}
func (w *operationResponseWriter) SetWriteDeadline(time.Time) error { return nil }

func (w *operationResponseWriter) Write(p []byte) (int, error) {
	w.ops = append(w.ops, "write:"+string(p))
	return len(p), nil
}

func (w *operationResponseWriter) Flush() { w.ops = append(w.ops, "flush") }
