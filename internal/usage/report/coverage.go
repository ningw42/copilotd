package report

import "github.com/ningw42/copilotd/internal/usage"

// ValidCoverage checks relationships that survive aggregation. It cannot
// infer which Turns reported both cache counts from partial native sums.
// The caller has already checked nonnegative counts and their denominators.
func (a Aggregate) ValidCoverage() bool {
	messages := a.native(usage.ProtocolMessages)
	responses := a.native(usage.ProtocolResponses)
	messagesRead, messagesWrite := messages.Usage["cache_read_input_tokens"], messages.Usage["cache_creation_input_tokens"]
	responsesRead, responsesWrite := responses.Usage["cached_tokens"], responses.Usage["cache_write_tokens"]
	if !a.Usage.CacheRead.combines(messagesRead, responsesRead) ||
		!a.Usage.CacheWrite.combines(messagesWrite, responsesWrite) ||
		!a.Usage.Output.combines(messages.Usage["output_tokens"], responses.Usage["output_tokens"]) {
		return false
	}

	// Messages always contribute uncached input. Responses always contribute
	// complete input. Only Turns contributing both can ever be priced.
	complete := a.Usage.Input.CoveredTurns - responses.Turns
	uncached := a.Usage.UncachedInput.CoveredTurns - messages.Turns
	if complete < max(0, messagesRead.CoveredTurns+messagesWrite.CoveredTurns-messages.Turns) || complete > min(messagesRead.CoveredTurns, messagesWrite.CoveredTurns) ||
		uncached < 0 || uncached > min(responsesRead.CoveredTurns, responsesWrite.CoveredTurns) || a.Cost.PricedTurns > complete+uncached {
		return false
	}
	messagesInput := messages.Usage["input_tokens"].knownSum()
	responsesInput := responses.Usage["input_tokens"].knownSum()
	extraInput := a.Usage.Input.knownSum() - responsesInput
	extraUncached := a.Usage.UncachedInput.knownSum() - messagesInput
	if extraInput < 0 || extraUncached < 0 || complete == 0 && extraInput != 0 || uncached == 0 && extraUncached != 0 {
		return false
	}
	if complete == messages.Turns && !matchesSum(extraInput, messagesInput, messagesRead.knownSum(), messagesWrite.knownSum()) {
		return false
	}
	if uncached == responses.Turns && !matchesSum(responsesInput, extraUncached, responsesRead.knownSum(), responsesWrite.knownSum()) {
		return false
	}
	// For a single Response only, the individual cache counts are known.
	// Subtraction cannot be inferred for a mix of inconsistent and valid Turns.
	if responses.Turns == 1 && uncached == 0 {
		accounting := usage.Account(usage.ResponsesUsage{InputTokens: responsesInput, CachedTokens: responsesRead.Sum, CacheWriteTokens: responsesWrite.Sum}, usage.Evidence{})
		if accounting.OrdinaryInput != nil {
			return false
		}
	}
	return true
}

func (a Aggregate) native(p usage.Protocol) NativeTotal {
	if n := a.ByProtocol[p]; n != nil {
		return *n
	}
	return NativeTotal{}
}

// knownSum contributes only covered Turns to a comparison. The caller
// checks coverage separately to distinguish an absent count from zero.
func (c Count) knownSum() int64 {
	if c.Sum == nil {
		return 0
	}
	return *c.Sum
}

func (c Count) combines(a, b Count) bool {
	return c.CoveredTurns == a.CoveredTurns+b.CoveredTurns && matchesSum(c.knownSum(), a.knownSum(), b.knownSum())
}

func matchesSum(total int64, parts ...int64) bool {
	for _, part := range parts {
		if part > total {
			return false
		}
		total -= part
	}
	return total == 0
}
