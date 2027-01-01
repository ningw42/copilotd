package report_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/reporttest"
)

func anthropicTurn(date, model string, counts usage.AnthropicUsage) usage.Turn {
	t := turn(date, model, usage.OpenAIUsage{})
	t.Usage = counts
	return t
}

func TestQueryDistinguishesSelectedEmptyAndUnselectedNativeSections(t *testing.T) {
	history := reporttest.History(turn("2026-09-01T00:00:00Z", "only-openai", usage.OpenAIUsage{InputTokens: 7, OutputTokens: 2}))
	for _, surface := range []string{"anthropic", "openai", "all", ""} {
		q := selection()
		q.Surface = surface
		got, err := newReporter(t, history).Query(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if surface == "openai" {
			if got.Anthropic != nil {
				t.Fatal("unselected Anthropic section invented")
			}
		} else {
			a := got.Anthropic
			if a == nil || a.Rows == nil || a.Models == nil || len(a.Rows) != 0 || len(a.Models) != 0 || a.Total.Turns != 0 || len(a.Total.Usage) != 7 {
				t.Fatalf("empty section: %+v", a)
			}
			for name, m := range a.Total.Usage {
				if m.ReportedTurns != 0 {
					t.Fatalf("empty coverage: %s %+v", name, m)
				}
				if name == "input_tokens" || name == "output_tokens" {
					if m.Sum == nil || *m.Sum != 0 {
						t.Fatalf("empty required sum: %s %+v", name, m)
					}
				} else if m.Sum != nil {
					t.Fatalf("invented optional zero: %s %+v", name, m)
				}
			}
		}
		if surface == "anthropic" {
			if got.OpenAI != nil {
				t.Fatal("unselected OpenAI section invented")
			}
		} else if got.OpenAI == nil || got.OpenAI.Total.Turns != 1 {
			t.Fatalf("selected OpenAI history: %+v", got.OpenAI)
		}
	}
}

func TestQuerySharesRetainedModelIdentityAcrossNativeSections(t *testing.T) {
	model := strings.Repeat("m", 600000)
	history := reporttest.History(
		anthropicTurn("2026-09-01T00:00:00Z", model, usage.AnthropicUsage{InputTokens: 12}),
		anthropicTurn("2026-09-02T00:00:00Z", model, usage.AnthropicUsage{InputTokens: 10}),
		turn("2026-09-01T00:00:00Z", model, usage.OpenAIUsage{InputTokens: 8012}))
	q := selection()
	q.Surface = "all"
	got, err := newReporter(t, history).Query(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if got.Anthropic.Total.Turns != 2 || *got.Anthropic.Total.Usage["input_tokens"].Sum != 22 || len(got.Anthropic.Rows) != 2 || got.OpenAI.Total.Turns != 1 || *got.OpenAI.Total.Usage["input_tokens"].Sum != 8012 || got.Anthropic.Models[0].Model != model || got.OpenAI.Models[0].Model != model {
		t.Fatal("shared exact model identity did not retain independent native groups")
	}
}

func TestQueryDailyAnthropicNativeCounts(t *testing.T) {
	history := reporttest.History(anthropicTurn("2026-09-01T00:00:00Z", "Claude", usage.AnthropicUsage{
		InputTokens: 12, OutputTokens: 9, CacheCreationInputTokens: ptr(2000), CacheReadInputTokens: ptr(6000),
		Ephemeral5mInputTokens: ptr(750), Ephemeral1hInputTokens: ptr(1250), ThinkingTokens: ptr(4),
	}))
	q := selection()
	q.Surface = "anthropic"
	got, err := newReporter(t, history).Query(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	want := report.Total{Turns: 1, Cost: report.Cost{Unpriced: report.UnpricedCoverage{UnknownModel: 1}}, Usage: map[string]report.Metric{
		"input_tokens": {Sum: ptr(12), ReportedTurns: 1}, "output_tokens": {Sum: ptr(9), ReportedTurns: 1},
		"cache_creation_input_tokens": {Sum: ptr(2000), ReportedTurns: 1}, "cache_read_input_tokens": {Sum: ptr(6000), ReportedTurns: 1},
		"ephemeral_5m_input_tokens": {Sum: ptr(750), ReportedTurns: 1}, "ephemeral_1h_input_tokens": {Sum: ptr(1250), ReportedTurns: 1},
		"thinking_tokens": {Sum: ptr(4), ReportedTurns: 1},
	}}
	s := got.Anthropic
	if got.Surface != "anthropic" || got.OpenAI != nil || s == nil || len(s.Rows) != 1 || len(s.Models) != 1 {
		t.Fatalf("selected section: %+v", got)
	}
	if s.Rows[0].BucketStart != "2026-09-01" || s.Rows[0].Model != "Claude" || s.Models[0].Model != "Claude" ||
		!reflect.DeepEqual(s.Total, want) || !reflect.DeepEqual(s.Rows[0].Total, want) || !reflect.DeepEqual(s.Models[0].Total, want) {
		t.Fatalf("native counts must stay independent, not normalized: %+v", s)
	}
}
