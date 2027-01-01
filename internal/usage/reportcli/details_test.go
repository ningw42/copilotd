package reportcli_test

import (
	"strings"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/reporttest"
)

func TestCommandDetailsKeepProtocolCountsAndDenominatorsSeparate(t *testing.T) {
	r := commandReport(t)
	one := func(n int64) report.Count { return report.Count{Sum: &n, CoveredTurns: 1} }
	messages := &report.NativeTotal{Turns: 1, Usage: map[string]report.Count{
		"input_tokens": one(10), "output_tokens": one(2), "cache_creation_input_tokens": one(4), "cache_read_input_tokens": one(1), "thinking_tokens": one(1), "ephemeral_5m_input_tokens": one(0), "ephemeral_1h_input_tokens": one(4),
	}}
	responses := &report.NativeTotal{Turns: 1, Usage: map[string]report.Count{
		"input_tokens": one(1005), "output_tokens": one(10), "cache_write_tokens": one(0), "cached_tokens": one(5), "reasoning_tokens": one(9), "total_tokens": one(1015),
	}}
	for _, a := range []*report.Aggregate{&r.Total, &r.Buckets[0].Total, &r.Rows[0].Aggregate} {
		a.ByProtocol = map[usage.Protocol]*report.NativeTotal{"messages": messages, "responses": responses}
		a.Transports = []report.TransportTotal{{Protocol: "messages", Transport: "sse", Turns: 1}, {Protocol: "responses", Transport: "websocket", Turns: 1}}
	}
	client := stubClient{r: r}
	compact := run(t, client, false, false)
	text := run(t, client, true, false)
	if !strings.HasPrefix(text, compact) || strings.Count(text, "Est. Cost ($)") != 1 ||
		!hasTableRow(text, "", "m", "1", "10", "2", "4", "1", "1", "0", "4") ||
		!hasTableRow(text, "Total", "All", "1", "1,005", "10", "0", "5", "9", "1,015") {
		t.Fatal(text)
	}
	for _, want := range []string{"messages/sse: 1", "responses/websocket: 1", "1,010", "Messages", "Responses", "Thinking", "Uncached input", "Cache create 5m", "Cache create 1h", "Reasoning", "Reported total"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %s", want, text)
		}
	}
	delete(r.Total.ByProtocol, "messages")
	r.Total.Transports = r.Total.Transports[1:]
	text = run(t, stubClient{r: r}, true, false)
	assertTextExcludes(t, text, "Messages", "Thinking", "Cache create 5m")
}

func TestCommandDetailsShowPartialAndAbsentCountsPerProtocol(t *testing.T) {
	at := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	const model = "é\n\x1b"
	const escaped = `\u00e9\n\x1b`
	var turns []usage.Turn
	add := func(name string, native usage.Usage) {
		turns = append(turns, usage.Turn{At: at, Model: name, Transport: usage.TransportBuffered, Usage: native})
	}
	add(model, usage.MessagesUsage{InputTokens: 1, OutputTokens: 5, ThinkingTokens: new(int64(3)), Ephemeral5mInputTokens: new(int64(0)), Ephemeral1hInputTokens: new(int64(9))})
	add(model, usage.MessagesUsage{})
	add(model, usage.ResponsesUsage{InputTokens: 10, OutputTokens: 5, ReasoningTokens: new(int64(2)), TotalTokens: new(int64(15))})
	add(model, usage.ResponsesUsage{InputTokens: 1, TotalTokens: new(int64(1))})
	add(model, usage.ResponsesUsage{})
	add("absent", usage.MessagesUsage{})
	add("absent", usage.ResponsesUsage{})
	r, err := report.New(reporttest.History(turns...), reporttest.EmptyPrices(t)).Query(t.Context(), report.Query{Timezone: "UTC", Since: "2026-09-01", Until: "2026-09-02"})
	if err != nil {
		t.Fatal(err)
	}
	text := run(t, stubClient{r: r}, true, false)
	if !hasTableRow(text, "", escaped, "2", "1", "5", "—", "—", "3*", "0*", "9*") ||
		!hasTableRow(text, "", escaped, "3", "11", "5", "—", "—", "2*", "16*") ||
		!hasTableRow(text, "", "absent", "1", "0", "0", "—", "—", "—", "—", "—") ||
		!hasTableRow(text, "", "absent", "1", "0", "0", "—", "—", "—", "—") {
		t.Fatal(text)
	}
	for _, note := range []string{"thinking: 1/2", "cache create 5m: 1/2", "cache create 1h: 1/2", "reasoning: 1/3", "reported total: 2/3"} {
		want := "2026-09-01 / " + escaped + " — " + note + " stored Turns"
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %s", want, text)
		}
	}
	assertTextExcludes(t, text, "é", "\x1b")
}

func TestCommandDetailsListsDistinctTerminalSafePricingResolutions(t *testing.T) {
	r := commandReport(t)
	r.Models[0].PricingMatch.Model = " m\x1b "
	r.Models = append(r.Models, report.ModelAggregate{Model: "bad\n", PricingMatch: report.PricingMatch{Status: report.PricingMatchUnknown}}, report.ModelAggregate{Model: "tie", PricingMatch: report.PricingMatch{Status: report.PricingMatchAmbiguous}})
	text := run(t, stubClient{r: r}, true, false)
	for _, want := range []string{"Pricing model resolutions (Reported → Pricing)", `m → xai/\x20m\x1b\x20 (exact)`, `bad\n → unknown`, "tie → ambiguous"} {
		if strings.Count(text, want) != 1 {
			t.Errorf("missing or duplicated %q: %s", want, text)
		}
	}
}
