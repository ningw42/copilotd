package report_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/reporttest"
)

func ptr(n int64) *int64 { return &n }
func selection() report.Query {
	return report.Query{Protocol: "responses", Period: "day", Timezone: "UTC", Since: "2026-09-01", Until: "2026-09-03"}
}
func turn(date, model string, counts usage.Usage) usage.Turn {
	at, err := time.Parse(time.RFC3339, date)
	if err != nil {
		panic(err)
	}
	return usage.Turn{At: at, Model: model, Transport: usage.TransportBuffered, Usage: counts}
}

type historyFunc func(context.Context, report.HistoryScan, func(report.StoredTurn) error) error

func (f historyFunc) Scan(ctx context.Context, scan report.HistoryScan, visit func(report.StoredTurn) error) error {
	return f(ctx, scan, visit)
}

func afterTurn(history report.HistoryReader, n int, notify func()) report.HistoryReader {
	return historyFunc(func(ctx context.Context, scan report.HistoryScan, visit func(report.StoredTurn) error) error {
		count := 0
		return history.Scan(ctx, scan, func(turn report.StoredTurn) error {
			if err := visit(turn); err != nil {
				return err
			}
			count++
			if count == n {
				notify()
			}
			return nil
		})
	})
}

func TestQueryEnforcesWholeReportResourceLimits(t *testing.T) {
	for _, tc := range []struct {
		name                                      string
		maxRows, maxGroups, maxDistinctModelBytes int
		models                                    []string
	}{
		{"groups", report.MaxRows, 10, report.MaxDistinctModelBytes, strings.Fields("a b c d e f g h i j k")},
		{"distinct model bytes", report.MaxRows, report.MaxGroups, 10, []string{"aaaaaa", "bbbbbb"}},
		{"examined Turns", 10, report.MaxGroups, report.MaxDistinctModelBytes, strings.Fields("x x x x x x x x x x x")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var turns []usage.Turn
			for _, model := range tc.models {
				turns = append(turns, turn("2026-09-01T00:00:00Z", model, usage.ResponsesUsage{}))
			}
			source := reporttest.EmptyPrices(t)
			limited := func(history report.HistoryReader) *report.Reporter {
				return report.NewReadLimitsForTest(history, source, tc.maxRows, tc.maxGroups, tc.maxDistinctModelBytes)
			}
			got, err := limited(reporttest.History(turns...)).Query(t.Context(), selection())
			var failure *report.Error
			if !errors.As(err, &failure) || failure.Code != report.TooLarge || got.SchemaVersion != 0 {
				t.Fatalf("resource limit: report=%+v error=%v", got, err)
			}
			// Each Protocol fits alone; the combined query must still fail atomically.
			cutoff := len(turns) / 2
			for i := range cutoff {
				turns[i].Usage = usage.MessagesUsage{}
			}
			history := reporttest.History(turns...)
			reader := limited(history)
			q := selection()
			q.Protocol = "messages"
			messages, err := reader.Query(context.Background(), q)
			if err != nil || messages.Total.Turns != int64(cutoff) {
				t.Fatalf("Messages alone should fit: %+v %v", messages, err)
			}
			q.Protocol = "responses"
			responses, err := reader.Query(context.Background(), q)
			if err != nil || responses.Total.Turns != int64(len(turns)-cutoff) {
				t.Fatalf("Responses alone should fit: %+v %v", responses, err)
			}
			q.Protocol = "all"
			got, err = reader.Query(context.Background(), q)
			if !errors.As(err, &failure) || failure.Code != report.TooLarge || got.SchemaVersion != 0 {
				t.Fatalf("request-wide limit: report=%+v error=%v", got, err)
			}
			if tc.name == "examined Turns" {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				interrupted := limited(afterTurn(history, cutoff+1, cancel))
				got, err = interrupted.Query(ctx, q)
				if !errors.Is(err, context.Canceled) || !errors.As(err, &failure) || failure.Code != report.Unavailable || got.SchemaVersion != 0 {
					t.Fatalf("interrupted scan returned partial report: %+v %v", got, err)
				}
			}
		})
	}
}

func TestQueryLimitsExaminedTurnsBeforeDecoding(t *testing.T) {
	first := turn("2026-09-01T00:00:00Z", "good", usage.ResponsesUsage{})
	bad := turn("2026-09-01T00:00:01Z", "bad", usage.ResponsesUsage{InputTokens: -1})
	source := reporttest.EmptyPrices(t)
	reader := report.NewReadLimitsForTest(reporttest.History(first, bad), source, 1, report.MaxGroups, report.MaxDistinctModelBytes)
	got, err := reader.Query(t.Context(), selection())
	var failure *report.Error
	if !errors.As(err, &failure) || failure.Code != report.TooLarge || got.SchemaVersion != 0 {
		t.Fatalf("malformed first over-budget row: report=%+v error=%v", got, err)
	}
}

func TestQueryRejectsUnsupportedSelectionsBeforeScanningHistory(t *testing.T) {
	history := reporttest.UnexpectedHistory{T: t}
	for _, change := range []func(*report.Query){
		func(q *report.Query) { q.Protocol = "invalid" },
		func(q *report.Query) { q.Period = "fortnight" }, func(q *report.Query) { q.Timezone = "NoSuch/Zone" },
		func(q *report.Query) { q.Timezone = "" }, func(q *report.Query) { q.Since = "2026-9-01" },
		func(q *report.Query) { q.Since = "2026-02-30" }, func(q *report.Query) { q.Until = q.Since },
		func(q *report.Query) { q.Since = "1969-12-31" }, func(q *report.Query) { q.Until = "9999-01-02" },
		func(q *report.Query) { q.Until = "2026-09-31" },
		func(q *report.Query) { v := ""; q.Model = &v },
		func(q *report.Query) { v := "invalid\xff"; q.Model = &v },
	} {
		q := selection()
		change(&q)
		_, err := newReporter(t, history).Query(context.Background(), q)
		var failure *report.Error
		if !errors.As(err, &failure) || failure.Code != report.InvalidQuery {
			t.Errorf("query %+v: %v, want typed invalid_query", q, err)
		}
	}
	q := selection()
	q.Since = "1970-01-01"
	q.Until = "1981-01-01"
	_, err := newReporter(t, history).Query(context.Background(), q)
	var failure *report.Error
	if !errors.As(err, &failure) || failure.Code != report.TooLarge {
		t.Fatalf("calendar limit: %v", err)
	}
}

func TestQueryDailyResponsesNativeCounts(t *testing.T) {
	sse := turn("2026-09-01T12:00:00Z", "z", usage.ResponsesUsage{InputTokens: 10, OutputTokens: 3, CacheWriteTokens: ptr(0)})
	sse.Transport = usage.TransportSSE
	requested := "not-the-reported-model"
	sse.RequestedModel = &requested
	websocket := turn("2026-09-02T23:59:59Z", "A", usage.ResponsesUsage{InputTokens: 9007199254740993, OutputTokens: 1})
	websocket.Transport = usage.TransportWebSocket
	history := reporttest.History(
		turn("2026-09-01T00:00:00Z", "z", usage.ResponsesUsage{InputTokens: 8012, OutputTokens: 9, CachedTokens: ptr(6000), CacheWriteTokens: ptr(2000), ReasoningTokens: ptr(4), TotalTokens: ptr(8021)}),
		sse, websocket,
		turn("2026-09-03T00:00:00Z", "excluded", usage.ResponsesUsage{InputTokens: 1, OutputTokens: 1}))
	got, err := newReporter(t, history).Query(context.Background(), selection())
	if err != nil {
		t.Fatal(err)
	}
	if got.SchemaVersion != 2 || got.Protocol != "responses" || got.Timezone != "UTC" || got.Scope != "configured_database" || got.Collection != "best_effort" || len(got.Buckets) != 2 {
		t.Fatalf("metadata: %+v", got)
	}
	if len(got.Rows) != 2 || len(got.Models) != 2 || got.Models[0].Model != "A" || got.Models[1].Model != "z" || got.Rows[0].BucketStart != "2026-09-01" {
		t.Fatalf("rows: %+v", got)
	}
	if got.Total.Turns != 3 || *got.Total.Usage.Input.Sum != 9007199254749015 || *got.Total.Usage.Output.Sum != 13 {
		t.Fatalf("total: %+v", got.Total)
	}
	want := map[string]report.Count{"input_tokens": {Sum: ptr(8022), CoveredTurns: 2}, "output_tokens": {Sum: ptr(12), CoveredTurns: 2}, "cached_tokens": {Sum: ptr(6000), CoveredTurns: 1}, "cache_write_tokens": {Sum: ptr(2000), CoveredTurns: 2}, "reasoning_tokens": {Sum: ptr(4), CoveredTurns: 1}, "total_tokens": {Sum: ptr(8021), CoveredTurns: 1}}
	for name, m := range want {
		g := got.Rows[0].ByProtocol["responses"].Usage[name]
		if g.Sum == nil || *g.Sum != *m.Sum || g.CoveredTurns != m.CoveredTurns {
			t.Errorf("%s: %+v want %+v", name, g, m)
		}
	}
	if got.Rows[1].ByProtocol["responses"].Usage["cached_tokens"].Sum != nil || got.Rows[1].ByProtocol["responses"].Usage["cached_tokens"].CoveredTurns != 0 {
		t.Fatal("absent metric repaired")
	}
}

func TestQueryEmptyFutureBucketMetadata(t *testing.T) {
	q := selection()
	q.Since = "9998-12-31"
	q.Until = "9999-01-01"
	result, err := newReporter(t, reporttest.History()).Query(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Buckets) != 1 || result.Buckets[0].InProgress || result.Buckets[0].RangePartial || result.Buckets[0].UntilDate != "9999-01-01" || result.Rows == nil || result.Models == nil {
		t.Fatalf("future empty report: %+v", result)
	}
	if result.WindowEnd != time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC) {
		t.Fatal("future date overflow")
	}
}
