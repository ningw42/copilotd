package report

import (
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/usage/pricing"
)

func TestNewUsesPublishedReadLimits(t *testing.T) {
	if MaxModelBytes != 1<<20 {
		t.Fatalf("MaxModelBytes = %d, want 1 MiB", MaxModelBytes)
	}
	want := readLimits{
		maxRows:               1_000_000,
		maxGroups:             10_000,
		maxDistinctModelBytes: 1 << 20,
	}
	if got := New(nil, nil).limits; got != want {
		t.Fatalf("production read limits = %+v, want %+v", got, want)
	}
}

// NewReadLimitsForTest is compiled only into this package's test binary. It
// keeps the Query interface while shrinking policy limits
// so boundary behavior does not require production-scale fixtures.
func NewReadLimitsForTest(history HistoryReader, source pricing.Source, maxRows, maxGroups, maxDistinctModelBytes int) *Reporter {
	reader := New(history, source)
	reader.limits.maxRows = maxRows
	reader.limits.maxGroups = maxGroups
	reader.limits.maxDistinctModelBytes = maxDistinctModelBytes
	return reader
}

func SetClockForTest(reader *Reporter, now func() time.Time) {
	reader.now = now
}

func SetNowForTest(reader *Reporter, now time.Time) {
	SetClockForTest(reader, func() time.Time { return now })
}
