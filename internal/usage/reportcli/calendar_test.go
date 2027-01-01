package reportcli_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/reportcli"
	"github.com/ningw42/copilotd/internal/usage/reporttest"
)

type calendarClient struct{ r *report.Reporter }

func (c calendarClient) FetchReport(ctx context.Context, q report.Query) (report.Report, []byte, error) {
	r, err := c.r.Query(ctx, q)
	return r, nil, err
}

func TestCommandPresentsPricingEnabledEmptySectionWithoutInventedRows(t *testing.T) {
	text := run(t, calendarClient{report.New(reporttest.History(), reporttest.EmptyPrices(t))}, true, false)
	if !strings.Contains(text, "No stored Turns in the selected range.") || !hasTableRow(text, "Total", "All", "$0.000", "0", "0", "0", "0", "0") {
		t.Fatal(text)
	}
	assertTextExcludes(t, text, "Messages", "Responses", "native counts", "Pricing model resolutions")
}

func TestCommandAllPeriodsInExplicitNamedZone(t *testing.T) {
	previous := time.Local
	time.Local = time.FixedZone("daemon", 9*3600)
	t.Cleanup(func() { time.Local = previous })
	var turns []usage.Turn
	for _, tc := range []struct {
		at    string
		input int64
	}{{"2020-12-30T22:59:59Z", 999}, {"2020-12-30T23:00:00Z", 7}, {"2020-12-31T00:30:00Z", 11}, {"2021-01-03T23:00:00Z", 13}, {"2021-01-04T23:00:00Z", 999}} {
		at, _ := time.Parse(time.RFC3339, tc.at)
		for _, counts := range []usage.Usage{usage.MessagesUsage{CacheCreationInputTokens: new(int64), CacheReadInputTokens: new(int64), InputTokens: tc.input, OutputTokens: 1}, usage.ResponsesUsage{InputTokens: tc.input, OutputTokens: 1}} {
			turns = append(turns, usage.Turn{At: at, Model: "m", Transport: usage.TransportBuffered, Usage: counts})
		}
	}
	client := calendarClient{report.New(reporttest.History(turns...), reporttest.EmptyPrices(t))}
	zone := "Europe/Berlin"
	for _, tc := range []struct {
		period, first, second string
		rows                  int
	}{{"day", "2020-12-31", "2021-01-04", 5}, {"week", "2020-12-28", "2021-01-04", 2}, {"month", "2020-12-01", "2021-01-01", 2}, {"year", "2020-01-01", "2021-01-01", 2}} {
		t.Run(tc.period, func(t *testing.T) {
			q := report.Query{Period: tc.period, Timezone: zone, Since: "2020-12-31", Until: "2021-01-05"}
			var out bytes.Buffer
			if err := reportcli.Run(context.Background(), client, reportcli.Options{Query: q, Timezone: &zone, Timeout: time.Second * 5}, &out); err != nil {
				t.Fatal(err)
			}
			text := out.String()
			for _, want := range []string{"Timezone: Europe/Berlin", "Range: 2020-12-31 to 2021-01-05 (exclusive)", "Period: " + tc.period, tc.first, tc.second, "m"} {
				if !strings.Contains(text, want) {
					t.Errorf("missing %q: %s", want, text)
				}
			}
			if tc.period == "day" && !hasTableRow(text, "2021-01-01", "All", "$0.000", "0", "0", "0", "0", "0") {
				t.Fatalf("missing daemon subtotal for empty day: %s", text)
			}
			if strings.Count(text, " 36 ") != 2 || strings.Count(text, " 26 ") != 2 || strings.Count(text, " 62 ") != 1 || strings.Count(text, "│ Total ") != 1 {
				t.Fatal(text)
			}
			r, _, err := client.FetchReport(context.Background(), q)
			if err != nil {
				t.Fatal(err)
			}

			if len(r.Buckets) != tc.rows || r.WindowStart.Format(time.RFC3339) != "2020-12-30T23:00:00Z" || r.WindowEnd.Format(time.RFC3339) != "2021-01-04T23:00:00Z" {
				t.Fatalf("calendar: %+v", r)
			}
			if len(r.Rows) != 2 || r.Rows[0].BucketStart != tc.first || r.Rows[1].BucketStart != tc.second || r.Rows[0].Turns != 4 || r.Total.Turns != 6 || *r.Total.Usage.Input.Sum != 62 {
				t.Fatalf("aggregates: %+v", r)
			}
		})
	}
}
