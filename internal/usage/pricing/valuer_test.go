package pricing_test

import (
	"context"
	"errors"
	"testing"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/modelmatch"
	"github.com/ningw42/copilotd/internal/usage/pricing"
)

type fixedPrices struct{ snapshot *pricing.Snapshot }

func (s fixedPrices) Current(context.Context, pricing.ProjectionLimit) (*pricing.Snapshot, pricing.SnapshotStatus, error) {
	return s.snapshot, pricing.SnapshotStatus{Version: "fixed"}, nil
}

func TestCaptureChargesSnapshotAndMatcherTogether(t *testing.T) {
	snapshot, err := pricing.ParseSnapshot(t.Context(), snapshotFixture(`{"input":1,"output":2}`))
	if err != nil {
		t.Fatal(err)
	}
	// openai/model: 11 bytes of identity, plus 6 unscoped and 12 scoped
	// key bytes in each of the exact and normalized indexes.
	for _, limit := range []int{10, 46} {
		if _, _, _, err := pricing.Capture(t.Context(), fixedPrices{snapshot}, limit); !errors.Is(err, pricing.ErrProjectionLimit) {
			t.Errorf("%d-byte limit: %v, want ErrProjectionLimit", limit, err)
		}
	}
	_, status, charged, err := pricing.Capture(t.Context(), fixedPrices{snapshot}, 47)
	if err != nil || charged != 47 || status.Version != "fixed" {
		t.Fatalf("exact budget: status %+v, charge %d, error %v", status, charged, err)
	}
}

func testValuer(t *testing.T) *pricing.Valuer {
	t.Helper()
	snapshot, err := pricing.ParseSnapshot(t.Context(), []byte(`{
		"openai":{"id":"openai","models":{
			"shared":{"id":"shared"},
			"gpt-5.6":{"id":"gpt-5.6","cost":{"input":4,"output":20,"cache_read":0.4,"cache_write":5}},
			"gpt":{"id":"gpt","cost":{"input":1,"output":2,"cache_read":0.5,
				"tiers":[{"tier":{"type":"context","size":100},"input":3,"output":5,"cache_read":1}]},
				"experimental":{"modes":{"fast":{"cost":{"input":2,"output":4,"cache_read":1}}}}}
		}},
		"anthropic":{"id":"anthropic","models":{"shared":{"id":"shared"},
			"claude":{"id":"claude","cost":{"input":3,"output":15,"cache_read":0.3,"cache_write":3.75}}}},
		"google":{"id":"google","models":{"gemini":{"id":"gemini","cost":{"input":2,"output":10,"cache_read":0.5}}}},
		"xai":{"id":"xai","models":{
			"grok":{"id":"grok","cost":{"input":4,"output":7,"cache_read":1,
				"tiers":[{"tier":{"type":"context","size":110},"input":8,"output":14,"cache_read":2}]},
				"experimental":{"modes":{"fast":{"cost":{"input":90,"output":90,"cache_read":90}}}}}
		}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	valuer, _, _, err := pricing.Capture(t.Context(), fixedPrices{snapshot}, 1024)
	if err != nil {
		t.Fatal(err)
	}
	return valuer
}

func TestValuerUsesOriginalProviderAndPerTurnContextForResponses(t *testing.T) {
	v := testValuer(t)
	for _, tc := range []struct {
		model, provider string
		input           int64
		tier            *string
		want            string
	}{
		// 90 ordinary + 20 cached + 10 output, not 110 ordinary.
		{"grok", "xai", 110, new("priority"), "0.00045"},
		{"gemini", "google", 110, nil, "0.00029"},
		// Above 110: 100 ordinary at 8, 20 cached at 2, 10 output at 14.
		{"grok", "xai", 120, new("priority"), "0.00098"},
		{"gpt-fast", "openai", 110, nil, "0.00034"},
		{"gpt", "openai", 100, new("FAST"), "0.00022"},
		{"gpt", "openai", 110, new("PrIoRiTy"), "0.00068"},
	} {
		native := usage.ResponsesUsage{InputTokens: tc.input, OutputTokens: 10, CachedTokens: new(int64(20))}
		evidence := usage.Evidence{ServiceTier: tc.tier}
		got, match, err := v.Value(t.Context(), tc.model, usage.Account(native, evidence), evidence)
		if err != nil || match.Status != modelmatch.StatusMatched || match.Identity.Provider != tc.provider {
			t.Fatalf("%s resolution: %+v, %v", tc.model, match, err)
		}
		assertContribution(t, got, tc.want, "")
	}
}

func TestValuerExcludesWholeTurnByFirstApplicableReason(t *testing.T) {
	v := testValuer(t)
	zero, one := new(int64(0)), new(int64(1))
	invalid := usage.ResponsesUsage{InputTokens: -1}
	for _, tc := range []struct {
		model  string
		native usage.ResponsesUsage
		want   pricing.ExclusionReason
	}{
		{"absent", invalid, pricing.ExclusionUnknownModel},
		{"shared", invalid, pricing.ExclusionAmbiguousModel},
		{"openai/shared", invalid, pricing.ExclusionMissingRate},
		{"grok", usage.ResponsesUsage{InputTokens: -1, CacheWriteTokens: one}, pricing.ExclusionMissingRate},
		{"grok", invalid, pricing.ExclusionMissingUsage},
		{"grok", usage.ResponsesUsage{CachedTokens: one}, pricing.ExclusionInconsistentUsage},
		{"gpt-5.6", usage.ResponsesUsage{CachedTokens: zero}, pricing.ExclusionMissingUsage},
		{"claude", usage.ResponsesUsage{CachedTokens: zero}, pricing.ExclusionMissingUsage},
		{"grok", usage.ResponsesUsage{CachedTokens: one, CacheWriteTokens: zero}, pricing.ExclusionInconsistentUsage},
	} {
		got, _, err := v.Value(t.Context(), tc.model, usage.Account(tc.native, usage.Evidence{}), usage.Evidence{})
		if err != nil {
			t.Fatal(err)
		}
		assertContribution(t, got, "", tc.want)
	}
}
