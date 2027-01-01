package reportcli_test

import (
	"strings"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/usage/report"
)

func TestCommandRoundsExactUSDHalfUpToThreeFractionalDigits(t *testing.T) {
	for _, tc := range []struct {
		name, amount, want string
	}{
		{"additional precision", "0.003157", "0.003"},
		{"half cent-thousandth", "0.0035", "0.004"},
		{"small positive", "0.0004", "0.000"},
		{"small halfway", "0.0005", "0.001"},
		{"whole carry", "0.9995", "1.000"},
		{"exact zero", "0", "0.000"},
		{"large carry", "999999999999999999999.9995", "1000000000000000000000.000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := commandReport(t)
			r.Rows[0].Cost.Amount = amount(t, tc.amount)
			text := run(t, stubClient{r: r}, false, false)
			if !hasTableRow(text, "", "m", "$"+tc.want, "2", "1,020", "12", "4", "6") {
				t.Fatalf("amount %s did not render as $%s:\n%s", tc.amount, tc.want, text)
			}
		})
	}
}

// The server sums before rounding. Use deliberately distinct values at each
// level so recomputing either total in the CLI would be visible.
func TestCommandSumsExactServerAmountsBeforeRoundingPeriodTotals(t *testing.T) {
	r := commandReport(t)
	r.Buckets[0].Total.Cost.Amount = amount(t, "0.0101")
	r.Buckets[0].Total.Usage.Input.Sum = new(int64(5000))
	r.Total.Cost.Amount = amount(t, "1.9955")
	r.Total.Usage.Input.Sum = new(int64(9007199254740993))
	text := run(t, stubClient{r: r}, false, false)
	if !hasTableRow(text, "2026-09-01", "All", "$0.010", "2", "5,000", "12", "4", "6") || !hasTableRow(text, "Total", "All", "$1.996", "2", "9,007,199,254,740,993", "12", "4", "6") {
		t.Fatal(text)
	}
}

func TestCommandCostSubtotalOverflowEmitsNothingWhileJSONStaysOriginal(t *testing.T) {
	// Overflow is now a daemon error, never a CLI-side calculation.
	assertFetchFailure(t, &report.Error{Code: report.Overflow, Message: "aggregation_overflow"})
}

func TestCommandMarksAndExplainsPartialAndEntirelyUnpricedCosts(t *testing.T) {
	r := commandReport(t)
	m := &r.Rows[0]
	m.Model = " m\x1b\n "
	m.Cost.PricedTurns = 1
	m.Cost.Unpriced.MissingUsage = 1
	m.Usage.CacheWrite = report.Count{}
	m.Usage.CacheRead = report.Count{Sum: new(int64(0)), CoveredTurns: 1}
	r.Buckets[0].Total.Cost = report.Cost{Unpriced: report.UnpricedCoverage{AmbiguousModel: 1, MissingRate: 1}}
	r.Total.Cost = report.Cost{Unpriced: report.UnpricedCoverage{UnknownModel: 1, InconsistentUsage: 1}}
	text := run(t, stubClient{r: r}, false, false)
	const escaped = `\x20m\x1b\n\x20`
	if !hasTableRow(text, "", escaped, "$0.004*", "2", "1,020", "12", "—", "0*") || !hasTableRow(text, "Total", "All", "—", "2", "1,020", "12", "4", "6") {
		t.Fatal(text)
	}
	for _, want := range []string{
		"2026-09-01 / " + escaped + " — cache read: 1/2 stored Turns",
		"2026-09-01 / " + escaped + " — estimated cost: 1/2 stored Turns; missing_usage=1",
		"2026-09-01 / All — estimated cost: 0/2 stored Turns; ambiguous_model=1; missing_rate=1",
		"Total / All — estimated cost: 0/2 stored Turns; unknown_model=1; inconsistent_usage=1",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %s", want, text)
		}
	}
}

func TestCommandShowsOnlyPricingSnapshotIdentityAndSyncTime(t *testing.T) {
	r := commandReport(t)
	r.Pricing.LastSuccess = new(time.Date(2026, 9, 1, 1, 2, 3, 0, time.UTC))
	r.Pricing.Source = "fetched"
	text := run(t, stubClient{r: r}, false, false)
	if !strings.Contains(text, "Pricing snapshot: test-version (2026-09-01T01:02:03Z)") {
		t.Fatal(text)
	}
	assertTextExcludes(t, text, "fetched")
}
