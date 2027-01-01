package report_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/pricing"
	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/reporthttp"
	"github.com/ningw42/copilotd/internal/usage/reporttest"
)

// Pricing sources and Turn histories in this file are synthetic policy
// fixtures, including real-looking model names with manufactured prices and
// thresholds. They are not live/recorded models.dev or completion evidence.
type pricingSourceFunc func(context.Context, pricing.ProjectionLimit) (*pricing.Snapshot, pricing.SnapshotStatus, error)

func (fn pricingSourceFunc) Current(ctx context.Context, limit pricing.ProjectionLimit) (*pricing.Snapshot, pricing.SnapshotStatus, error) {
	return fn(ctx, limit)
}

type mutablePricingSource struct {
	mu      sync.Mutex
	current pricing.Source
	calls   int
}

func (s *mutablePricingSource) Current(ctx context.Context, limit pricing.ProjectionLimit) (*pricing.Snapshot, pricing.SnapshotStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return s.current.Current(ctx, limit)
}

func (s *mutablePricingSource) set(current pricing.Source) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current = current
}

func (s *mutablePricingSource) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func newReporter(t *testing.T, history report.HistoryReader) *report.Reporter {
	t.Helper()
	return report.New(history, reporttest.EmptyPrices(t))
}

func amount(t *testing.T, value string) *pricing.Amount {
	t.Helper()
	parsed, err := pricing.ParseAmount(value)
	if err != nil {
		t.Fatalf("parse expected amount %q: %v", value, err)
	}
	return &parsed
}

type observedAmount struct {
	present bool
	value   string
}

func withoutAmountRepresentation(input report.Report) (report.Report, []observedAmount) {
	result := input
	var amounts []observedAmount
	result.Rows = slices.Clone(input.Rows)
	for i := range result.Rows {
		result.Rows[i].Cost, amounts = publicCost(input.Rows[i].Cost, amounts)
	}
	result.Models = slices.Clone(input.Models)
	for i := range result.Models {
		result.Models[i].Cost, amounts = publicCost(input.Models[i].Cost, amounts)
	}
	result.Buckets = slices.Clone(input.Buckets)
	for i := range result.Buckets {
		a := *input.Buckets[i].Total
		a.Cost, amounts = publicCost(a.Cost, amounts)
		result.Buckets[i].Total = &a
	}
	result.Total.Cost, amounts = publicCost(input.Total.Cost, amounts)

	return result, amounts
}

func publicCost(cost report.Cost, amounts []observedAmount) (report.Cost, []observedAmount) {
	observed := observedAmount{}
	if cost.Amount != nil {
		observed.present = true
		observed.value = cost.Amount.String()
	}
	amounts = append(amounts, observed)
	cost.Amount = nil
	return cost, amounts
}

func assertCostEqual(t *testing.T, got, want report.Cost) {
	t.Helper()
	gotWithoutAmount, gotAmounts := publicCost(got, nil)
	wantWithoutAmount, wantAmounts := publicCost(want, nil)
	if gotAmounts[0] != wantAmounts[0] || gotWithoutAmount != wantWithoutAmount {
		t.Fatalf("cost = %+v (amount %#v), want %+v (amount %#v)", gotWithoutAmount, gotAmounts[0], wantWithoutAmount, wantAmounts[0])
	}
}

func assertReportEqual(t *testing.T, got, want report.Report) {
	t.Helper()
	gotWithoutAmounts, gotAmounts := withoutAmountRepresentation(got)
	wantWithoutAmounts, wantAmounts := withoutAmountRepresentation(want)
	if !reflect.DeepEqual(gotAmounts, wantAmounts) || !reflect.DeepEqual(gotWithoutAmounts, wantWithoutAmounts) {
		t.Fatalf("complete report mismatch\n got: %#v\nwant: %#v\npublic amounts: %#v want %#v", gotWithoutAmounts, wantWithoutAmounts, gotAmounts, wantAmounts)
	}
}

// Historical inventory name until #348; Query now always serves v2.
func TestQueryValuesGrokResponsesAtXAIRatesInV1(t *testing.T) {
	source := reporttest.PricesRaw(t, `{
		"openai":{"id":"openai","models":{}},"google":{"id":"google","models":{}},
		"anthropic":{"id":"anthropic","models":{}},
		"xai":{"id":"xai","models":{"grok":{"id":"grok","cost":{"input":4,"output":7,"cache_read":1,"cache_write":3}}}}
	}`, pricing.SnapshotStatus{Source: "fallback", Version: "sha256:grok"})
	response := turn("2026-09-01T01:00:00Z", "grok", usage.ResponsesUsage{
		InputTokens: 110, OutputTokens: 10, CachedTokens: new(int64(20)), CacheWriteTokens: new(int64(0)),
	})
	response.Evidence = usage.Evidence{ServiceTier: new("priority")}
	q := selection()
	got, err := report.New(reporttest.History(response), source).Query(t.Context(), q)

	if err != nil {
		t.Fatal(err)
	}
	wantMatch := report.PricingMatch{Status: report.PricingMatchMatched, Provider: "xai", Model: "grok", Method: report.PricingMatchByExact}
	if got.SchemaVersion != 2 || got.Rows[0].PricingMatch != wantMatch || got.Models[0].PricingMatch != wantMatch {
		t.Fatalf("unexpected resolution: %+v", got)
	}
	assertCostEqual(t, got.Total.Cost, report.Cost{Amount: amount(t, "0.00045"), PricedTurns: 1})

}

func TestQueryValuesStoredOpenAIServiceTierEvidence(t *testing.T) {
	source := reporttest.Prices(t, `{"gpt-5.6-sol":{"id":"gpt-5.6-sol","cost":{
		"input":2,"output":8,"cache_read":0.5,"cache_write":3,
		"tiers":[{"input":4,"output":16,"cache_read":1,"cache_write":6,"tier":{"type":"context","size":100}}]
	},"experimental":{"modes":{"fast":{"cost":{"input":4,"output":16,"cache_read":1,"cache_write":6},"provider":{"body":{"service_tier":"priority"}}}}}}}`, pricing.SnapshotStatus{Source: "fetched", Version: "sha256:service-tier-valuation"})
	now := time.Date(2026, 9, 2, 18, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name                 string
		input                int64
		wantNormal, wantFast string
	}{
		{name: "base context band", input: 100, wantNormal: "0.000325", wantFast: "0.00065"},
		{name: "derived context band", input: 101, wantNormal: "0.000654", wantFast: "0.001308"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := turn("2026-09-01T12:00:00Z", "gpt-5.6-sol", usage.OpenAIUsage{
				InputTokens: tc.input, OutputTokens: 20, CachedTokens: ptr(30), CacheWriteTokens: ptr(10),
			})
			defaultTier, priorityTier := "default", "priority"
			withDefault, withPriority := base, base
			withDefault.Evidence.ServiceTier = &defaultTier
			withPriority.Evidence.ServiceTier = &priorityTier
			read := func(turn usage.Turn) report.Report {
				t.Helper()
				reporter := report.New(reporttest.History(turn), source)
				report.SetNowForTest(reporter, now)
				got, err := reporter.Query(context.Background(), selection())
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			defaultReport, priorityReport := read(withDefault), read(withPriority)
			assertCostEqual(t, defaultReport.Total.Cost, report.Cost{Amount: amount(t, tc.wantNormal), PricedTurns: 1})
			assertCostEqual(t, priorityReport.Total.Cost, report.Cost{Amount: amount(t, tc.wantFast), PricedTurns: 1})
			if reflect.DeepEqual(defaultReport, priorityReport) {
				t.Fatal("default and priority response evidence produced identical reports")
			}
		})
	}
}

func TestQueryAggregatesMixedOpenAIServiceTiersPerTurn(t *testing.T) {
	source := reporttest.Prices(t, `{"gpt-mixed":{"id":"gpt-mixed","cost":{
		"input":1,"output":2,"cache_read":0.1,"cache_write":1.25,
		"tiers":[{"input":2,"output":3,"cache_read":0.2,"cache_write":2.5,"tier":{"type":"context","size":100}}]
	},"experimental":{"modes":{"fast":{"cost":{"input":2,"output":4,"cache_read":0.2,"cache_write":2.5}}}}}}`, pricing.SnapshotStatus{Source: "fetched", Version: "sha256:4444444444444444444444444444444444444444444444444444444444444444"})
	withTier := func(input int64, cached *int64, tier string) usage.Turn {
		turn := turn("2026-09-01T12:00:00Z", "gpt-mixed", usage.OpenAIUsage{
			InputTokens: input, OutputTokens: 10, CachedTokens: cached, CacheWriteTokens: ptr(0),
		})
		turn.Evidence.ServiceTier = &tier
		return turn
	}
	zero := int64(0)
	reader := report.New(reporttest.History(
		withTier(50, &zero, "default"),
		withTier(50, &zero, "future"),
		withTier(50, &zero, "priority"),
		withTier(150, &zero, "fast"),
		withTier(150, nil, "fast"),
	), source)
	report.SetNowForTest(reader, time.Date(2026, 9, 2, 18, 0, 0, 0, time.UTC))

	got, err := reader.Query(context.Background(), selection())
	if err != nil {
		t.Fatal(err)
	}
	wantCost := report.Cost{
		Amount:      amount(t, "0.00094"),
		PricedTurns: 4,
		Unpriced:    report.UnpricedCoverage{MissingUsage: 1},
	}
	assertCostEqual(t, got.Total.Cost, wantCost)
	assertCostEqual(t, got.Models[0].Cost, wantCost)
	assertCostEqual(t, got.Rows[0].Cost, wantCost)
	if got.Total.Turns != 5 || *got.Total.Usage.Input.Sum != 450 || *got.Total.Usage.Output.Sum != 50 {
		t.Fatalf("mixed-tier native total = %+v, want 5 Turns and complete 450/50 input/output", got.Total)
	}
	if got.Models[0].Model != "gpt-mixed" || len(got.Models) != 1 || len(got.Rows) != 1 {
		t.Fatalf("mixed tiers changed report grouping: models=%+v rows=%+v", got.Models, got.Rows)
	}

	server := httptest.NewServer(reporthttp.Handler(func(context.Context, report.Query) (report.Report, error) {
		return got, nil
	}))
	t.Cleanup(server.Close)
	client, err := reporthttp.NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	wire, raw, err := client.FetchReport(context.Background(), selection())
	if err != nil {
		t.Fatal(err)
	}
	assertReportEqual(t, wire, got)
	if encoded := strings.ToLower(string(raw)); strings.Contains(encoded, "service_tier") || strings.Contains(encoded, "fast") || strings.Contains(encoded, "priority") {
		t.Fatalf("unchanged HTTP report exposed service-tier provenance: %s", raw)
	}
}

func TestQueryValuesCompleteOpenAIReportFromOnePricingSnapshot(t *testing.T) {
	lastSuccess := time.Date(2026, 8, 31, 23, 0, 0, 0, time.UTC)
	source := reporttest.Prices(t, `{"gpt-5.6-sol":{"id":"gpt-5.6-sol","cost":{"input":2,"output":8,"cache_read":0.5,"cache_write":3}}}`, pricing.SnapshotStatus{
		Source: "fetched", Version: "sha256:openai-fixture", LastSuccess: &lastSuccess,
	})
	zero := int64(0)
	first := turn("2026-09-01T12:00:00Z", "gpt-5.6-sol-fast", usage.OpenAIUsage{
		InputTokens: 100, OutputTokens: 20, CachedTokens: ptr(30), CacheWriteTokens: ptr(10),
	})
	requested := "a-distinct-requested-model"
	first.RequestedModel = &requested
	second := turn("2026-09-02T12:00:00Z", "gpt-5.6-sol-fast", usage.OpenAIUsage{
		InputTokens: 50, OutputTokens: 5, CachedTokens: &zero, CacheWriteTokens: &zero,
	})
	history := reporttest.History(first, second)
	reader := report.New(history, source)
	report.SetNowForTest(reader, time.Date(2026, 9, 2, 18, 0, 0, 0, time.UTC))

	got, err := reader.Query(context.Background(), selection())
	if err != nil {
		t.Fatal(err)
	}

	match := report.PricingMatch{Status: report.PricingMatchMatched, Provider: "openai", Model: "gpt-5.6-sol", Method: report.PricingMatchBySuffix}
	if len(got.Rows) != 2 || len(got.Models) != 1 || got.Models[0].PricingMatch != match || got.Pricing.Version != "sha256:openai-fixture" || !got.Pricing.LastSuccess.Equal(lastSuccess) {
		t.Fatalf("report: %+v", got)
	}
	for i, want := range []string{"0.000325", "0.00014"} {
		assertCostEqual(t, got.Rows[i].Cost, report.Cost{Amount: amount(t, want), PricedTurns: 1})
		assertCostEqual(t, got.Buckets[i].Total.Cost, got.Rows[i].Cost)
	}
	for _, a := range []report.Aggregate{got.Models[0].Aggregate, got.Total} {
		assertCostEqual(t, a.Cost, report.Cost{Amount: amount(t, "0.000465"), PricedTurns: 2})
		if *a.Usage.Input.Sum != 150 || *a.Usage.Output.Sum != 25 || *a.Usage.CacheRead.Sum != 30 || *a.Usage.CacheWrite.Sum != 10 {
			t.Fatalf("range totals: %+v", a)
		}
	}

	if got.Rows[0].Cost.Amount == got.Rows[1].Cost.Amount || got.Rows[0].Cost.Amount == got.Models[0].Cost.Amount || got.Models[0].Cost.Amount == got.Total.Cost.Amount {
		t.Fatal("aggregate amounts share mutable result pointers")
	}
}

func TestQuerySelectsContextTariffsPerTurnAcrossProtocols(t *testing.T) {
	source := reporttest.PricesRaw(t, `{
		"openai":{"id":"openai","models":{}},
		"anthropic":{"id":"anthropic","models":{"claude-tiered":{"id":"claude-tiered","cost":{
			"input":1,"output":1,"cache_read":1,"cache_write":1,
			"tiers":[
				{"input":3,"output":3,"cache_read":3,"cache_write":3,"tier":{"type":"context","size":200}},
				{"input":2,"output":2,"cache_read":2,"cache_write":2,"tier":{"type":"context","size":100}}
			]
		}}}},
		"google":{"id":"google","models":{"gemini-tiered":{"id":"gemini-tiered","cost":{
			"input":1,"output":1,"cache_read":1,"cache_write":1,
			"tiers":[
				{"input":2,"output":2,"cache_read":2,"cache_write":2,"tier":{"type":"context","size":100}},
				{"input":3,"output":3,"cache_read":3,"cache_write":3,"tier":{"type":"context","size":200}}
			]
		}}}},
		"xai":{"id":"xai","models":{}}
	}`, pricing.SnapshotStatus{Source: "fetched", Version: "sha256:per-turn-context"})

	history := reporttest.History(
		turn("2026-09-01T01:00:00Z", "gemini-tiered", usage.OpenAIUsage{
			InputTokens: 100, CachedTokens: ptr(90), CacheWriteTokens: ptr(5),
		}),
		turn("2026-09-01T02:00:00Z", "gemini-tiered", usage.OpenAIUsage{
			InputTokens: 201, CachedTokens: ptr(190), CacheWriteTokens: ptr(10),
		}),
		anthropicTurn("2026-09-01T03:00:00Z", "claude-tiered", usage.AnthropicUsage{
			InputTokens: 1, CacheCreationInputTokens: ptr(39), CacheReadInputTokens: ptr(60),
		}),
		anthropicTurn("2026-09-01T04:00:00Z", "claude-tiered", usage.AnthropicUsage{
			InputTokens: 1, CacheCreationInputTokens: ptr(40), CacheReadInputTokens: ptr(160),
		}),
	)
	q := selection()
	q.Protocol = "all"
	got, err := report.New(history, source).Query(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}

	if len(got.Rows) != 2 || got.Rows[0].Model != "claude-tiered" || got.Rows[0].PricingMatch.Provider != "anthropic" || got.Rows[1].Model != "gemini-tiered" || got.Rows[1].PricingMatch.Provider != "google" {
		t.Fatalf("tiered models: %+v", got.Rows)
	}
	for i, row := range got.Rows {
		assertCostEqual(t, row.Cost, report.Cost{Amount: amount(t, "0.000703"), PricedTurns: 2})
		assertCostEqual(t, got.Models[i].Cost, row.Cost)
	}
	assertCostEqual(t, got.Total.Cost, report.Cost{Amount: amount(t, "0.001406"), PricedTurns: 4})
	if *got.Total.Usage.Input.Sum != 602 || *got.Total.Usage.CacheRead.Sum != 500 || *got.Total.Usage.CacheWrite.Sum != 94 {
		t.Fatal(got.Total)
	}

}

func TestQuerySelectsLegacyContextTariffAtStrict200kBoundary(t *testing.T) {
	source := reporttest.Prices(t, `{"legacy":{"id":"legacy","cost":{
		"input":1,"output":1,
		"context_over_200k":{"input":2,"output":2}
	}}}`, pricing.SnapshotStatus{Source: "fallback", Version: "sha256:legacy-context"})
	zero := int64(0)
	history := reporttest.History(
		turn("2026-09-01T00:00:00Z", "legacy", usage.OpenAIUsage{InputTokens: 199999, CachedTokens: &zero, CacheWriteTokens: &zero}),
		turn("2026-09-01T01:00:00Z", "legacy", usage.OpenAIUsage{InputTokens: 200000, CachedTokens: &zero, CacheWriteTokens: &zero}),
		turn("2026-09-01T02:00:00Z", "legacy", usage.OpenAIUsage{InputTokens: 200001, CachedTokens: &zero, CacheWriteTokens: &zero}),
	)
	got, err := report.New(history, source).Query(context.Background(), selection())
	if err != nil {
		t.Fatal(err)
	}
	want := report.Cost{Amount: amount(t, "0.800001"), PricedTurns: 3}
	assertCostEqual(t, got.Rows[0].Cost, want)
	assertCostEqual(t, got.Models[0].Cost, want)
	assertCostEqual(t, got.Total.Cost, want)
	total := got.Total.ByProtocol["responses"]
	input, output := total.Usage["input_tokens"], total.Usage["output_tokens"]
	cached, cacheWrite := total.Usage["cached_tokens"], total.Usage["cache_write_tokens"]
	if total.Turns != 3 || input.Sum == nil || *input.Sum != 600000 || input.CoveredTurns != 3 || output.Sum == nil || *output.Sum != 0 || output.CoveredTurns != 3 || cached.Sum == nil || *cached.Sum != 0 || cached.CoveredTurns != 3 || cacheWrite.Sum == nil || *cacheWrite.Sum != 0 || cacheWrite.CoveredTurns != 3 {
		t.Fatalf("legacy boundary native aggregates changed: %+v", total)
	}
}

func TestQueryPreservesAnthropicContextEvidenceCoverage(t *testing.T) {
	source := reporttest.PricesRaw(t, `{
		"openai":{"id":"openai","models":{}},
		"anthropic":{"id":"anthropic","models":{"context":{"id":"context","cost":{
			"input":1,"output":1,"cache_read":1,"cache_write":1,
			"tiers":[{"input":2,"output":2,"cache_read":2,"cache_write":2,"tier":{"type":"context","size":100}}]
		}}}},
		"google":{"id":"google","models":{}},
		"xai":{"id":"xai","models":{}}
	}`, pricing.SnapshotStatus{Source: "fetched", Version: "sha256:anthropic-context-evidence"})
	zero := int64(0)
	tests := []struct {
		name   string
		native usage.AnthropicUsage
		cost   report.Cost
	}{
		{
			name:   "zero complete input remains priceable",
			native: usage.AnthropicUsage{CacheCreationInputTokens: &zero, CacheReadInputTokens: &zero},
			cost:   report.Cost{Amount: amount(t, "0"), PricedTurns: 1},
		},
		{
			name:   "missing additive input remains unpriceable",
			native: usage.AnthropicUsage{InputTokens: 1, CacheCreationInputTokens: &zero},
			cost:   report.Cost{Unpriced: report.UnpricedCoverage{MissingUsage: 1}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			history := reporttest.History(anthropicTurn("2026-09-01T01:00:00Z", "context", tc.native))
			q := selection()
			q.Protocol = "messages"
			got, err := report.New(history, source).Query(context.Background(), q)
			if err != nil {
				t.Fatal(err)
			}
			assertCostEqual(t, got.Rows[0].Cost, tc.cost)
			assertCostEqual(t, got.Models[0].Cost, tc.cost)
			assertCostEqual(t, got.Total.Cost, tc.cost)
		})
	}
}

func TestQueryPreservesProvableMissingRateBeforeAnthropicContextEvidence(t *testing.T) {
	source := reporttest.PricesRaw(t, `{
		"openai":{"id":"openai","models":{}},
		"anthropic":{"id":"anthropic","models":{
			"missing-input":{"id":"missing-input","cost":{
				"output":1,"cache_read":1,"cache_write":1,
				"tiers":[{"output":2,"cache_read":2,"cache_write":2,"tier":{"type":"context","size":100}}]
			}},
			"one-usable":{"id":"one-usable","cost":{
				"input":1,"output":1,"cache_read":1,"cache_write":1,
				"tiers":[{"output":2,"cache_read":2,"cache_write":2,"tier":{"type":"context","size":100}}]
			}}
		}},
		"google":{"id":"google","models":{}},
		"xai":{"id":"xai","models":{}}
	}`, pricing.SnapshotStatus{Source: "fetched", Version: "sha256:anthropic-context-overlap"})
	zero := int64(0)
	missingContext := usage.AnthropicUsage{
		InputTokens: 1, OutputTokens: 1, CacheCreationInputTokens: &zero,
	}

	tests := []struct {
		name, model string
		native      usage.AnthropicUsage
		cost        report.Cost
	}{
		{name: "missing context keeps provable missing rate", model: "missing-input", native: missingContext, cost: report.Cost{Unpriced: report.UnpricedCoverage{MissingRate: 1}}},
		{name: "missing context is not reordered with a usable vector", model: "one-usable", native: missingContext, cost: report.Cost{Unpriced: report.UnpricedCoverage{MissingUsage: 1}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			history := reporttest.History(anthropicTurn("2026-09-01T01:00:00Z", tc.model, tc.native))
			q := selection()
			q.Protocol = "messages"
			got, err := report.New(history, source).Query(context.Background(), q)
			if err != nil {
				t.Fatal(err)
			}
			assertCostEqual(t, got.Rows[0].Cost, tc.cost)
			assertCostEqual(t, got.Models[0].Cost, tc.cost)
			assertCostEqual(t, got.Total.Cost, tc.cost)
			total := got.Total.ByProtocol["messages"]
			input, output := total.Usage["input_tokens"], total.Usage["output_tokens"]
			creation := total.Usage["cache_creation_input_tokens"]
			if total.Turns != 1 || input.Sum == nil || *input.Sum != tc.native.InputTokens || input.CoveredTurns != 1 || output.Sum == nil || *output.Sum != tc.native.OutputTokens || output.CoveredTurns != 1 || creation.Sum == nil || *creation.Sum != *tc.native.CacheCreationInputTokens || creation.CoveredTurns != 1 {
				t.Fatalf("overlap classification changed native aggregates: %+v", total)
			}
			read := total.Usage["cache_read_input_tokens"]
			if tc.native.CacheReadInputTokens == nil && (read.Sum != nil || read.CoveredTurns != 0) || tc.native.CacheReadInputTokens != nil && (read.Sum == nil || *read.Sum != *tc.native.CacheReadInputTokens || read.CoveredTurns != 1) {
				t.Fatalf("cache-read aggregate = %+v for native %+v", read, tc.native)
			}
		})
	}
}

func TestQueryRevaluesContextTierAfterSnapshotRefresh(t *testing.T) {
	firstSource := reporttest.Prices(t, `{"context":{"id":"context","cost":{
		"input":1,"output":1,
		"tiers":[{"input":2,"output":2,"tier":{"type":"context","size":100}}]
	}}}`, pricing.SnapshotStatus{Source: "fetched", Version: "sha256:first-context"})
	secondSource := reporttest.Prices(t, `{"context":{"id":"context","cost":{
		"input":3,"output":3,
		"tiers":[{"input":9,"output":9,"tier":{"type":"context","size":200}}]
	}}}`, pricing.SnapshotStatus{Source: "fetched", Version: "sha256:second-context"})
	source := &mutablePricingSource{current: firstSource}
	zero := int64(0)
	history := reporttest.History(turn("2026-09-01T01:00:00Z", "context", usage.OpenAIUsage{
		InputTokens: 150, CachedTokens: &zero, CacheWriteTokens: &zero,
	}))
	reader := report.New(history, source)

	first, err := reader.Query(context.Background(), selection())
	if err != nil {
		t.Fatal(err)
	}
	source.set(secondSource)
	second, err := reader.Query(context.Background(), selection())
	if err != nil {
		t.Fatal(err)
	}
	if first.Pricing.Version != "sha256:first-context" || first.Total.Cost.Amount.String() != "0.0003" {
		t.Fatalf("first context snapshot result = %+v", first)
	}
	if second.Pricing.Version != "sha256:second-context" || second.Total.Cost.Amount.String() != "0.00045" {
		t.Fatalf("second context snapshot result = %+v", second)
	}
	if first.Total.Cost.Amount.String() != "0.0003" || source.callCount() != 2 {
		t.Fatalf("refresh mutated prior report or Current calls = %d", source.callCount())
	}
}

func TestQueryReportsEveryExclusivePricingOutcomeWithRequiredPrecedence(t *testing.T) {
	source := reporttest.PricesRaw(t, `{
		"openai":{"id":"openai","models":{
			"ambiguous":{"id":"ambiguous","cost":{"input":1,"output":1}},
			"free":{"id":"free","cost":{"input":0,"output":0}},
			"inconsistent":{"id":"inconsistent","cost":{"input":1,"output":1,"cache_read":1,"cache_write":1}},
			"missing-usage":{"id":"missing-usage","cost":{"input":1,"output":1}},
			"unpriced":{"id":"unpriced","cost":{"input":9,"output":9}},
			"unpriced-fast":{"id":"unpriced-fast"}
		}},
		"anthropic":{"id":"anthropic","models":{"ambiguous":{"id":"ambiguous","cost":{"input":9,"output":9}}}},
		"google":{"id":"google","models":{}},"xai":{"id":"xai","models":{}}
	}`, pricing.SnapshotStatus{Source: "fallback", Version: "sha256:outcomes"})
	zero := int64(0)
	history := reporttest.History(
		turn("2026-09-01T01:00:00Z", "unknown", usage.OpenAIUsage{InputTokens: 6, OutputTokens: 7}),
		turn("2026-09-01T02:00:00Z", "ambiguous", usage.OpenAIUsage{InputTokens: 1, OutputTokens: 1}),
		turn("2026-09-01T03:00:00Z", "unpriced-fast", usage.OpenAIUsage{InputTokens: 8, OutputTokens: 9}),
		turn("2026-09-01T04:00:00Z", "missing-usage", usage.OpenAIUsage{InputTokens: 4, OutputTokens: 5}),
		turn("2026-09-01T05:00:00Z", "inconsistent", usage.OpenAIUsage{InputTokens: 10, OutputTokens: 1, CachedTokens: ptr(8), CacheWriteTokens: ptr(5)}),
		turn("2026-09-01T06:00:00Z", "free", usage.OpenAIUsage{InputTokens: 2, OutputTokens: 3, CachedTokens: &zero, CacheWriteTokens: &zero}),
	)

	got, err := report.New(history, source).Query(context.Background(), selection())
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Rows) != 6 || len(got.Models) != 6 {
		t.Fatalf("selected pricing section = %+v", got)
	}
	wantModels := []struct {
		name  string
		match report.PricingMatch
		cost  report.Cost
	}{
		{"ambiguous", report.PricingMatch{Status: report.PricingMatchAmbiguous}, report.Cost{Unpriced: report.UnpricedCoverage{AmbiguousModel: 1}}},
		{"free", report.PricingMatch{Status: report.PricingMatchMatched, Provider: "openai", Model: "free", Method: report.PricingMatchByExact}, report.Cost{Amount: amount(t, "0"), PricedTurns: 1}},
		{"inconsistent", report.PricingMatch{Status: report.PricingMatchMatched, Provider: "openai", Model: "inconsistent", Method: report.PricingMatchByExact}, report.Cost{Unpriced: report.UnpricedCoverage{InconsistentUsage: 1}}},
		{"missing-usage", report.PricingMatch{Status: report.PricingMatchMatched, Provider: "openai", Model: "missing-usage", Method: report.PricingMatchByExact}, report.Cost{Unpriced: report.UnpricedCoverage{MissingUsage: 1}}},
		{"unknown", report.PricingMatch{Status: report.PricingMatchUnknown}, report.Cost{Unpriced: report.UnpricedCoverage{UnknownModel: 1}}},
		{"unpriced-fast", report.PricingMatch{Status: report.PricingMatchMatched, Provider: "openai", Model: "unpriced-fast", Method: report.PricingMatchByExact}, report.Cost{Unpriced: report.UnpricedCoverage{MissingRate: 1}}},
	}
	for index, want := range wantModels {
		model := got.Models[index]
		row := got.Rows[index]
		if model.Model != want.name || row.Model != want.name || !reflect.DeepEqual(model.PricingMatch, want.match) || !reflect.DeepEqual(row.PricingMatch, want.match) {
			t.Fatalf("pricing outcome %d = row %+v model %+v; want %s %+v", index, row, model, want.name, want.match)
		}
		assertCostEqual(t, model.Cost, want.cost)
		assertCostEqual(t, row.Cost, want.cost)
	}
	wantTotalCost := report.Cost{
		Amount: amount(t, "0"), PricedTurns: 1,
		Unpriced: report.UnpricedCoverage{UnknownModel: 1, AmbiguousModel: 1, MissingRate: 1, MissingUsage: 1, InconsistentUsage: 1},
	}
	assertCostEqual(t, got.Buckets[0].Total.Cost, wantTotalCost)

	assertCostEqual(t, got.Total.Cost, wantTotalCost)
	if got.Total.Turns != 6 || *got.Total.Usage.Input.Sum != 31 || *got.Total.Usage.Output.Sum != 26 || *got.Total.Usage.CacheRead.Sum != 8 || got.Total.Usage.CacheRead.CoveredTurns != 2 || *got.Total.Usage.CacheWrite.Sum != 5 || got.Total.Usage.CacheWrite.CoveredTurns != 2 {
		t.Fatalf("mixed pricing/native total = %+v", got.Total)
	}
}

func TestQueryValuesBothProtocolsByReportedModelOnly(t *testing.T) {
	source := reporttest.Prices(t, `{"shared":{"id":"shared","cost":{"input":1,"output":2,"cache_read":0.1,"cache_write":1.25}}}`, pricing.SnapshotStatus{Source: "fetched", Version: "sha256:combined"})
	cacheRead, cacheWrite := int64(6000), int64(2000)
	anthropic := anthropicTurn("2026-09-01T01:00:00Z", "shared", usage.AnthropicUsage{
		InputTokens: 12, OutputTokens: 9, CacheReadInputTokens: &cacheRead, CacheCreationInputTokens: &cacheWrite,
		Ephemeral5mInputTokens: ptr(750), Ephemeral1hInputTokens: ptr(1250), ThinkingTokens: ptr(4),
	})
	openAI := turn("2026-09-01T02:00:00Z", "shared", usage.OpenAIUsage{
		InputTokens: 8012, OutputTokens: 9, CachedTokens: &cacheRead, CacheWriteTokens: &cacheWrite, ReasoningTokens: ptr(4), TotalTokens: ptr(8021),
	})
	requestedA, requestedO := "anthropic-requested-alias", "openai-requested-alias"
	anthropic.RequestedModel, openAI.RequestedModel = &requestedA, &requestedO
	history := reporttest.History(anthropic, openAI,
		anthropicTurn("2026-09-01T03:00:00Z", "excluded", usage.AnthropicUsage{InputTokens: 999, OutputTokens: 999}),
		turn("2026-09-01T04:00:00Z", "excluded", usage.OpenAIUsage{InputTokens: 999, OutputTokens: 999}),
	)
	selected := "shared"
	q := selection()
	q.Protocol, q.Model = "all", &selected
	reader := report.New(history, source)
	report.SetNowForTest(reader, time.Date(2026, 9, 3, 18, 0, 0, 0, time.UTC))
	got, err := reader.Query(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}

	wantMatch := report.PricingMatch{Status: report.PricingMatchMatched, Provider: "openai", Model: "shared", Method: report.PricingMatchByExact}
	if len(got.Models) != 1 || len(got.Rows) != 1 || got.Models[0].Model != selected || got.Rows[0].PricingMatch != wantMatch {
		t.Fatal(got)
	}
	for _, a := range []report.Aggregate{got.Rows[0].Aggregate, got.Models[0].Aggregate, got.Total, *got.Buckets[0].Total} {
		assertCostEqual(t, a.Cost, report.Cost{Amount: amount(t, "0.00626"), PricedTurns: 2})
		if a.Turns != 2 || *a.Usage.Input.Sum != 16024 || *a.Usage.UncachedInput.Sum != 24 || *a.Usage.Output.Sum != 18 || *a.ByProtocol["messages"].Usage["thinking_tokens"].Sum != 4 || *a.ByProtocol["responses"].Usage["reasoning_tokens"].Sum != 4 {
			t.Fatalf("combined counts: %+v", a)
		}
	}
}

func TestQueryRepricesAndRematchesEachCapturedSourceRevision(t *testing.T) {
	firstSource := reporttest.Prices(t, `{"switch":{"id":"switch","cost":{"input":1,"output":1}}}`, pricing.SnapshotStatus{Source: "fetched", Version: "sha256:first"})
	secondSource := reporttest.Prices(t, `{"switch-fast":{"id":"switch-fast","cost":{"input":2,"output":3}}}`, pricing.SnapshotStatus{Source: "fetched", Version: "sha256:second"})
	removedSource := reporttest.Prices(t, `{}`, pricing.SnapshotStatus{Source: "fetched", Version: "sha256:removed"})
	source := &mutablePricingSource{current: firstSource}
	zero := int64(0)
	history := reporttest.History(turn("2026-09-01T01:00:00Z", "switch-fast", usage.OpenAIUsage{InputTokens: 10, OutputTokens: 2, CachedTokens: &zero, CacheWriteTokens: &zero}))
	reader := report.New(history, source)

	first, err := reader.Query(context.Background(), selection())
	if err != nil {
		t.Fatal(err)
	}
	source.set(secondSource)
	second, err := reader.Query(context.Background(), selection())
	if err != nil {
		t.Fatal(err)
	}
	source.set(removedSource)
	removed, err := reader.Query(context.Background(), selection())
	if err != nil {
		t.Fatal(err)
	}

	if first.Pricing.Version != "sha256:first" || first.Total.Cost.Amount == nil || first.Total.Cost.Amount.String() != "0.000012" || first.Models[0].PricingMatch.Method != report.PricingMatchBySuffix || first.Models[0].PricingMatch.Model != "switch" {
		t.Fatalf("first captured revision = %+v", first)
	}
	if second.Pricing.Version != "sha256:second" || second.Total.Cost.Amount == nil || second.Total.Cost.Amount.String() != "0.000026" || second.Models[0].PricingMatch.Method != report.PricingMatchByExact || second.Models[0].PricingMatch.Model != "switch-fast" {
		t.Fatalf("second captured revision = %+v", second)
	}
	if removed.Pricing.Version != "sha256:removed" || removed.Total.Cost.Amount != nil || removed.Total.Cost.Unpriced.UnknownModel != 1 || removed.Models[0].PricingMatch.Status != report.PricingMatchUnknown {
		t.Fatalf("removed candidate revision = %+v", removed)
	}
	if first.Total.Cost.Amount.String() != "0.000012" || first.Models[0].PricingMatch.Model != "switch" || source.callCount() != 3 {
		t.Fatalf("later source revisions mutated a prior report or Current calls = %d", source.callCount())
	}
}

func TestQueryUsesOneCapturedPricingRevisionAcrossBothSurfaces(t *testing.T) {
	oldSource := reporttest.Prices(t, `{"shared":{"id":"shared","cost":{"input":1,"output":1}}}`, pricing.SnapshotStatus{Source: "fetched", Version: "sha256:old"})
	newSource := reporttest.Prices(t, `{"shared-new":{"id":"shared-new","cost":{"input":10,"output":10}}}`, pricing.SnapshotStatus{Source: "fetched", Version: "sha256:new"})
	source := &mutablePricingSource{current: oldSource}
	zero := int64(0)
	history := reporttest.History(
		anthropicTurn("2026-09-01T01:00:00Z", "shared", usage.AnthropicUsage{InputTokens: 2, OutputTokens: 3, CacheReadInputTokens: &zero, CacheCreationInputTokens: &zero}),
		turn("2026-09-01T02:00:00Z", "shared", usage.OpenAIUsage{InputTokens: 5, OutputTokens: 7, CachedTokens: &zero, CacheWriteTokens: &zero}),
	)
	reader := report.New(afterTurn(history, 1, func() { source.set(newSource) }), source)
	q := selection()
	q.Protocol = "all"
	captured, err := reader.Query(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if captured.Pricing.Version != "sha256:old" || captured.Total.Cost.Amount == nil || captured.Total.Cost.Amount.String() != "0.000017" || captured.Models[0].PricingMatch.Model != "shared" {
		t.Fatalf("mid-query source change mixed revisions: %+v", captured)
	}

	next, err := reader.Query(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if next.Pricing.Version != "sha256:new" || next.Total.Cost.Unpriced.UnknownModel != 2 || next.Total.Cost.Amount != nil || source.callCount() != 2 {
		t.Fatalf("next Query did not capture the replacement revision: %+v calls=%d", next, source.callCount())
	}
}

func TestQueryPreservesTurnCorrelationWhenRatesAreDeleted(t *testing.T) {
	pricedSource := reporttest.Prices(t, `{"mixed":{"id":"mixed","cost":{"input":1,"output":2,"cache_read":3,"cache_write":4}}}`, pricing.SnapshotStatus{Source: "fetched", Version: "sha256:1111111111111111111111111111111111111111111111111111111111111111"})
	deletedCacheReadSource := reporttest.Prices(t, `{"mixed":{"id":"mixed","cost":{"input":1,"output":2,"cache_write":4}}}`, pricing.SnapshotStatus{Source: "fetched", Version: "sha256:2222222222222222222222222222222222222222222222222222222222222222"})
	deletedOutputSource := reporttest.Prices(t, `{"mixed":{"id":"mixed","cost":{"input":1,"cache_read":3,"cache_write":4}}}`, pricing.SnapshotStatus{Source: "fetched", Version: "sha256:3333333333333333333333333333333333333333333333333333333333333333"})
	source := &mutablePricingSource{current: pricedSource}
	history := reporttest.History(
		turn("2026-09-01T01:00:00Z", "mixed", usage.OpenAIUsage{InputTokens: 10, OutputTokens: 2, CachedTokens: ptr(3), CacheWriteTokens: ptr(5)}),
		turn("2026-09-01T02:00:00Z", "mixed", usage.OpenAIUsage{InputTokens: 10, OutputTokens: 2, CachedTokens: ptr(3)}),
		turn("2026-09-02T01:00:00Z", "mixed", usage.OpenAIUsage{InputTokens: 10, OutputTokens: 2, CacheWriteTokens: ptr(5)}),
		anthropicTurn("2026-09-01T01:00:00Z", "mixed", usage.AnthropicUsage{InputTokens: 10, OutputTokens: 2, CacheReadInputTokens: ptr(3), CacheCreationInputTokens: ptr(5)}),
		anthropicTurn("2026-09-01T02:00:00Z", "mixed", usage.AnthropicUsage{InputTokens: 10, OutputTokens: 2, CacheReadInputTokens: ptr(3)}),
		anthropicTurn("2026-09-02T01:00:00Z", "mixed", usage.AnthropicUsage{InputTokens: 10, OutputTokens: 2, CacheCreationInputTokens: ptr(5)}),
	)
	reader := report.New(history, source)
	report.SetNowForTest(reader, time.Date(2026, 9, 4, 0, 0, 0, 0, time.UTC))
	q := selection()
	q.Protocol = "all"

	priced, err := reader.Query(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	wantMatch := report.PricingMatch{Status: report.PricingMatchMatched, Provider: "openai", Model: "mixed", Method: report.PricingMatchByExact}
	if len(priced.Rows) != 2 || len(priced.Models) != 1 || priced.Models[0].PricingMatch != wantMatch {
		t.Fatalf("report: %+v", priced)
	}
	assertCostEqual(t, priced.Total.Cost, report.Cost{Amount: amount(t, "0.000078"), PricedTurns: 2, Unpriced: report.UnpricedCoverage{MissingUsage: 4}})
	assertCostEqual(t, priced.Models[0].Cost, priced.Total.Cost)
	assertCostEqual(t, priced.Rows[0].Cost, report.Cost{Amount: amount(t, "0.000078"), PricedTurns: 2, Unpriced: report.UnpricedCoverage{MissingUsage: 2}})
	assertCostEqual(t, priced.Rows[1].Cost, report.Cost{Unpriced: report.UnpricedCoverage{MissingUsage: 2}})
	for _, tc := range []struct {
		source             pricing.Source
		first, second, all report.UnpricedCoverage
	}{
		{deletedCacheReadSource, report.UnpricedCoverage{MissingRate: 4}, report.UnpricedCoverage{MissingUsage: 2}, report.UnpricedCoverage{MissingRate: 4, MissingUsage: 2}},
		{deletedOutputSource, report.UnpricedCoverage{MissingRate: 4}, report.UnpricedCoverage{MissingRate: 2}, report.UnpricedCoverage{MissingRate: 6}},
	} {
		source.set(tc.source)
		deleted, err := reader.Query(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		assertCostEqual(t, deleted.Rows[0].Cost, report.Cost{Unpriced: tc.first})
		assertCostEqual(t, deleted.Rows[1].Cost, report.Cost{Unpriced: tc.second})
		assertCostEqual(t, deleted.Total.Cost, report.Cost{Unpriced: tc.all})
		assertCostEqual(t, deleted.Models[0].Cost, deleted.Total.Cost)
		if deleted.Models[0].PricingMatch != wantMatch || !reflect.DeepEqual(deleted.Total.ByProtocol, priced.Total.ByProtocol) || !reflect.DeepEqual(deleted.Total.Usage, priced.Total.Usage) {
			t.Fatalf("rate deletion changed counts: %+v", deleted)
		}
	}
	if priced.Total.Cost.Amount.String() != "0.000078" {
		t.Fatal("prior report mutated")
	}
}

func TestQueryDistinguishesEmptyAndAllUnpriceableCostAmounts(t *testing.T) {
	source := reporttest.Prices(t, `{"known-unpriced":{"id":"known-unpriced"}}`, pricing.SnapshotStatus{Source: "fallback", Version: "sha256:unpriced"})
	history := reporttest.History(turn("2026-09-01T01:00:00Z", "known-unpriced", usage.OpenAIUsage{InputTokens: 1, OutputTokens: 2}))
	reader := report.New(history, source)

	nonempty, err := reader.Query(context.Background(), selection())
	if err != nil {
		t.Fatal(err)
	}
	if nonempty.Total.Turns != 1 || nonempty.Total.Cost.Amount != nil || nonempty.Total.Cost.PricedTurns != 0 || nonempty.Total.Cost.Unpriced != (report.UnpricedCoverage{MissingRate: 1}) {
		t.Fatalf("all-unpriceable total = %+v", nonempty.Total)
	}
	missing := "not-present"
	q := selection()
	q.Model = &missing
	empty, err := reader.Query(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if empty.Total.Turns != 0 || empty.Total.Cost.Amount == nil || empty.Total.Cost.Amount.String() != "0" || empty.Total.Cost.PricedTurns != 0 || empty.Total.Cost.Unpriced != (report.UnpricedCoverage{}) || len(empty.Rows) != 0 || len(empty.Models) != 0 {
		t.Fatalf("empty cost total = %+v", empty)
	}
}

func TestQueryAcceptsActualMatcherRetentionWithinSharedLimit(t *testing.T) {
	// Synthetic resource fixture: 180 distinct undated 1,000-byte models retain
	// 181,080 source identity bytes and 722,880 matcher key bytes. Their literal
	// 903,960-byte total is below the public 1 MiB request-wide limit.
	source := reporttest.PricesRaw(t, string(selectedPricingArtifact(180, 1_000)), pricing.SnapshotStatus{Source: "fetched", Version: "sha256:actual-matcher-retention"})
	got, err := report.New(reporttest.History(), source).Query(context.Background(), selection())
	if err != nil {
		t.Fatalf("in-budget empty Query: %v", err)
	}
	if got.Total.Turns != 0 || got.Total.Cost.Amount == nil || got.Total.Cost.Amount.String() != "0" {
		t.Fatalf("in-budget empty report = %+v", got)
	}
}

func TestQuerySharesIdentityRetentionAcrossSourceIndexMemoAndProtocols(t *testing.T) {
	source := reporttest.Prices(t, `{"model":{"id":"model","cost":{"input":1,"output":1}}}`, pricing.SnapshotStatus{Source: "fallback", Version: "sha256:budget"})
	zero := int64(0)
	history := reporttest.History(
		anthropicTurn("2026-09-01T01:00:00Z", "model", usage.AnthropicUsage{InputTokens: 1, OutputTokens: 1, CacheReadInputTokens: &zero, CacheCreationInputTokens: &zero}),
		turn("2026-09-01T02:00:00Z", "model", usage.OpenAIUsage{InputTokens: 1, OutputTokens: 1, CachedTokens: &zero, CacheWriteTokens: &zero}),
	)
	q := selection()
	q.Protocol = "all"

	for _, tc := range []struct {
		name  string
		limit int
	}{{"source projection", 10}, {"matcher index", 46}, {"memoized Reported model", 51}} {
		t.Run(tc.name, func(t *testing.T) {
			tooSmall := report.NewReadLimitsForTest(history, source, report.MaxRows, report.MaxGroups, tc.limit)
			failed, err := tooSmall.Query(context.Background(), q)
			var failure *report.Error
			if !errors.As(err, &failure) || failure.Code != report.TooLarge || !reflect.DeepEqual(failed, report.Report{}) {
				t.Fatalf("%d-byte shared retention result = %+v, %v", tc.limit, failed, err)
			}
		})
	}

	exact := report.NewReadLimitsForTest(history, source, report.MaxRows, report.MaxGroups, 52)
	got, err := exact.Query(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if got.Total.Turns != 2 || len(got.Models) != 1 || got.Models[0].Model != "model" || got.Total.Cost.PricedTurns != 2 {
		t.Fatalf("exact shared retention report = %+v", got)
	}
}

func TestQueryRejectsEntireReportOnPricingOverflow(t *testing.T) {
	// Accepted rates and the row cap keep real reports below the 128-digit
	// decimal limit. Inject the arithmetic error at the pricing boundary.
	source := pricingSourceFunc(func(context.Context, pricing.ProjectionLimit) (*pricing.Snapshot, pricing.SnapshotStatus, error) {
		return nil, pricing.SnapshotStatus{}, pricing.ErrOverflow
	})
	for _, q := range []report.Query{selection(), {Protocol: "all", Timezone: "UTC"}} {
		got, err := report.New(reporttest.History(), source).Query(t.Context(), q)
		var failure *report.Error
		if !errors.As(err, &failure) || failure.Code != report.Overflow || !reflect.DeepEqual(got, report.Report{}) {
			t.Fatalf("pricing overflow: report = %+v, error = %v; want no report and aggregation_overflow", got, err)
		}
	}
}

func TestQueryDefersCaptureFailureUntilValidationButCancellationRemainsAuthoritative(t *testing.T) {
	history := reporttest.History()
	private := errors.New("private pricing failure")

	t.Run("invalid calendar wins over capture failure", func(t *testing.T) {
		calls := 0
		source := pricingSourceFunc(func(context.Context, pricing.ProjectionLimit) (*pricing.Snapshot, pricing.SnapshotStatus, error) {
			calls++
			return nil, pricing.SnapshotStatus{}, private
		})
		q := selection()
		q.Since = "2026-02-30"
		got, err := report.New(history, source).Query(context.Background(), q)
		var failure *report.Error
		if calls != 1 || !errors.As(err, &failure) || failure.Code != report.InvalidQuery || !reflect.DeepEqual(got, report.Report{}) || strings.Contains(err.Error(), "private") {
			t.Fatalf("invalid-calendar precedence calls=%d report=%+v error=%v", calls, got, err)
		}
	})

	t.Run("context cancellation wins over invalid calendar", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		source := pricingSourceFunc(func(context.Context, pricing.ProjectionLimit) (*pricing.Snapshot, pricing.SnapshotStatus, error) {
			calls++
			cancel()
			return nil, pricing.SnapshotStatus{}, private
		})
		q := selection()
		q.Since = "2026-02-30"
		got, err := report.New(history, source).Query(ctx, q)
		var failure *report.Error
		if calls != 1 || !errors.Is(err, context.Canceled) || !errors.As(err, &failure) || failure.Code != report.Unavailable || !reflect.DeepEqual(got, report.Report{}) {
			t.Fatalf("cancellation precedence calls=%d report=%+v error=%v", calls, got, err)
		}
	})
}

func TestQuerySafelyTranslatesSourceFailureAndProjectionCancellation(t *testing.T) {
	history := reporttest.History()
	private := errors.New(`interpret /private/prices.json: {"api_key":"secret"}`)
	failed, err := report.New(history, pricingSourceFunc(func(context.Context, pricing.ProjectionLimit) (*pricing.Snapshot, pricing.SnapshotStatus, error) {
		return nil, pricing.SnapshotStatus{}, private
	})).Query(context.Background(), selection())
	var failure *report.Error
	if !errors.As(err, &failure) || failure.Code != report.Unavailable || !reflect.DeepEqual(failed, report.Report{}) || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "api_key") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("unsafe source failure translation: report=%+v error=%v", failed, err)
	}

	fixed := reporttest.Prices(t, `{"model":{"id":"model","cost":{"input":1,"output":1}}}`, pricing.SnapshotStatus{Source: "fallback", Version: "sha256:cancel"})
	ctx, cancel := context.WithCancel(context.Background())
	cancelDuringProjection := pricingSourceFunc(func(ctx context.Context, limit pricing.ProjectionLimit) (*pricing.Snapshot, pricing.SnapshotStatus, error) {
		snapshot, status, err := fixed.Current(ctx, limit)
		cancel()
		return snapshot, status, err
	})
	canceled, err := report.New(history, cancelDuringProjection).Query(ctx, selection())
	if !errors.Is(err, context.Canceled) || !errors.As(err, &failure) || failure.Code != report.Unavailable || !reflect.DeepEqual(canceled, report.Report{}) {
		t.Fatalf("projection cancellation = %+v, %v", canceled, err)
	}
}
