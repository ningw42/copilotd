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
	rates := schedule.base
	if a.CompleteInput != nil {
		rates = schedule.rates(*a.CompleteInput)
	}
	if !rates.covers(a) && (a.CompleteInput != nil || !schedule.anyTierCovers(a)) {
		return Contribution{Reason: ExclusionMissingRate}, nil
	}
	if a.MissingUsage {
		return Contribution{Reason: ExclusionMissingUsage}, nil
	}
	if a.InconsistentUsage || a.CompleteInput == nil {
		return Contribution{Reason: ExclusionInconsistentUsage}, nil
	}
	return sumPricedLines([]pricedLine{
		{tokens: a.OrdinaryInput, rate: rates.Input},
		{tokens: &a.Output, rate: rates.Output},
		{tokens: a.CacheRead, rate: rates.CacheRead},
		{tokens: a.CacheWrite, rate: rates.CacheWrite},
	})
}

func (r Rates) covers(a usage.Accounting) bool {
	return r.Input != nil && r.Output != nil &&
		(a.CacheRead == nil || *a.CacheRead <= 0 || r.CacheRead != nil) &&
		(a.CacheWrite == nil || *a.CacheWrite <= 0 || r.CacheWrite != nil)
}

// Without complete input, missing rates take precedence only if every
// possible vector is insufficient. Never combine rates across bands.
func (s rateSchedule) anyTierCovers(a usage.Accounting) bool {
	for _, tier := range s.tiers {
		if tier.rates.covers(a) {
			return true
		}
	}
	return false
}

type pricedLine struct {
	tokens *int64
	rate   *Rate
}

func sumPricedLines(lines []pricedLine) (Contribution, error) {
	var total Amount
	for _, line := range lines {
		if line.tokens == nil || *line.tokens < 0 {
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
