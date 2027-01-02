package pricing

import "github.com/ningw42/copilotd/internal/usage"

// ExclusionReason explains why a Turn could not be valued. An empty reason
// means the Turn is fully priceable, including a zero amount.
type ExclusionReason string

const (
	ExclusionUnknownModel   ExclusionReason = "unknown_model"
	ExclusionAmbiguousModel ExclusionReason = "ambiguous_model"
	// ExclusionMissingRate means one rate required by known chargeable counts
	// was absent from the selected vector.
	ExclusionMissingRate ExclusionReason = "missing_rate"
	// ExclusionMissingUsage means a native count required by the formula was
	// not reported.
	ExclusionMissingUsage ExclusionReason = "missing_usage"
	// ExclusionInconsistentUsage means reported chargeable counts violate the
	// native formula's nonnegative or inclusive-subset relationships.
	ExclusionInconsistentUsage ExclusionReason = "inconsistent_usage"
)

// Contribution is the exact valuation outcome for one native Turn. Amount is
// meaningful when Reason is empty; otherwise the whole Turn is excluded.
type Contribution struct {
	Amount Amount
	Reason ExclusionReason
}

// Value selects one schedule and context band for this Turn. Only OpenAI
// tariffs can carry a Fast schedule (enforced during snapshot projection).
func (t Tariff) Value(a usage.Accounting, evidence usage.Evidence) (Contribution, error) {
	schedule := t.normal
	if t.fast != nil && useFastRates(evidence.ServiceTier) {
		schedule = *t.fast
	}
	if a.CompleteInput == nil {
		return Contribution{Reason: schedule.withoutContext(a)}, nil
	}
	rates := schedule.rates(*a.CompleteInput)
	if reason := rates.exclusion(a); reason != "" {
		return Contribution{Reason: reason}, nil
	}
	ordinary, ok := a.InputLessKnownCache()
	if !ok {
		return Contribution{Reason: ExclusionInconsistentUsage}, nil
	}
	return sumPricedLines([]pricedLine{
		{tokens: &ordinary, rate: rates.Input},
		{tokens: &a.Output, rate: rates.Output},
		{tokens: a.CacheRead, rate: rates.CacheRead},
		{tokens: a.CacheWrite, rate: rates.CacheWrite},
	})
}

func (r Rates) missingUsage(a usage.Accounting) bool {
	switch a.InputBasis {
	case usage.InputExclusive:
		return a.CacheRead == nil || a.CacheWrite == nil
	case usage.InputInclusive:
		return a.CacheRead == nil && r.CacheRead != nil || a.CacheWrite == nil && r.CacheWrite != nil
	}
	return false // An unknown basis is inconsistent, not missing.
}

func (r Rates) covers(a usage.Accounting) bool {
	return r.Input != nil && r.Output != nil &&
		(a.CacheRead == nil || *a.CacheRead <= 0 || r.CacheRead != nil) &&
		(a.CacheWrite == nil || *a.CacheWrite <= 0 || r.CacheWrite != nil)
}

func (r Rates) exclusion(a usage.Accounting) ExclusionReason {
	if !r.covers(a) {
		return ExclusionMissingRate
	}
	if r.missingUsage(a) {
		return ExclusionMissingUsage
	}
	return ""
}

// With no context we cannot price the Turn. Report a missing rate only
// if no band covers the known counts, and missing usage only if every
// covering band needs more counts. Never combine rates across bands.
func (s rateSchedule) withoutContext(a usage.Accounting) ExclusionReason {
	reason := s.base.exclusion(a)
	for _, tier := range s.tiers {
		if reason == "" {
			break
		}
		if candidate := tier.rates.exclusion(a); candidate != ExclusionMissingRate {
			reason = candidate
		}
	}
	if reason == "" {
		return ExclusionInconsistentUsage
	}
	return reason
}

type pricedLine struct {
	tokens *int64
	rate   *Rate
}

func sumPricedLines(lines []pricedLine) (Contribution, error) {
	var total Amount
	for _, line := range lines {
		if line.tokens == nil {
			continue
		}
		if *line.tokens < 0 {
			return Contribution{Reason: ExclusionInconsistentUsage}, nil
		}
		if *line.tokens == 0 {
			continue
		}
		part, err := line.rate.ForTokens(*line.tokens)
		if err != nil {
			return Contribution{}, err
		}
		total, err = total.Add(part)
		if err != nil {
			return Contribution{}, err
		}
	}
	return Contribution{Amount: total}, nil
}
