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

type inputTotals struct{ input, read, write metricTotal }

func (t *inputTotals) add(input, read, write report.Count) bool {
	return t.input.add(input) && t.read.add(read) && t.write.add(write)
}

type coverageGroup struct {
	all, eligible    inputTotals
	output           metricTotal
	minBoth, maxBoth int64
}

func (g *coverageGroup) add(n *report.NativeTotal, names usage.ComparableMetrics) bool {
	read, write := n.Usage[names.CacheRead], n.Usage[names.CacheWrite]
	// Cache counts can overlap only within the same Protocol. Bound the
	// intersection before combining Protocols, not after.
	overlap := min(read.CoveredTurns, write.CoveredTurns)
	g.minBoth += max(0, read.CoveredTurns-(n.Turns-write.CoveredTurns))
	g.maxBoth += overlap
	input := n.Usage[names.Input]
	// A Protocol without possible overlap still contributes native counts,
	// but none of its tokens can participate in a derived input sum.
	return g.output.add(n.Usage[names.Output]) && g.all.add(input, read, write) &&
		(overlap == 0 || g.eligible.add(input, read, write))
}

// Each derived count requires both cache counts. If one category has no
// additional coverage, its entire sum must fit inside the covered input.
func (g inputTotals) fitsCache(covered, available int64) bool {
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

func validCoverage(a report.Aggregate, lookup func(usage.Protocol) (usage.ProtocolSpec, bool)) bool {
	var exclusive, inclusive coverageGroup
	var inclusiveTotal *report.NativeTotal
	var inclusiveSpec usage.ProtocolSpec
	for protocol, n := range a.ByProtocol {
		spec, ok := lookup(protocol)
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
		!combines(a.Usage.CacheRead, exclusive.all.read, inclusive.all.read) ||
		!combines(a.Usage.CacheWrite, exclusive.all.write, inclusive.all.write) {
		return false
	}

	// Every inclusive Turn covers complete input, every exclusive Turn
	// covers uncached input. Pricing may not need the inclusive cache split.
	completeExcTurns := a.Usage.Input.CoveredTurns - inclusive.all.input.turns
	uncachedIncTurns := a.Usage.UncachedInput.CoveredTurns - exclusive.all.input.turns
	// When both caches were reported but subtraction failed, the Turn
	// is inconsistent, unlike a potentially priceable omitted count.
	inconsistent := max(0, inclusive.minBoth-uncachedIncTurns)
	if completeExcTurns < exclusive.minBoth || completeExcTurns > exclusive.maxBoth ||
		uncachedIncTurns < 0 || uncachedIncTurns > inclusive.maxBoth ||
		a.Cost.PricedTurns > completeExcTurns+inclusive.all.input.turns-inconsistent {
		return false
	}
	completeExcTokens := knownSum(a.Usage.Input) - inclusive.all.input.tokens
	uncachedIncTokens := knownSum(a.Usage.UncachedInput) - exclusive.all.input.tokens
	exc, inc := exclusive.eligible, inclusive.eligible
	if completeExcTokens < 0 || completeExcTurns == 0 && completeExcTokens != 0 ||
		uncachedIncTokens < 0 || uncachedIncTokens > inc.input.tokens || uncachedIncTurns == 0 && uncachedIncTokens != 0 {
		return false
	}
	if !exc.fitsCache(completeExcTurns, completeExcTokens) ||
		!inc.fitsCache(uncachedIncTurns, inc.input.tokens-uncachedIncTokens) {
		return false
	}
	if !withinSum(completeExcTokens, completeExcTurns == exc.input.turns, exc.input.tokens, exc.read.tokens, exc.write.tokens) {
		return false
	}
	if uncachedIncTurns == inc.input.turns && !withinSum(inc.input.tokens, true, uncachedIncTokens, inc.read.tokens, inc.write.tokens) {
		return false
	}
	// Only a single inclusive Turn reveals whether its cache subtraction
	// was possible. Never infer per-Turn consistency from aggregate counts.
	if inclusive.all.input.turns == 1 && uncachedIncTurns == 0 {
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
