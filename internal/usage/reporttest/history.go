// Package reporttest provides in-memory fixtures for Usage report tests.
package reporttest

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"errors"
	"slices"
	"testing"
	"unicode/utf8"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/report"
)

// UnexpectedHistory fails the test if validation reaches history scanning.
type UnexpectedHistory struct{ T testing.TB }

func (h UnexpectedHistory) Scan(context.Context, report.HistoryScan, func(report.StoredTurn) error) error {
	h.T.Helper()
	h.T.Error("scanned history before validating query")
	return report.ErrHistoryUnavailable
}

type history []report.StoredTurn

// History takes immutable Turns, independently of their insertion order.
func History(turns ...usage.Turn) report.HistoryReader {
	h := make(history, 0, len(turns))
	for _, turn := range turns {
		row := report.StoredTurn{AtMS: turn.At.UnixMilli(), Model: turn.Model, Transport: turn.Transport, Usage: turn.Usage}
		if tier := turn.Evidence.ServiceTier; turn.Usage.Protocol() == usage.ProtocolResponses && tier != nil && len(*tier) <= report.MaxEvidenceBytes {
			// Match the v1 reader’s 64-byte encoded evidence bound, including
			// escaping. Retain malformed text so only a selected row fails Scan.
			quoted, err := jsontext.AppendQuote(nil, *tier)
			if err != nil || len(quoted)+len(`{"service_tier":}`) <= report.MaxEvidenceBytes {
				row.Evidence.ServiceTier = tier
			}
		}
		h = append(h, row)
	}
	slices.SortStableFunc(h, func(a, b report.StoredTurn) int { return cmp.Compare(a.AtMS, b.AtMS) })
	return h
}

func (h history) Scan(ctx context.Context, scan report.HistoryScan, visit func(report.StoredTurn) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := scan.Validate(); err != nil {
		return err
	}
	examined := 0
	for _, row := range h {
		if err := ctx.Err(); err != nil {
			return err
		}
		if row.AtMS >= scan.EndMS {
			break
		}
		if row.AtMS < scan.StartMS || !scan.Includes(row.Usage.Protocol()) || scan.Model != nil && *scan.Model != row.Model {
			continue
		}
		examined++
		if err := scan.CheckRow(examined); err != nil {
			return err
		}
		if len(row.Model) > report.MaxModelBytes {
			return report.ErrRowTooLarge
		}
		if !utf8.ValidString(row.Model) || len(row.Transport) > report.MaxTransportBytes || !validCounts(row.Usage) {
			return report.ErrHistoryUnavailable
		}
		if tier := row.Evidence.ServiceTier; tier != nil && !utf8.ValidString(*tier) {
			return report.ErrHistoryUnavailable
		}
		if err := visit(row); err != nil {
			return errors.Join(err, ctx.Err())
		}
	}
	return ctx.Err()
}

func validCounts(native usage.Usage) bool {
	switch u := native.(type) {
	case usage.MessagesUsage:
		return nonnegative(usage.MessagesProjection(), u)
	case usage.ResponsesUsage:
		return nonnegative(usage.ResponsesProjection(), u)
	default:
		return false
	}
}

func nonnegative[U usage.Usage](projection usage.Projection[U], native U) bool {
	for _, count := range projection.All() {
		if value, ok := count.Value(native); ok && value < 0 {
			return false
		}
	}
	return true
}
