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
			contribution, err := valueNative(tariff, usage.MessagesUsage{
				InputTokens:              1,
				CacheCreationInputTokens: &creation,
				CacheReadInputTokens:     tc.cacheRead,
			}, nil)
			if err != nil {
				t.Fatalf("Tariff.Value() error = %v", err)
			}
			assertContribution(t, contribution, tc.wantAmount, "")
		})
	}

	t.Run("missing additive evidence is unpriceable", func(t *testing.T) {
		contribution, err := valueNative(tariff, usage.MessagesUsage{
			InputTokens:              1,
			CacheCreationInputTokens: &creation,
		}, nil)
		if err != nil {
			t.Fatalf("Tariff.Value() error = %v", err)
		}
		assertContribution(t, contribution, "", pricing.ExclusionMissingUsage)
	})

	t.Run("additive context overflow is unpriceable", func(t *testing.T) {
		maximum := int64(math.MaxInt64)
		contribution, err := valueNative(tariff, usage.MessagesUsage{
			InputTokens:              maximum,
			CacheCreationInputTokens: &maximum,
			CacheReadInputTokens:     &maximum,
		}, nil)
		if err != nil {
			t.Fatalf("Tariff.Value() error = %v", err)
		}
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
			contribution, err := valueNative(tc.tariff, tc.native, nil)
			if err != nil {
				t.Fatalf("Tariff.Value() error = %v", err)
			}
			assertContribution(t, contribution, "", tc.wantReason)
		})
	}
}

func TestMessagesTTLSubdivisionsDoNotAffectAmountOrEligibility(t *testing.T) {
	t.Parallel()

	cacheRead, cacheCreation := int64(6000), int64(2000)
	zero, negativeCreation := int64(0), int64(-1)
	thinking := int64(4)
	fiveMinutes, oneHour := int64(750), int64(1250)
	tooManyFiveMinutes, tooManyOneHour := int64(3000), int64(4000)
	unsupportedFiveMinutes, unsupportedOneHour := int64(-1), int64(-1)

	type ttlVariation struct {
		name       string
		fiveMinute *int64
		oneHour    *int64
	}
	absentTTL := ttlVariation{name: "absent TTL details"}
	matchingTTL := ttlVariation{name: "plausible TTL total", fiveMinute: &fiveMinutes, oneHour: &oneHour}
	partialTTL := ttlVariation{name: "one TTL detail absent", fiveMinute: &fiveMinutes}
	inconsistentTTL := ttlVariation{name: "TTL total inconsistent with aggregate", fiveMinute: &tooManyFiveMinutes, oneHour: &tooManyOneHour}
	unsupportedTTL := ttlVariation{name: "unsupported negative TTL details", fiveMinute: &unsupportedFiveMinutes, oneHour: &unsupportedOneHour}

	positiveUsage := usage.MessagesUsage{
		InputTokens:              12,
		OutputTokens:             9,
		CacheReadInputTokens:     &cacheRead,
		CacheCreationInputTokens: &cacheCreation,
		ThinkingTokens:           &thinking,
	}
	positiveTariff := tariffFromCost(t, `{"input":1,"output":2,"cache_read":0.1,"cache_write":1.25}`)

	tests := []struct {
		name       string
		native     usage.MessagesUsage
		tariff     pricing.Tariff
		variations []ttlVariation
		wantAmount string
		wantReason pricing.ExclusionReason
	}{
		{
			name:       "positive aggregate is valued only once",
			native:     positiveUsage,
			tariff:     positiveTariff,
			variations: []ttlVariation{absentTTL, matchingTTL, partialTTL, inconsistentTTL, unsupportedTTL},
			wantAmount: "0.00313",
		},
		{
			name: "known-zero aggregates need no optional rates",
			native: usage.MessagesUsage{
				InputTokens:              3,
				OutputTokens:             4,
				CacheReadInputTokens:     &zero,
				CacheCreationInputTokens: &zero,
				ThinkingTokens:           &thinking,
			},
			tariff:     tariffFromCost(t, `{"input":2,"output":5}`),
			variations: []ttlVariation{absentTTL, matchingTTL, inconsistentTTL},
			wantAmount: "0.000026",
		},
		{
			name: "TTL total cannot reconstruct missing aggregate",
			native: usage.MessagesUsage{
				InputTokens:          12,
				OutputTokens:         9,
				CacheReadInputTokens: &cacheRead,
				ThinkingTokens:       &thinking,
			},
			tariff:     positiveTariff,
			variations: []ttlVariation{absentTTL, matchingTTL},
			wantAmount: "0",
			wantReason: pricing.ExclusionMissingUsage,
		},
		{
			name:       "positive aggregate still needs cache-write rate",
			native:     positiveUsage,
			tariff:     tariffFromCost(t, `{"input":1,"output":2,"cache_read":0.1}`),
			variations: []ttlVariation{absentTTL, matchingTTL},
			wantAmount: "0",
			wantReason: pricing.ExclusionMissingRate,
		},
		{
			name: "TTL details cannot repair inconsistent aggregate",
			native: usage.MessagesUsage{
				InputTokens:              12,
				OutputTokens:             9,
				CacheReadInputTokens:     &cacheRead,
				CacheCreationInputTokens: &negativeCreation,
				ThinkingTokens:           &thinking,
			},
			tariff:     positiveTariff,
			variations: []ttlVariation{absentTTL, matchingTTL},
			wantAmount: "0",
			wantReason: pricing.ExclusionInconsistentUsage,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, variation := range tc.variations {
				t.Run(variation.name, func(t *testing.T) {
					native := tc.native
					native.Ephemeral5mInputTokens = variation.fiveMinute
					native.Ephemeral1hInputTokens = variation.oneHour
					contribution, err := valueNative(tc.tariff, native, nil)
					if err != nil {
						t.Fatalf("Tariff.Value() error = %v", err)
					}
					assertContribution(t, contribution, tc.wantAmount, tc.wantReason)
				})
			}
		})
	}
}
