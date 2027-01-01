package report_test

import (
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/pricing"
	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/reporttest"
)

func TestUnifiedQueryAccountsBeforeMergingProtocols(t *testing.T) {
	source := reporttest.PricesRaw(t, `{
  "openai":{"id":"openai","models":{}},"google":{"id":"google","models":{}},
  "anthropic":{"id":"anthropic","models":{}},
  "xai":{"id":"xai","models":{"grok":{"id":"grok","cost":{"input":4,"output":7,"cache_read":1}}}}
 }`, pricing.SnapshotStatus{Source: "fallback"})
	message := anthropicTurn("2026-09-01T01:00:00Z", "grok", usage.MessagesUsage{
		InputTokens: 10, OutputTokens: 5, CacheReadInputTokens: ptr(3), CacheCreationInputTokens: ptr(0), ThinkingTokens: ptr(2),
	})
	response := turn("2026-09-01T02:00:00Z", "grok", usage.ResponsesUsage{
		InputTokens: 20, OutputTokens: 10, CachedTokens: ptr(4), CacheWriteTokens: ptr(0), ReasoningTokens: ptr(6), TotalTokens: ptr(31),
	})
	response.Transport = usage.TransportWebSocket
	response.Evidence.ServiceTier = new("priority")
	partial := anthropicTurn("2026-09-01T03:00:00Z", "grok", usage.MessagesUsage{InputTokens: 7, OutputTokens: 1})
	partial.Transport = usage.TransportSSE
	q := report.Query{Timezone: "UTC", Since: "2026-09-01", Until: "2026-09-02", Protocol: "all"}
	got, err := report.New(reporttest.History(response, partial, message), source).Query(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	if got.SchemaVersion != 2 || got.Surface != "" || got.Protocol != "all" || got.Anthropic != nil || got.OpenAI != nil || len(got.Rows) != 1 || len(got.Models) != 1 || got.Rows[0].BucketStart != "2026-09-01" || got.Rows[0].Model != "grok" || got.Models[0].PricingMatch.Provider != "xai" {
		t.Fatalf("unexpected grouping: %+v", got)
	}
	want := report.ComparableUsage{
		Input: report.Count{Sum: ptr(33), CoveredTurns: 2}, Output: report.Count{Sum: ptr(16), CoveredTurns: 3},
		CacheRead: report.Count{Sum: ptr(7), CoveredTurns: 2}, CacheWrite: report.Count{Sum: ptr(0), CoveredTurns: 2},
		UncachedInput: report.Count{Sum: ptr(33), CoveredTurns: 3},
	}
	for _, a := range []report.Aggregate{got.Rows[0].Aggregate, *got.Buckets[0].Total, got.Models[0].Aggregate, got.Total} {
		if a.Turns != 3 || !reflect.DeepEqual(a.Usage, want) {
			t.Fatalf("comparable usage: %+v", a)
		}
		// xAI: (10*4+5*7+3) + (16*4+10*7+4) = 216 millionths. No cache-write rate.
		assertCostEqual(t, a.Cost, report.Cost{Amount: amount(t, "0.000216"), PricedTurns: 2, Unpriced: report.UnpricedCoverage{MissingUsage: 1}})
		m, r := a.ByProtocol["messages"], a.ByProtocol["responses"]
		if m.Turns != 2 || r.Turns != 1 || len(m.Usage) != 7 || len(r.Usage) != 6 || *m.Usage["input_tokens"].Sum != 17 || *m.Usage["thinking_tokens"].Sum != 2 || m.Usage["thinking_tokens"].CoveredTurns != 1 || m.Usage["ephemeral_1h_input_tokens"].Sum != nil || *r.Usage["reasoning_tokens"].Sum != 6 || *r.Usage["total_tokens"].Sum != 31 {
			t.Fatalf("native usage: %+v %+v", m, r)
		}
		if !reflect.DeepEqual(a.Transports, []report.TransportTotal{{Protocol: "messages", Transport: "buffered", Turns: 1}, {Protocol: "messages", Transport: "sse", Turns: 1}, {Protocol: "responses", Transport: "websocket", Turns: 1}}) {
			t.Fatalf("mix: %+v", a.Transports)
		}
	}
}

func TestUnifiedPeriodsAndModelsKeepUnknownCountsDistinctFromZero(t *testing.T) {
	history := reporttest.History(
		turn("2026-09-01T02:00:00Z", "m", usage.ResponsesUsage{InputTokens: 5, CachedTokens: ptr(4), CacheWriteTokens: ptr(2)}),
		turn("2026-09-01T01:00:00Z", "m-fast", usage.ResponsesUsage{InputTokens: 2, CachedTokens: ptr(0)}),
		anthropicTurn("2026-09-02T01:00:00Z", "m", usage.MessagesUsage{InputTokens: 3, CacheReadInputTokens: ptr(0), CacheCreationInputTokens: ptr(1), Ephemeral5mInputTokens: ptr(1)}),
	)
	source := reporttest.Prices(t, `{"m":{"id":"m","cost":{"input":1,"output":2,"cache_read":2,"cache_write":3}}}`, pricing.SnapshotStatus{})
	reader := report.New(history, source)
	q := report.Query{Timezone: "UTC", Since: "2026-09-01", Until: "2026-09-04", Protocol: "all"}
	got, err := reader.Query(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Rows) != 3 || len(got.Models) != 2 || got.Rows[0].Model != "m" || got.Rows[1].Model != "m-fast" || got.Rows[2].BucketStart != "2026-09-02" || got.Models[1].PricingMatch.Model != "m" {
		t.Fatalf("Reported models collapsed or out of order: %+v", got)
	}
	day1, day2 := got.Buckets[0].Total, got.Buckets[1].Total
	if day1.Turns != 2 || *day1.Usage.Input.Sum != 7 || day1.Usage.UncachedInput.Sum != nil || day1.Usage.UncachedInput.CoveredTurns != 0 || day1.Transports[0].Turns != 2 || day2.Turns != 1 || *day2.Usage.Input.Sum != 4 || *day2.ByProtocol["messages"].Usage["ephemeral_5m_input_tokens"].Sum != 1 {
		t.Fatalf("period totals: %+v %+v", day1, day2)
	}
	assertCostEqual(t, day1.Cost, report.Cost{Unpriced: report.UnpricedCoverage{MissingUsage: 1, InconsistentUsage: 1}})
	if got.Models[0].Turns != 2 || *got.Models[0].Usage.Input.Sum != 9 || got.Total.Turns != 3 || *got.Total.Usage.Input.Sum != 11 || *got.Total.Usage.UncachedInput.Sum != 3 || got.Total.Usage.UncachedInput.CoveredTurns != 1 {
		t.Fatalf("range totals: %+v %+v", got.Models, got.Total)
	}
	assertCostEqual(t, got.Total.Cost, report.Cost{Amount: amount(t, "0.000006"), PricedTurns: 1, Unpriced: day1.Cost.Unpriced})
	q.Protocol, q.Model = "messages", new("m-fast")
	empty, err := reader.Query(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []*report.Aggregate{got.Buckets[2].Total, &empty.Total} {
		if a.Turns != 0 || a.Transports == nil || len(a.Transports) != 0 || a.ByProtocol == nil || len(a.ByProtocol) != 0 {
			t.Fatalf("empty: %+v", a)
		}
		assertCostEqual(t, a.Cost, report.Cost{Amount: amount(t, "0")})
		for _, c := range []report.Count{a.Usage.Input, a.Usage.Output, a.Usage.CacheWrite, a.Usage.CacheRead, a.Usage.UncachedInput} {
			if c.Sum == nil || *c.Sum != 0 || c.CoveredTurns != 0 {
				t.Fatalf("empty count: %+v", c)
			}
		}
	}
}

func TestUnifiedOverflowRejectsEntireReport(t *testing.T) {
	const first, second = "2026-09-01T01:00:00Z", "2026-09-02T01:00:00Z"
	for name, history := range map[string]report.HistoryReader{
		"complete input over int64":  reporttest.History(anthropicTurn(first, "m", usage.MessagesUsage{InputTokens: math.MaxInt64, CacheCreationInputTokens: ptr(0), CacheReadInputTokens: ptr(1)})),
		"complete input over uint64": reporttest.History(anthropicTurn(first, "m", usage.MessagesUsage{InputTokens: math.MaxInt64, CacheCreationInputTokens: ptr(2), CacheReadInputTokens: ptr(math.MaxInt64)})),
		"cross protocol range":       reporttest.History(turn(first, "a", usage.ResponsesUsage{OutputTokens: math.MaxInt64}), anthropicTurn(second, "b", usage.MessagesUsage{OutputTokens: 1})),
		"native only":                reporttest.History(turn(first, "a", usage.ResponsesUsage{TotalTokens: ptr(math.MaxInt64)}), turn(second, "a", usage.ResponsesUsage{TotalTokens: ptr(1)})),
	} {
		t.Run(name, func(t *testing.T) {
			got, err := newReporter(t, history).Query(t.Context(), report.Query{Timezone: "UTC", Since: "2026-09-01", Until: "2026-09-03", Protocol: "all"})
			var failure *report.Error
			if !errors.As(err, &failure) || failure.Code != report.Overflow || !reflect.DeepEqual(got, report.Report{}) {
				t.Fatalf("result=%+v, err=%v", got, err)
			}
		})
	}
}

func TestUnifiedQueryBoundsGroupsAndTransportMix(t *testing.T) {
	const at = "2026-09-01T01:00:00Z"
	q := report.Query{Protocol: "all", Timezone: "UTC", Since: "2026-09-01", Until: "2026-09-03"}
	m := anthropicTurn(at, "m", usage.MessagesUsage{})
	r := turn(at, "m", usage.ResponsesUsage{})
	query := func(turns ...usage.Turn) (report.Report, error) {
		return report.NewReadLimitsForTest(reporttest.History(turns...), reporttest.EmptyPrices(t), 3, 1, 1).Query(t.Context(), q)
	}
	if got, err := query(m, r); err != nil || len(got.Rows) != 1 {
		t.Fatalf("same group: %+v %v", got, err)
	}
	next := turn("2026-09-02T01:00:00Z", "m", usage.ResponsesUsage{})
	var failure *report.Error
	if _, err := query(m, r, next); !errors.As(err, &failure) || failure.Code != report.TooLarge {
		t.Fatalf("second group: %v", err)
	}
	q.Protocol = "messages"
	if got, err := query(m, r, next); err != nil || got.Total.Turns != 1 || got.Total.ByProtocol["responses"] != nil {
		t.Fatalf("filtered groups: %+v %v", got, err)
	}
	for _, transport := range []usage.Transport{usage.TransportWebSocket, "unknown"} {
		m.Transport = transport
		if _, err := query(m); !errors.As(err, &failure) || failure.Code != report.Unavailable {
			t.Fatalf("invalid Messages transport %q: %v", transport, err)
		}
	}
}

func TestUnifiedValuesEachTurnAcrossFallBack(t *testing.T) {
	// Both instants are 01:30 in New York. Complete input is exactly on
	// the context threshold for Messages and one above it for Responses.
	source := reporttest.Prices(t, `{"gpt":{"id":"gpt","cost":{
  "input":1,"output":2,"cache_read":1,"cache_write":1,
  "tiers":[{"input":2,"output":4,"cache_read":2,"cache_write":2,"tier":{"type":"context","size":100}}]
 },"experimental":{"modes":{"fast":{"cost":{"input":3,"output":6,"cache_read":3,"cache_write":3}}}}}}`, pricing.SnapshotStatus{})
	m := anthropicTurn("2026-11-01T05:30:00Z", "gpt", usage.MessagesUsage{InputTokens: 90, CacheReadInputTokens: ptr(10), CacheCreationInputTokens: ptr(0)})
	r := turn("2026-11-01T06:30:00Z", "gpt", usage.ResponsesUsage{InputTokens: 101, CachedTokens: ptr(1), CacheWriteTokens: ptr(0)})
	r.Evidence.ServiceTier = new("PRIORITY")
	got, err := report.New(reporttest.History(m, r), source).Query(t.Context(), report.Query{Protocol: "all", Timezone: "America/New_York", Since: "2026-11-01", Until: "2026-11-02"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Rows) != 1 || got.WindowEnd.Sub(got.WindowStart) != 25*time.Hour || *got.Rows[0].Usage.Input.Sum != 201 || *got.Rows[0].Usage.UncachedInput.Sum != 190 {
		t.Fatalf("fall-back row: %+v", got)
	}
	// 100 at normal base plus 101 at the derived Fast context rate (3 × 2 / 1).
	assertCostEqual(t, got.Total.Cost, report.Cost{Amount: amount(t, "0.000706"), PricedTurns: 2})
}

func TestUnifiedGroupsInterleavedModelsAcrossPeriods(t *testing.T) {
	const first = "2026-09-01T01:00:00Z"
	const second = "2026-09-02T01:00:00Z"
	history := reporttest.History(
		turn(first, "b", usage.ResponsesUsage{OutputTokens: 1}),
		turn(first, "a", usage.ResponsesUsage{OutputTokens: 2}),
		anthropicTurn(first, "b", usage.MessagesUsage{OutputTokens: 4}),
		turn(second, "a", usage.ResponsesUsage{OutputTokens: 8}),
		turn(second, "b", usage.ResponsesUsage{OutputTokens: 16}),
		anthropicTurn(second, "a", usage.MessagesUsage{OutputTokens: 32}),
	)
	reader := report.NewReadLimitsForTest(history, reporttest.EmptyPrices(t), 6, 4, 2)
	got, err := reader.Query(t.Context(), report.Query{Protocol: "all", Timezone: "UTC", Since: "2026-09-01", Until: "2026-09-03"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Rows) != 4 || len(got.Models) != 2 || *got.Models[0].Usage.Output.Sum != 42 || *got.Models[1].Usage.Output.Sum != 21 {
		t.Fatalf("groups: %+v", got)
	}
	for i, want := range []int64{2, 5, 40, 16} {
		if row := got.Rows[i]; *row.Usage.Output.Sum != want {
			t.Fatalf("row %d %s %s: output=%d, want %d", i, row.BucketStart, row.Model, *row.Usage.Output.Sum, want)
		}
	}
}
