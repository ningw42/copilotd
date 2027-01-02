package reporthttp

import (
	"math"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/report"
)

// These wire cross-checks run after decoding nonnegative counts and validating
// their denominators. They do not reprice history or recalculate subtotals.
func validPricingMatch(a report.ModelAggregate) bool {
	u := a.Cost.Unpriced
	switch a.PricingMatch.Status {
	case report.PricingMatchUnknown:
		return u.UnknownModel == a.Turns
	case report.PricingMatchAmbiguous:
		return u.AmbiguousModel == a.Turns
	case report.PricingMatchMatched:
		return u.UnknownModel == 0 && u.AmbiguousModel == 0
	}
	return false
}

// The decoder has already partitioned at most report.MaxRows Turns across
// Protocols. Coverage sums therefore fit; token sums still need checked adds.
type metricTotal struct{ tokens, turns int64 }

func (m *metricTotal) add(c report.Count) bool {
	n := knownSum(c)
	if n > math.MaxInt64-m.tokens {
		return false
	}
	m.tokens += n
	m.turns += c.CoveredTurns
	return true
}

type coverageGroup struct {
	input, output, read, write metricTotal
	minBoth, maxBoth           int64
}

func (g *coverageGroup) add(n *report.NativeTotal, names usage.ComparableMetrics) bool {
	read, write := n.Usage[names.CacheRead], n.Usage[names.CacheWrite]
	// Cache counts can overlap only within the same Protocol. Bound the
	// intersection before combining Protocols, not after.
	g.minBoth += max(0, read.CoveredTurns-(n.Turns-write.CoveredTurns))
	g.maxBoth += min(read.CoveredTurns, write.CoveredTurns)
	return g.input.add(n.Usage[names.Input]) && g.output.add(n.Usage[names.Output]) && g.read.add(read) && g.write.add(write)
}

// Each derived count requires both cache counts. If one category has no
// additional coverage, its entire sum must fit inside the covered input.
func (g coverageGroup) fitsCache(covered, available int64) bool {
	for _, cache := range []metricTotal{g.read, g.write} {
		if cache.turns == covered {
			if cache.tokens > available {
				return false
			}
			available -= cache.tokens
		}
	}
	return true
}

func validCoverage(a report.Aggregate) bool {
	var exclusive, inclusive coverageGroup
	var inclusiveTotal *report.NativeTotal
	var inclusiveSpec usage.ProtocolSpec
	for protocol, n := range a.ByProtocol {
		spec, ok := usage.LookupProtocol(protocol)
		if !ok {
			return false
		}
		switch spec.InputBasis() {
		case usage.InputExclusive:
			if !exclusive.add(n, spec.ComparableMetrics()) {
				return false
			}
		case usage.InputInclusive:
			if !inclusive.add(n, spec.ComparableMetrics()) {
				return false
			}
			inclusiveTotal, inclusiveSpec = n, spec
		default:
			return false
		}
	}
	if !combines(a.Usage.Output, exclusive.output, inclusive.output) ||
		!combines(a.Usage.CacheRead, exclusive.read, inclusive.read) ||
		!combines(a.Usage.CacheWrite, exclusive.write, inclusive.write) {
		return false
	}

	// Every inclusive Turn covers complete input, every exclusive Turn
	// covers uncached input. Pricing may not need the inclusive cache split.
	completeExcTurns := a.Usage.Input.CoveredTurns - inclusive.input.turns
	uncachedIncTurns := a.Usage.UncachedInput.CoveredTurns - exclusive.input.turns
	if completeExcTurns < exclusive.minBoth || completeExcTurns > exclusive.maxBoth ||
		uncachedIncTurns < 0 || uncachedIncTurns > inclusive.maxBoth ||
		a.Cost.PricedTurns > completeExcTurns+inclusive.input.turns {
		return false
	}
	completeExcTokens := knownSum(a.Usage.Input) - inclusive.input.tokens
	uncachedIncTokens := knownSum(a.Usage.UncachedInput) - exclusive.input.tokens
	if completeExcTokens < 0 || completeExcTurns == 0 && completeExcTokens != 0 ||
		uncachedIncTokens < 0 || uncachedIncTokens > inclusive.input.tokens || uncachedIncTurns == 0 && uncachedIncTokens != 0 {
		return false
	}
	if !exclusive.fitsCache(completeExcTurns, completeExcTokens) ||
		!inclusive.fitsCache(uncachedIncTurns, inclusive.input.tokens-uncachedIncTokens) {
		return false
	}
	if !withinSum(completeExcTokens, completeExcTurns == exclusive.input.turns, exclusive.input.tokens, exclusive.read.tokens, exclusive.write.tokens) {
		return false
	}
	if uncachedIncTurns == inclusive.input.turns {
		return withinSum(inclusive.input.tokens, true, uncachedIncTokens, inclusive.read.tokens, inclusive.write.tokens)
	}
	// Only a single inclusive Turn reveals whether its cache subtraction
	// was possible. Never infer per-Turn consistency from aggregate counts.
	if inclusive.input.turns == 1 {
		values := make([]*int64, inclusiveSpec.CountLen())
		for i, c := range inclusiveSpec.Counts() {
			values[i] = inclusiveTotal.Usage[c.Name].Sum
		}
		native, err := inclusiveSpec.Decode(values)
		if err != nil {
			return false
		}
		accounting := native.Account()
		return accounting.OrdinaryInput == nil && (!accounting.InconsistentUsage || a.Cost.PricedTurns <= completeExcTurns)
	}
	return true
}

func knownSum(c report.Count) int64 {
	if c.Sum == nil {
		return 0
	}
	return *c.Sum
}

func combines(total report.Count, exc, inc metricTotal) bool {
	return total.CoveredTurns == exc.turns+inc.turns && withinSum(knownSum(total), true, exc.tokens, inc.tokens)
}

// Compare against the sum of nonnegative parts without ever forming it.
// Partial coverage needs only an upper bound, full coverage needs equality.
func withinSum(total int64, exact bool, parts ...int64) bool {
	for _, part := range parts {
		if part > total {
			return !exact
		}
		total -= part
	}
	return total == 0
}
