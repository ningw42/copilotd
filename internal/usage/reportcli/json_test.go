package reportcli_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/usage/reportcli"
)

func TestCommandPricingJSONPreservesLiteralWireBytesIndependentOfDetails(t *testing.T) {
	raw := []byte(`{ "schema_version": 2, "extra": [9007199254740993], "amount":"0.00057" }`)
	for _, details := range []bool{false, true} {
		if got := run(t, stubClient{raw: raw}, details, true); got != string(raw)+"\n" {
			t.Fatalf("got %q", got)
		}
	}
}

func TestCommandExplainsOlderDaemonWithoutInventingCostCoverage(t *testing.T) {
	assertFetchFailure(t, errors.New("upgrade the copilotd daemon to serve /usage/v2/report"))
}

func assertFetchFailure(t *testing.T, failure error) {
	t.Helper()
	for _, jsonMode := range []bool{false, true} {
		var out bytes.Buffer
		client := stubClient{r: commandReport(t), raw: []byte("partial"), err: failure}
		err := reportcli.Run(t.Context(), client, reportcli.Options{Timezone: new("UTC"), Timeout: time.Second, JSON: jsonMode}, &out)
		if !errors.Is(err, failure) || out.Len() != 0 {
			t.Fatalf("output=%s err=%v", out.String(), err)
		}
	}
}

// A writer may fail after accepting some bytes, or short-write without an error.
// In JSON mode the final newline is part of successful output, not best effort.
func TestCommandReturnsPartialShortAndNewlineOutputFailures(t *testing.T) {
	raw := []byte(`{"schema_version":2}`)
	client := stubClient{r: commandReport(t), raw: raw}
	utc := "UTC"
	for _, jsonMode := range []bool{false, true} {
		for _, tc := range []struct {
			name  string
			limit int
			err   error
		}{{"body failure", 0, io.ErrClosedPipe}, {"partial body failure", 5, io.ErrClosedPipe}, {"short body", 5, nil}, {"newline failure", len(raw), io.ErrClosedPipe}, {"short newline", len(raw), nil}} {
			// Newline boundary belongs to original-byte JSON.
			if !jsonMode && tc.limit == len(raw) {
				continue
			}
			t.Run(tc.name+map[bool]string{true: "/JSON", false: "/text"}[jsonMode], func(t *testing.T) {
				out := &limitedOutput{remaining: tc.limit, err: tc.err}
				err := reportcli.Run(context.Background(), client, reportcli.Options{Timezone: &utc, JSON: jsonMode, Details: true, Timeout: time.Second}, out)
				if err == nil {
					t.Fatal("partial output succeeded")
				}
				if jsonMode && tc.limit == len(raw) && out.buffer.String() != string(raw) {
					t.Fatal("newline failure did not retain original complete body")
				}
			})
		}
	}
}

type limitedOutput struct {
	remaining int
	err       error
	buffer    bytes.Buffer
}

func (w *limitedOutput) Write(p []byte) (int, error) {
	n := min(w.remaining, len(p))
	w.buffer.Write(p[:n])
	w.remaining -= n
	if n < len(p) {
		return n, w.err
	}
	return n, nil
}
