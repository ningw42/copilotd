package reporthttp

import (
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

func validCoverage(a report.Aggregate) bool {
	messages := nativeTotal(a, usage.ProtocolMessages)
	responses := nativeTotal(a, usage.ProtocolResponses)
	messagesRead, messagesWrite := messages.Usage["cache_read_input_tokens"], messages.Usage["cache_creation_input_tokens"]
	responsesRead, responsesWrite := responses.Usage["cached_tokens"], responses.Usage["cache_write_tokens"]
	if !combines(a.Usage.CacheRead, messagesRead, responsesRead) ||
		!combines(a.Usage.CacheWrite, messagesWrite, responsesWrite) ||
		!combines(a.Usage.Output, messages.Usage["output_tokens"], responses.Usage["output_tokens"]) {
		return false
	}

	// Responses always covers complete input, Messages always covers uncached
	// input, and only Turns covering both can be priced. The intersection of
	// the two Messages cache counts has a lower bound even for partial data.
	completeMessageTurns := a.Usage.Input.CoveredTurns - responses.Turns
	uncachedResponseTurns := a.Usage.UncachedInput.CoveredTurns - messages.Turns
	minComplete := max(0, messagesRead.CoveredTurns-(messages.Turns-messagesWrite.CoveredTurns))
	if completeMessageTurns < minComplete || completeMessageTurns > min(messagesRead.CoveredTurns, messagesWrite.CoveredTurns) ||
		uncachedResponseTurns < 0 || uncachedResponseTurns > min(responsesRead.CoveredTurns, responsesWrite.CoveredTurns) ||
		a.Cost.PricedTurns > completeMessageTurns+uncachedResponseTurns {
		return false
	}

	messagesInput := knownSum(messages.Usage["input_tokens"])
	responsesInput := knownSum(responses.Usage["input_tokens"])
	completeMessageTokens := knownSum(a.Usage.Input) - responsesInput
	uncachedResponseTokens := knownSum(a.Usage.UncachedInput) - messagesInput
	if completeMessageTokens < 0 || completeMessageTurns == 0 && completeMessageTokens != 0 ||
		uncachedResponseTokens < 0 || uncachedResponseTokens > responsesInput || uncachedResponseTurns == 0 && uncachedResponseTokens != 0 {
		return false
	}
	if !withinSum(completeMessageTokens, completeMessageTurns == messages.Turns, messagesInput, knownSum(messagesRead), knownSum(messagesWrite)) {
		return false
	}
	if uncachedResponseTurns == responses.Turns {
		return withinSum(responsesInput, true, uncachedResponseTokens, knownSum(responsesRead), knownSum(responsesWrite))
	}
	// Only a single Response reveals whether its individual subtraction is
	// valid. Aggregate cache counts cannot distinguish mixed valid/invalid Turns.
	if responses.Turns == 1 {
		accounting := usage.Account(usage.ResponsesUsage{InputTokens: responsesInput, CachedTokens: responsesRead.Sum, CacheWriteTokens: responsesWrite.Sum}, usage.Evidence{})
		return accounting.OrdinaryInput == nil
	}
	return true
}

func nativeTotal(a report.Aggregate, p usage.Protocol) report.NativeTotal {
	if n := a.ByProtocol[p]; n != nil {
		return *n
	}
	return report.NativeTotal{}
}

func knownSum(c report.Count) int64 {
	if c.Sum == nil {
		return 0
	}
	return *c.Sum
}

func combines(total, a, b report.Count) bool {
	return total.CoveredTurns == a.CoveredTurns+b.CoveredTurns && withinSum(knownSum(total), true, knownSum(a), knownSum(b))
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
