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

func TestQueryDefaultsToAllProtocols(t *testing.T) {
	got, err := newReporter(t, reporttest.History()).Query(t.Context(), report.Query{Timezone: "UTC"})
	if err != nil || got.SchemaVersion != 2 || got.Protocol != report.AllProtocols || len(got.Total.ByProtocol) != 0 || *got.Total.Usage.Input.Sum != 0 {
		t.Fatalf("empty default: %+v, %v", got, err)
	}
}

func TestQuerySharesRetainedModelIdentityAcrossNativeSections(t *testing.T) {
	model := strings.Repeat("m", 600000)
	history := reporttest.History(
		anthropicTurn("2026-09-01T00:00:00Z", model, usage.AnthropicUsage{InputTokens: 12}),
		anthropicTurn("2026-09-02T00:00:00Z", model, usage.AnthropicUsage{InputTokens: 10}),
		turn("2026-09-01T00:00:00Z", model, usage.OpenAIUsage{InputTokens: 8012}))
	q := selection()
	q.Protocol = "all"
	got, err := newReporter(t, history).Query(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	a, o := got.Total.ByProtocol["messages"], got.Total.ByProtocol["responses"]
	if a.Turns != 2 || *a.Usage["input_tokens"].Sum != 22 || o.Turns != 1 || *o.Usage["input_tokens"].Sum != 8012 || len(got.Rows) != 2 || len(got.Models) != 1 || got.Models[0].Model != model {
		t.Fatal("shared exact model identity did not retain independent native groups")
	}
}

func TestQueryDailyAnthropicNativeCounts(t *testing.T) {
	history := reporttest.History(anthropicTurn("2026-09-01T00:00:00Z", "Claude", usage.AnthropicUsage{
		InputTokens: 12, OutputTokens: 9, CacheCreationInputTokens: ptr(2000), CacheReadInputTokens: ptr(6000),
		Ephemeral5mInputTokens: ptr(750), Ephemeral1hInputTokens: ptr(1250), ThinkingTokens: ptr(4),
	}))
	q := selection()
	q.Protocol = "messages"
	got, err := newReporter(t, history).Query(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	want := &report.NativeTotal{Turns: 1, Usage: map[string]report.Count{
		"input_tokens": {Sum: ptr(12), CoveredTurns: 1}, "output_tokens": {Sum: ptr(9), CoveredTurns: 1},
		"cache_creation_input_tokens": {Sum: ptr(2000), CoveredTurns: 1}, "cache_read_input_tokens": {Sum: ptr(6000), CoveredTurns: 1},
		"ephemeral_5m_input_tokens": {Sum: ptr(750), CoveredTurns: 1}, "ephemeral_1h_input_tokens": {Sum: ptr(1250), CoveredTurns: 1},
		"thinking_tokens": {Sum: ptr(4), CoveredTurns: 1},
	}}
	if got.Protocol != "messages" || len(got.Rows) != 1 || len(got.Models) != 1 || got.Rows[0].BucketStart != "2026-09-01" || got.Rows[0].Model != "Claude" {
		t.Fatal(got)
	}
	for _, a := range []report.Aggregate{got.Total, got.Rows[0].Aggregate, got.Models[0].Aggregate, *got.Buckets[0].Total} {
		if len(a.ByProtocol) != 1 || !reflect.DeepEqual(a.ByProtocol["messages"], want) || *a.Usage.Input.Sum != 8012 {
			t.Fatalf("native counts: %+v", a)
		}
	}
}
