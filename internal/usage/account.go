package usage

import "math"

// Accounting is the comparable, chargeable part of one Turn. Nil counts are
// unknown, not zero. Context selection can use the full unsigned sum even if
// it cannot be represented as a signed report metric.
type Accounting struct {
	OrdinaryInput      *int64
	Output             int64
	CacheRead          *int64
	CacheWrite         *int64
	CompleteInput      *uint64
	CompleteInputInt64 *int64
	MissingUsage       bool
	InconsistentUsage  bool
}

// Account applies Protocol rules before aggregation or valuation. Currently
// no optional completion evidence changes the interpretation of token counts.
func Account(native Usage, _ Evidence) Accounting {
	switch u := native.(type) {
	case MessagesUsage:
		a, canCombine := chargeableCounts(u.InputTokens, u.OutputTokens, u.CacheReadInputTokens, u.CacheCreationInputTokens)
		if u.InputTokens >= 0 {
			a.OrdinaryInput = new(u.InputTokens)
		}
		if canCombine {
			// Two nonnegative int64 counts always fit; guard the third.
			total := uint64(u.InputTokens) + uint64(*a.CacheRead)
			if uint64(*a.CacheWrite) > math.MaxUint64-total {
				a.InconsistentUsage = true
			} else {
				a.setCompleteInput(total + uint64(*a.CacheWrite))
			}
		}
		return a
	case ResponsesUsage:
		a, canCombine := chargeableCounts(u.InputTokens, u.OutputTokens, u.CachedTokens, u.CacheWriteTokens)
		if u.InputTokens >= 0 {
			a.setCompleteInput(uint64(u.InputTokens))
		}
		if canCombine {
			if *a.CacheRead > u.InputTokens || *a.CacheWrite > u.InputTokens-*a.CacheRead {
				a.InconsistentUsage = true
			} else {
				a.OrdinaryInput = new(u.InputTokens - *a.CacheRead - *a.CacheWrite)
			}
		}
		return a
	default:
		return Accounting{InconsistentUsage: true}
	}
}

// Missing and inconsistent can coexist. A negative output disqualifies the
// Turn for valuation but does not invalidate its input arithmetic.
func chargeableCounts(input, output int64, read, write *int64) (a Accounting, canCombine bool) {
	invalidInput := input < 0 || read != nil && *read < 0 || write != nil && *write < 0
	a = Accounting{
		Output: output, CacheRead: read, CacheWrite: write,
		MissingUsage:      read == nil || write == nil,
		InconsistentUsage: invalidInput || output < 0,
	}
	return a, !invalidInput && !a.MissingUsage
}

func (a *Accounting) setCompleteInput(input uint64) {
	a.CompleteInput = &input
	if input <= math.MaxInt64 {
		a.CompleteInputInt64 = new(int64(input))
	}
}
