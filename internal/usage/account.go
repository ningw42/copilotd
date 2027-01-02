package usage

import "math"

// InputBasis says whether the native input count includes cache reads and writes.
type InputBasis uint8

const (
	InputInclusive InputBasis = iota + 1
	InputExclusive
)

// Accounting is the comparable, chargeable part of one Turn. Nil counts are
// unknown, not zero. Context selection can use the full unsigned sum even if
// it cannot be represented as a signed report metric.
type Accounting struct {
	InputBasis            InputBasis
	CompleteInput         *uint64
	CompleteInputInt64    *int64
	CompleteInputOverflow bool
	OrdinaryInput         *int64
	Output                int64
	CacheRead             *int64
	CacheWrite            *int64
	InconsistentUsage     bool
}

// Account applies Protocol rules independently of optional completion evidence.
func Account(native Usage, _ Evidence) Accounting {
	if native == nil {
		return Accounting{InconsistentUsage: true}
	}
	return native.Account()
}

func (u MessagesUsage) Account() Accounting {
	a := Accounting{InputBasis: InputExclusive, Output: u.OutputTokens, CacheRead: u.CacheReadInputTokens, CacheWrite: u.CacheCreationInputTokens}
	if u.InputTokens >= 0 {
		a.OrdinaryInput = new(u.InputTokens)
	}
	invalidInput := u.InputTokens < 0 || negative(a.CacheRead) || negative(a.CacheWrite)
	a.InconsistentUsage = invalidInput || a.Output < 0
	if invalidInput || a.CacheRead == nil || a.CacheWrite == nil {
		return a
	}
	// Two nonnegative int64 counts always fit; guard the third.
	total := uint64(u.InputTokens) + uint64(*a.CacheRead)
	if uint64(*a.CacheWrite) > math.MaxUint64-total {
		a.CompleteInputOverflow = true
		a.InconsistentUsage = true
		return a
	}
	total += uint64(*a.CacheWrite)
	a.CompleteInput = &total
	a.CompleteInputOverflow = total > math.MaxInt64
	if !a.CompleteInputOverflow {
		a.CompleteInputInt64 = new(int64(total))
	}
	return a
}

func (u ResponsesUsage) Account() Accounting {
	input, read, write := u.InputTokens, u.CachedTokens, u.CacheWriteTokens
	a := Accounting{InputBasis: InputInclusive, Output: u.OutputTokens, CacheRead: read, CacheWrite: write}
	if input >= 0 {
		a.CompleteInput, a.CompleteInputInt64 = new(uint64(input)), &input
	}
	if input < 0 || a.Output < 0 || negative(read) || negative(write) ||
		read != nil && *read > input || write != nil && *write > input ||
		read != nil && write != nil && *read > input-*write {
		a.InconsistentUsage = true
	} else if read != nil && write != nil {
		a.OrdinaryInput = new(input - *read - *write)
	}
	return a
}

func negative(n *int64) bool { return n != nil && *n < 0 }

// InputLessKnownCache checks the accounting identities and subtracts only
// reported cache counts. The remainder may include unreported cache usage;
// it is not a substitute for OrdinaryInput in comparable metrics.
func (a Accounting) InputLessKnownCache() (int64, bool) {
	if a.InconsistentUsage || a.CompleteInput == nil {
		return 0, false
	}
	remaining := *a.CompleteInput
	if remaining > math.MaxInt64 {
		// Only exclusive input can have a valid unsigned context larger
		// than the largest signed report metric.
		if a.InputBasis != InputExclusive || !a.CompleteInputOverflow || a.CompleteInputInt64 != nil {
			return 0, false
		}
	} else if a.CompleteInputOverflow || a.CompleteInputInt64 == nil || *a.CompleteInputInt64 != int64(remaining) {
		return 0, false
	}
	for _, count := range []*int64{a.CacheRead, a.CacheWrite} {
		if count != nil {
			if *count < 0 || uint64(*count) > remaining {
				return 0, false
			}
			remaining -= uint64(*count)
		}
	}
	if a.InputBasis != InputExclusive && a.InputBasis != InputInclusive {
		return 0, false
	}
	if a.CacheRead == nil || a.CacheWrite == nil {
		return int64(remaining), a.InputBasis == InputInclusive && a.OrdinaryInput == nil
	}
	return int64(remaining), a.OrdinaryInput != nil && *a.OrdinaryInput >= 0 && uint64(*a.OrdinaryInput) == remaining
}
