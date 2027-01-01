package pricing_test

import (
	"math"
	"testing"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/pricing"
)

func TestTariffValuesMessagesWithCheckedAdditiveInputContext(t *testing.T) {
	t.Parallel()

	tariff := tariffFromCost(t, `{
		"input":1,"output":1,"cache_read":1,"cache_write":1,
		"tiers":[{"input":2,"output":2,"cache_read":2,"cache_write":2,"tier":{"type":"context","size":100}}]
	}`)
	creation := int64(40)
	atBoundary, aboveBoundary := int64(59), int64(60)
	tests := []struct {
		name       string
		cacheRead  *int64
		wantAmount string
	}{
		{name: "cache-heavy input equal to threshold uses base", cacheRead: &atBoundary, wantAmount: "0.0001"},
		{name: "cache-heavy input above threshold uses tier", cacheRead: &aboveBoundary, wantAmount: "0.000202"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			contribution := valueNative(t, tariff, usage.MessagesUsage{
				InputTokens:              1,
				CacheCreationInputTokens: &creation,
				CacheReadInputTokens:     tc.cacheRead,
			}, nil)
			assertContribution(t, contribution, tc.wantAmount, "")
		})
	}

	t.Run("missing additive evidence is unpriceable", func(t *testing.T) {
		contribution := valueNative(t, tariff, usage.MessagesUsage{
			InputTokens:              1,
			CacheCreationInputTokens: &creation,
		}, nil)
		assertContribution(t, contribution, "", pricing.ExclusionMissingUsage)
	})

	t.Run("additive context overflow is unpriceable", func(t *testing.T) {
		maximum := int64(math.MaxInt64)
		contribution := valueNative(t, tariff, usage.MessagesUsage{
			InputTokens:              maximum,
			CacheCreationInputTokens: &maximum,
			CacheReadInputTokens:     &maximum,
		}, nil)
		assertContribution(t, contribution, "", pricing.ExclusionInconsistentUsage)
	})
}

func TestTariffPreservesMissingRatePrecedenceWithoutKnownContext(t *testing.T) {
	t.Parallel()

	allMissingInput := tariffFromCost(t, `{
		"output":1,"cache_read":1,"cache_write":1,
		"tiers":[{"output":2,"cache_read":2,"cache_write":2,"tier":{"type":"context","size":100}}]
	}`)
	disjointRequiredRates := tariffFromCost(t, `{
		"input":1,
		"tiers":[{"output":2,"tier":{"type":"context","size":100}}]
	}`)
	tierOnly := tariffFromCost(t, `{
		"input":1,
		"tiers":[{"input":2,"output":2,"tier":{"type":"context","size":100}}]
	}`)
	oneUsableVector := tariffFromCost(t, `{
		"input":1,"output":1,"cache_read":1,"cache_write":1,
		"tiers":[{"output":2,"cache_read":2,"cache_write":2,"tier":{"type":"context","size":100}}]
	}`)
	zero, maximum := int64(0), int64(math.MaxInt64)
	missingContext := usage.MessagesUsage{
		InputTokens: 1, OutputTokens: 1, CacheCreationInputTokens: &zero,
	}
	overflowingContext := usage.MessagesUsage{
		InputTokens: maximum, CacheCreationInputTokens: &maximum, CacheReadInputTokens: &maximum,
	}
	tests := []struct {
		name       string
		tariff     pricing.Tariff
		native     usage.MessagesUsage
		wantReason pricing.ExclusionReason
	}{
		{name: "missing context with input rate absent from every vector", tariff: allMissingInput, native: missingContext, wantReason: pricing.ExclusionMissingRate},
		{name: "overflowing context with input rate absent from every vector", tariff: allMissingInput, native: overflowingContext, wantReason: pricing.ExclusionMissingRate},
		{name: "required input rate remains required for zero tokens", tariff: allMissingInput, native: usage.MessagesUsage{CacheCreationInputTokens: &zero}, wantReason: pricing.ExclusionMissingRate},
		{name: "rate presence is not merged across vectors", tariff: disjointRequiredRates, native: missingContext, wantReason: pricing.ExclusionMissingRate},
		{name: "only the higher tier has all rates", tariff: tierOnly, native: missingContext, wantReason: pricing.ExclusionMissingUsage},
		{name: "missing context wins when one vector has every required rate", tariff: oneUsableVector, native: missingContext, wantReason: pricing.ExclusionMissingUsage},
		{name: "overflowing context wins when one vector has every required rate", tariff: oneUsableVector, native: overflowingContext, wantReason: pricing.ExclusionInconsistentUsage},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			contribution := valueNative(t, tc.tariff, tc.native, nil)
			assertContribution(t, contribution, "", tc.wantReason)
		})
	}
}

func TestTariffValuesMessagesCacheCreationAggregate(t *testing.T) {
	full := tariffFromCost(t, `{"input":1,"output":2,"cache_read":0.1,"cache_write":1.25}`)
	noWriteRate := tariffFromCost(t, `{"input":1,"output":2,"cache_read":0.1}`)
	for _, tc := range []struct {
		name     string
		creation *int64
		tariff   pricing.Tariff
		amount   string
		reason   pricing.ExclusionReason
	}{
		{"charged once", new(int64(2000)), full, "0.00313", ""},
		{"zero needs no rate", new(int64(0)), noWriteRate, "0.00063", ""},
		{"missing count", nil, full, "", pricing.ExclusionMissingUsage},
		{"positive needs rate", new(int64(2000)), noWriteRate, "", pricing.ExclusionMissingRate},
		{"negative count", new(int64(-1)), full, "", pricing.ExclusionInconsistentUsage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			native := usage.MessagesUsage{
				InputTokens: 12, OutputTokens: 9, CacheReadInputTokens: new(int64(6000)), CacheCreationInputTokens: tc.creation,
			}
			assertContribution(t, valueNative(t, tc.tariff, native, nil), tc.amount, tc.reason)
		})
	}
}
