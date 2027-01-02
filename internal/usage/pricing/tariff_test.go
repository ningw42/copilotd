package pricing_test

import (
	"math"
	"testing"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/pricing"
)

func tariffFromCost(t *testing.T, cost string) pricing.Tariff {
	t.Helper()
	return tariffFromModel(t, `{"id":"model","cost":`+cost+`}`)
}

func tariffFromModel(t *testing.T, model string) pricing.Tariff {
	t.Helper()
	snapshot, err := pricing.ParseSnapshot(t.Context(), snapshotModelFixture(model))
	if err != nil {
		t.Fatalf("ParseSnapshot() error = %v", err)
	}
	tariff, ok := snapshot.Tariff(pricing.Identity{Provider: "openai", Model: "model"})
	if !ok {
		t.Fatal("fixture model has no tariff")
	}
	return tariff
}

func assertContribution(t *testing.T, contribution pricing.Contribution, wantAmount string, wantReason pricing.ExclusionReason) {
	t.Helper()
	if wantReason != "" {
		wantAmount = "0"
	}
	if contribution.Reason != wantReason || contribution.Amount.String() != wantAmount {
		t.Fatalf("contribution = {amount:%q reason:%q}, want {%q %q}", contribution.Amount.String(), contribution.Reason, wantAmount, wantReason)
	}
}

func valueNative(t *testing.T, tariff pricing.Tariff, native usage.Usage, tier *string) pricing.Contribution {
	t.Helper()
	evidence := usage.Evidence{ServiceTier: tier}
	contribution, err := tariff.Value(usage.Account(native, evidence), evidence)
	if err != nil {
		t.Fatalf("Tariff.Value() error = %v", err)
	}
	return contribution
}

func TestTariffValuesResponsesWithCompleteInputContext(t *testing.T) {
	t.Parallel()

	tariff := tariffFromCost(t, `{
		"input":1,"output":2,
		"tiers":[{"input":3,"output":5,"tier":{"type":"context","size":200}}]
	}`)
	zero, ignored := int64(0), int64(1_000_000)
	tests := []struct {
		name       string
		input      int64
		wantAmount string
	}{
		{name: "equal threshold uses base", input: 200, wantAmount: "0.0002"},
		{name: "above threshold uses tier", input: 201, wantAmount: "0.000603"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			contribution := valueNative(t, tariff, usage.ResponsesUsage{
				InputTokens:      tc.input,
				CachedTokens:     &zero,
				CacheWriteTokens: &zero,
				ReasoningTokens:  &ignored,
				TotalTokens:      &ignored,
			}, nil)
			assertContribution(t, contribution, tc.wantAmount, "")
		})
	}
}

func TestTariffUsesOnlyChargeableCounts(t *testing.T) {
	tariff := tariffFromCost(t, `{"input":2,"output":8,"cache_read":0.5,"cache_write":3}`)
	for _, detail := range []*int64{nil, new(int64(4)), new(int64(1_000_000)), new(int64(-1))} {
		for _, native := range []usage.Usage{
			usage.MessagesUsage{InputTokens: 60, OutputTokens: 20, CacheReadInputTokens: new(int64(30)), CacheCreationInputTokens: new(int64(10)), ThinkingTokens: detail},
			usage.ResponsesUsage{InputTokens: 100, OutputTokens: 20, CachedTokens: new(int64(30)), CacheWriteTokens: new(int64(10)), ReasoningTokens: detail, TotalTokens: detail},
		} {
			got := valueNative(t, tariff, native, nil)
			assertContribution(t, got, "0.000325", "")
		}
	}
}

func TestTariffRequiresOneCompleteRateVectorAndConsistentUsage(t *testing.T) {
	zero, one, negative := new(int64(0)), new(int64(1)), new(int64(-1))
	const base = `{"input":2,"output":5}`
	const full = `{"input":2,"output":5,"cache_read":1,"cache_write":1}`
	for _, tc := range []struct {
		name, cost    string
		input, output int64
		read, write   *int64
		amount        string
		reason        pricing.ExclusionReason
	}{
		{"zero caches need no optional rates", base, 3, 4, zero, zero, "0.000026", ""},
		{"free is priced", `{"input":0,"output":0,"cache_read":0,"cache_write":0}`, 10, 4, one, one, "0", ""},
		{"zero input still needs rate", `{"output":1}`, 0, 0, zero, zero, "", pricing.ExclusionMissingRate},
		{"zero output still needs rate", `{"input":1}`, 0, 0, zero, zero, "", pricing.ExclusionMissingRate},
		{"positive cache read needs rate", base, 1, 0, one, zero, "", pricing.ExclusionMissingRate},
		{"positive cache write needs rate", base, 1, 0, zero, one, "", pricing.ExclusionMissingRate},
		{"missing read", full, 0, 0, nil, zero, "", pricing.ExclusionMissingUsage},
		{"missing write", full, 0, 0, zero, nil, "", pricing.ExclusionMissingUsage},
		{"negative input", full, -1, 0, zero, zero, "", pricing.ExclusionInconsistentUsage},
		{"negative output", full, 0, -1, zero, zero, "", pricing.ExclusionInconsistentUsage},
		{"negative cache read", base, 0, 0, negative, zero, "", pricing.ExclusionInconsistentUsage},
		{"negative cache write", base, 0, 0, zero, negative, "", pricing.ExclusionInconsistentUsage},
		{"required rate before usage", `{}`, -1, -1, nil, nil, "", pricing.ExclusionMissingRate},
		{"read rate before usage", base, -1, 0, one, nil, "", pricing.ExclusionMissingRate},
		{"write rate before usage", base, 0, -1, nil, one, "", pricing.ExclusionMissingRate},
		{"missing before inconsistent", full, -1, -1, nil, zero, "", pricing.ExclusionMissingUsage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tariff := tariffFromCost(t, tc.cost)
			for _, native := range []usage.Usage{
				usage.MessagesUsage{InputTokens: tc.input, OutputTokens: tc.output, CacheReadInputTokens: tc.read, CacheCreationInputTokens: tc.write},
				usage.ResponsesUsage{InputTokens: tc.input, OutputTokens: tc.output, CachedTokens: tc.read, CacheWriteTokens: tc.write},
			} {
				t.Run(string(native.Protocol()), func(t *testing.T) {
					got := valueNative(t, tariff, native, nil)
					assertContribution(t, got, tc.amount, tc.reason)
				})
			}
		})
	}
}

func TestTariffUsesSelectedBandForOmittedCacheCounts(t *testing.T) {
	tariff := tariffFromCost(t, `{"input":2,"output":8,"cache_write":0,
		"tiers":[{"input":3,"output":10,"cache_read":1,"tier":{"type":"context","size":100}}]}`)
	// Zero is a published price. Missing writes cannot be ignored below the threshold.
	native := usage.ResponsesUsage{InputTokens: 100, CachedTokens: new(int64(0))}
	assertContribution(t, valueNative(t, tariff, native, nil), "", pricing.ExclusionMissingUsage)
	native.InputTokens, native.CachedTokens = 101, new(int64(11))
	assertContribution(t, valueNative(t, tariff, native, nil), "0.000281", "")
	// Conversely the base rate does not distinguish reads from ordinary input.
	native = usage.ResponsesUsage{InputTokens: 100, CacheWriteTokens: new(int64(5))}
	assertContribution(t, valueNative(t, tariff, native, nil), "0.00019", "")
	flat := tariffFromCost(t, `{"input":2,"output":8}`)
	assertContribution(t, valueNative(t, flat, usage.ResponsesUsage{InputTokens: 10}, nil), "0.00002", "")
	assertContribution(t, valueNative(t, flat, usage.MessagesUsage{InputTokens: 10}, nil), "", pricing.ExclusionMissingUsage)
}

func TestTariffMissingContextUsesOnlyCoveringBands(t *testing.T) {
	native := usage.ResponsesUsage{InputTokens: -1}
	for _, tc := range []struct {
		cost string
		want pricing.ExclusionReason
	}{
		{`{"input":1,"tiers":[{"input":2,"output":2,"cache_read":1,"tier":{"type":"context","size":100}}]}`, pricing.ExclusionMissingUsage},
		{`{"input":1,"cache_read":1,"tiers":[{"input":2,"output":2,"tier":{"type":"context","size":100}}]}`, pricing.ExclusionInconsistentUsage},
	} {
		assertContribution(t, valueNative(t, tariffFromCost(t, tc.cost), native, nil), "", tc.want)
	}
}

func TestTariffExactDecimalBounds(t *testing.T) {
	const maximum = int64(math.MaxInt64)
	// Messages reaches MaxUint64 complete input. A larger input must be
	// excluded, even at flat rates; individual chargeable lines stay signed.
	messages := usage.MessagesUsage{InputTokens: maximum, OutputTokens: maximum, CacheReadInputTokens: new(maximum), CacheCreationInputTokens: new(int64(1))}
	responses := usage.ResponsesUsage{InputTokens: maximum, OutputTokens: maximum, CachedTokens: new(maximum - 1), CacheWriteTokens: new(int64(1))}
	for _, tc := range []struct {
		rate   string
		native usage.Usage
		want   string
	}{
		{"1e-18", messages, "0.000027670116110564327422"},
		{"999999999999999999.999999999999999999", messages, "27670116110564327421999999999999.999972329883889435672578"},
		{"1e-18", usage.ResponsesUsage{InputTokens: maximum, CachedTokens: new(int64(0)), CacheWriteTokens: new(int64(0))}, "0.000009223372036854775807"},
		{"999999999999999999.999999999999999999", responses, "18446744073709551613999999999999.999981553255926290448386"},
	} {
		tariff := tariffFromCost(t, `{"input":`+tc.rate+`,"output":`+tc.rate+`,"cache_read":`+tc.rate+`,"cache_write":`+tc.rate+`}`)
		got := valueNative(t, tariff, tc.native, nil)
		assertContribution(t, got, tc.want, "")
	}
}

func TestTariffRejectsInvalidAccountingWithoutPartialCredit(t *testing.T) {
	tariff := tariffFromCost(t, `{"input":2,"output":8}`)
	for _, a := range []usage.Accounting{
		usage.Account(nil, usage.Evidence{}),
		{CompleteInput: new(uint64(1)), OrdinaryInput: new(int64(1)), CacheRead: new(int64(0)), CacheWrite: new(int64(0))},
		{InputBasis: usage.InputInclusive, CompleteInput: new(uint64(1)), CompleteInputInt64: new(int64(1)), CacheRead: new(int64(-1))},
		{InputBasis: usage.InputInclusive, CompleteInput: new(uint64(1)), CompleteInputInt64: new(int64(2))},
		{InputBasis: usage.InputExclusive, CompleteInput: new(uint64(1)), CompleteInputInt64: new(int64(1)), CompleteInputOverflow: true, OrdinaryInput: new(int64(1)), CacheRead: new(int64(0)), CacheWrite: new(int64(0))},
		{InputBasis: usage.InputInclusive, CompleteInput: new(uint64(1)), CompleteInputInt64: new(int64(1)), OrdinaryInput: new(int64(2)), CacheRead: new(int64(0)), CacheWrite: new(int64(0))},
	} {
		got, err := tariff.Value(a, usage.Evidence{})
		if err != nil {
			t.Fatal(err)
		}
		assertContribution(t, got, "", pricing.ExclusionInconsistentUsage)
	}
}
