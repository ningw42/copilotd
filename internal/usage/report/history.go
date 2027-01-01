package report

import (
	"context"
	"errors"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/pricing"
)

// Transfer bounds for history fields, in bytes. v3 needs only a lookup
// candidate from the potentially much longer stored service tier.
const (
	MaxModelBytes       = 1 << 20
	MaxTransportBytes   = 64
	MaxServiceTierBytes = pricing.MaxServiceTierLookupBytes
)

var (
	ErrRowTooLarge        = errors.New("usage history row exceeds the transfer limit")
	ErrHistoryUnavailable = errors.New("usage history is unavailable")
)

// HistoryScan selects [StartMS, EndMS) in Unix milliseconds. An empty Protocol
// selects all Protocols; a nil Model selects all exact Reported models.
type HistoryScan struct {
	StartMS, EndMS int64
	Protocol       usage.Protocol
	Model          *string
	// MaxRows bounds selected rows before decoding. Zero means no row cap.
	MaxRows int
}

// CheckRow applies the report's row budget before examining the next selected
// row, even if that row turns out to be malformed.
func (s HistoryScan) CheckRow(number int) error {
	if s.MaxRows > 0 && number > s.MaxRows {
		return tooLarge()
	}
	return nil
}

// Includes reports whether the scan selects this Protocol.
func (s HistoryScan) Includes(protocol usage.Protocol) bool {
	return s.Protocol == "" || s.Protocol == protocol
}

// Validate rejects unknown Protocols and unbounded comparisons before a scan.
func (s HistoryScan) Validate() error {
	switch s.Protocol {
	case "", usage.ProtocolMessages, usage.ProtocolResponses:
	default:
		return ErrHistoryUnavailable
	}
	if s.Model != nil && len(*s.Model) > MaxModelBytes {
		return ErrRowTooLarge
	}
	return nil
}

// StoredTurn contains only the completion facts needed for reporting. Evidence
// is bounded to service-tier lookup candidates, not the raw stored metadata.
type StoredTurn struct {
	AtMS      int64
	Model     string
	Transport usage.Transport
	Usage     usage.Usage
	Evidence  usage.Evidence
}

// HistoryReader streams one committed snapshot in nondecreasing timestamp
// order. Call HistoryScan.CheckRow with the one-based selected row number
// before decoding each row. Exceeding a positive MaxRows returns *Error with
// code TooLarge. Each visit receives an immutable Turn, independent of scan buffers.
// Stop on a visitor or context error and preserve it for errors.Is. Storage
// failures (including cleanup) invalidate the scan with ErrHistoryUnavailable;
// oversized selected rows return ErrRowTooLarge instead.
type HistoryReader interface {
	Scan(ctx context.Context, scan HistoryScan, visit func(StoredTurn) error) error
}
