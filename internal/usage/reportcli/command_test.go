package reportcli_test

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/usage/pricing"
	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/reportcli"
)

type stubClient struct {
	r   report.Report
	raw []byte
	err error
}

func (c stubClient) FetchReport(context.Context, report.Query) (report.Report, []byte, error) {
	return c.r, c.raw, c.err
}

func run(t *testing.T, client reportcli.Client, details, jsonMode bool) string {
	t.Helper()
	var out bytes.Buffer
	err := reportcli.Run(t.Context(), client, reportcli.Options{Endpoint: "http://example.test", Timezone: new("UTC"), Timeout: time.Second, Details: details, JSON: jsonMode}, &out)
	if err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func amount(t *testing.T, text string) *pricing.Amount {
	t.Helper()
	a, err := pricing.ParseAmount(text)
	if err != nil {
		t.Fatal(err)
	}
	return &a
}

func assertTextExcludes(t *testing.T, text string, fragments ...string) {
	t.Helper()
	for _, fragment := range fragments {
		if strings.Contains(text, fragment) {
			t.Errorf("unexpected fragment %q in:\n%s", fragment, text)
		}
	}
}

func hasTableRow(text string, want ...string) bool {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "│") || !strings.HasSuffix(line, "│") {
			continue
		}
		cells := strings.Split(strings.TrimSuffix(strings.TrimPrefix(line, "│"), "│"), "│")
		if len(cells) != len(want) {
			continue
		}
		matches := true
		for i := range cells {
			if strings.TrimSpace(cells[i]) != want[i] {
				matches = false
				break
			}
		}
		if matches {
			return true
		}
	}
	return false
}

// Keep the release inventory's historical test names until #348.
func TestCommandPlacesEstimatedCostOnlyInBothPrimarySurfaceTables(t *testing.T) {
	r := commandReport(t)
	text := run(t, stubClient{r: r}, false, false)
	if strings.Count(text, "╭") != 1 || strings.Count(text, "╯") != 1 ||
		!hasTableRow(text, "Period", "Model(s)", "Est. Cost ($)", "Turns", "Input", "Output", "Cache write", "Cache read") ||
		!hasTableRow(text, "2026-09-01", "All", "$0.004", "2", "1,020", "12", "4", "6") ||
		!hasTableRow(text, "", "m", "$0.004", "2", "1,020", "12", "4", "6") ||
		!hasTableRow(text, "Total", "All", "$0.004", "2", "1,020", "12", "4", "6") {
		t.Fatal(text)
	}
	assertTextExcludes(t, text, "Messages", "Responses", "Thinking", "Reasoning", "Pricing model resolutions")
}

func commandReport(t *testing.T) report.Report {
	t.Helper()
	metric := func(n int64) report.Count { return report.Count{Sum: &n, CoveredTurns: 2} }
	a := report.Aggregate{Turns: 2, Usage: report.ComparableUsage{Input: metric(1020), Output: metric(12), CacheWrite: metric(4), CacheRead: metric(6), UncachedInput: metric(1010)}, Cost: report.Cost{Amount: amount(t, "0.0035"), PricedTurns: 2}}
	m := report.ModelAggregate{Model: "m", Aggregate: a, PricingMatch: report.PricingMatch{Status: report.PricingMatchMatched, Provider: "xai", Model: "m", Method: report.PricingMatchByExact}}
	return report.Report{SchemaVersion: 2, Period: "day", Timezone: "UTC", Since: "2026-09-01", Until: "2026-09-02", Pricing: &report.PricingProvenance{Version: "test-version"}, Buckets: []report.Bucket{{StartDate: "2026-09-01", Total: &a}}, Rows: []report.ModelRow{{BucketStart: "2026-09-01", ModelAggregate: m}}, Models: []report.ModelAggregate{m}, Total: a}
}

func TestCommandWrapsLongEscapedModelsWithoutWideningEveryRow(t *testing.T) {
	r := commandReport(t)
	name := strings.Repeat("abc", 2000) + "\nmodel"
	r.Rows[0].Model = name
	text := run(t, stubClient{r: r}, false, false)
	var model strings.Builder
	for line := range strings.SplitSeq(text, "\n") {
		if len(line) > 1024 {
			t.Fatalf("table line has %d bytes", len(line))
		}
		cells := strings.Split(line, "│")
		if len(cells) == 10 && strings.TrimSpace(cells[1]) == "" {
			model.WriteString(strings.TrimSpace(cells[2]))
		}
	}
	if model.String() != strings.Repeat("abc", 2000)+`\nmodel` {
		t.Fatal("wrapped model was lost or truncated")
	}
}

func TestCommandEscapesBoundarySpacesWithoutModelCollisions(t *testing.T) {
	names := []string{" ", " m", "m", "m ", `m\x20`}
	r := commandReport(t)
	r.Rows = nil
	for _, name := range names {
		r.Rows = append(r.Rows, report.ModelRow{BucketStart: r.Since, ModelAggregate: report.ModelAggregate{Model: name, Aggregate: r.Total}})
	}
	text := run(t, stubClient{r: r}, false, false)
	var got []string
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, "│") {
			continue
		}
		cells := strings.Split(line, "│")
		if len(cells) == 10 && strings.TrimSpace(cells[1]) == "" {
			got = append(got, strings.TrimSpace(cells[2]))
		}
	}
	want := []string{`\x20`, `\x20m`, "m", `m\x20`, `m\\x20`}
	if !slices.Equal(got, want) {
		t.Fatalf("model cells = %q, want distinct escaped identities %q\n%s", got, want, text)
	}
}

type selectionClient struct {
	calls atomic.Int32
	r     report.Report
}

func (c *selectionClient) FetchReport(ctx context.Context, q report.Query) (report.Report, []byte, error) {
	c.calls.Add(1)
	r := c.r
	r.Timezone = q.Timezone
	return r, nil, ctx.Err()
}

func TestCommandValidatesExplicitNamedZonesBeforeHTTP(t *testing.T) {
	client := &selectionClient{r: commandReport(t)}
	for _, zone := range []string{"", "Local", "local", "GMT", "CET", "Japan", "EST5EDT", "+05:00", "UTC+5", "EST5EDT,M3.2.0,M11.1.0", "/Europe/Berlin", "Europe/Berlin/", "Europe//Berlin", "Europe/./Berlin", "Europe/../Berlin", `Europe\Berlin`, "Europe/Ber lin", "Europe/Berlín", "Europe/Berlin\x00", "NoSuch/Zone", ":Europe/Berlin"} {
		options := reportcli.Options{Timezone: &zone, Query: report.Query{Protocol: "responses", Since: "2026-09-01", Until: "2026-09-02"}, Timeout: time.Second}
		var out bytes.Buffer
		if err := reportcli.Run(context.Background(), client, options, &out); err == nil || out.Len() != 0 {
			t.Errorf("invalid zone %q: %v stdout=%s", zone, err, out.String())
		}
	}
	if client.calls.Load() != 0 {
		t.Fatalf("invalid named zones sent %d requests", client.calls.Load())
	}
	for _, zone := range []string{"UTC", "US/Eastern", "Etc/UTC", "Etc/GMT+5", "Europe/Berlin"} {
		options := reportcli.Options{Timezone: &zone, Query: report.Query{Protocol: "responses", Since: "2026-09-01", Until: "2026-09-02"}, Timeout: time.Second}
		var out bytes.Buffer
		if err := reportcli.Run(context.Background(), client, options, &out); err != nil || !strings.Contains(out.String(), zone) {
			t.Errorf("accepted name %q: %v stdout=%s", zone, err, out.String())
		}
	}
	if client.calls.Load() != 5 {
		t.Fatalf("accepted names sent %d requests", client.calls.Load())
	}
}

func TestCommandRejectsInvalidSelectionsBeforeHTTP(t *testing.T) {
	client := &selectionClient{r: commandReport(t)}
	utc := "UTC"
	base := reportcli.Options{Timezone: &utc, Query: report.Query{Protocol: "responses", Period: "day", Since: "2026-09-01", Until: "2026-09-02"}, Timeout: time.Second}
	for _, change := range []func(*reportcli.Options){func(o *reportcli.Options) { empty := ""; o.Timezone = &empty }, func(o *reportcli.Options) { v := ""; o.Query.Model = &v }, func(o *reportcli.Options) { v := "invalid\xff"; o.Query.Model = &v }, func(o *reportcli.Options) { o.Timeout = 0 }} {
		options := base
		change(&options)
		if err := reportcli.Run(context.Background(), client, options, io.Discard); err == nil {
			t.Errorf("invalid selection succeeded: %+v", options)
		}
	}
	if client.calls.Load() != 0 {
		t.Fatalf("invalid local selections made %d HTTP requests", client.calls.Load())
	}
}
