// Package reportcli runs a one-shot Usage report. The daemon owns all
// aggregates, including the period subtotals and the whole-range total.
package reportcli

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/table"
	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/pricing"
	"github.com/ningw42/copilotd/internal/usage/report"
)

// Client returns the validated report and its original JSON bytes.
type Client interface {
	FetchReport(context.Context, report.Query) (report.Report, []byte, error)
}

type Options struct {
	Endpoint string
	Query    report.Query
	Timezone *string
	Details  bool
	JSON     bool
	Timeout  time.Duration

	localSystem *localTimezoneSystem
}

func Run(ctx context.Context, client Client, options Options, stdout io.Writer) error {
	zone := options.Timezone
	if zone == nil {
		system := options.localSystem
		if system == nil {
			system = processTimezoneSystem()
		}
		name, err := system.discover()
		if err != nil {
			return err
		}
		zone = &name
	} else if _, err := report.LoadTimezone(*zone); err != nil {
		return err
	}
	if model := options.Query.Model; model != nil && (*model == "" || !utf8.ValidString(*model)) {
		return fmt.Errorf("supply a non-empty valid UTF-8 Reported model")
	}
	if options.Timeout <= 0 {
		return fmt.Errorf("report timeout must be positive")
	}
	q := options.Query
	q.Timezone = *zone
	ctx, cancel := context.WithTimeout(ctx, options.Timeout)
	defer cancel()
	result, raw, err := client.FetchReport(ctx, q)
	if err != nil {
		return err
	}
	var text string
	if options.JSON {
		text = string(raw) + "\n"
	} else {
		text = render(options.Endpoint, result, options.Details)
	}
	n, err := io.WriteString(stdout, text)
	if err == nil && n != len(text) {
		err = io.ErrShortWrite
	}
	return err
}

func render(endpoint string, r report.Report, details bool) string {
	var out strings.Builder
	fmt.Fprintf(&out, "Endpoint: %s\nTimezone: %s\nRange: %s to %s (exclusive)\nPeriod: %s\nQuery time: %s\n", escapeASCII(endpoint), r.Timezone, r.Since, r.Until, r.Period, r.GeneratedAt.Format(time.RFC3339Nano))
	fmt.Fprintf(&out, "Pricing snapshot: %s", r.Pricing.Version)
	if r.Pricing.LastSuccess != nil {
		fmt.Fprintf(&out, " (%s)", r.Pricing.LastSuccess.UTC().Format(time.RFC3339Nano))
	}
	fmt.Fprintln(&out)
	if r.Total.Turns == 0 {
		fmt.Fprintln(&out, "No stored Turns in the selected range.")
	}
	fmt.Fprintln(&out)
	renderAggregates(&out, r, []string{"Est. Cost ($)", "Turns", "Input", "Output", "Cache write", "Cache read"}, func(row *tableRow, a report.Aggregate) {
		row.cost(a.Cost, a.Turns)
		row.cells = append(row.cells, count(a.Turns))
		row.metric("input", a.Usage.Input, a.Turns)
		row.metric("output", a.Usage.Output, a.Turns)
		row.metric("cache write", a.Usage.CacheWrite, a.Turns)
		row.metric("cache read", a.Usage.CacheRead, a.Turns)
	})
	if details && r.Total.Turns != 0 {
		renderDetails(&out, r)
	}
	return out.String()
}

type nativeColumn struct{ name, label string }

var nativeViews = []struct {
	protocol usage.Protocol
	title    string
	columns  []nativeColumn
}{
	{usage.ProtocolMessages, "Messages", []nativeColumn{
		{"input_tokens", "Uncached input"}, {"output_tokens", "Output"}, {"cache_creation_input_tokens", "Cache create"}, {"cache_read_input_tokens", "Cache read"},
		{"thinking_tokens", "Thinking"}, {"ephemeral_5m_input_tokens", "Cache create 5m"}, {"ephemeral_1h_input_tokens", "Cache create 1h"},
	}},
	{usage.ProtocolResponses, "Responses", []nativeColumn{
		{"input_tokens", "Input"}, {"output_tokens", "Output"}, {"cache_write_tokens", "Cache write"}, {"cached_tokens", "Cache read"},
		{"reasoning_tokens", "Reasoning"}, {"total_tokens", "Reported total"},
	}},
}

func renderDetails(out *strings.Builder, r report.Report) {
	fmt.Fprintln(out, "\nProtocol and Transport mix")
	renderAggregates(out, r, []string{"Uncached input", "Protocol/Transport: Turns"}, func(row *tableRow, a report.Aggregate) {
		row.metric("uncached input", a.Usage.UncachedInput, a.Turns)
		var mix []string
		for _, pair := range a.Transports {
			mix = append(mix, fmt.Sprintf("%s/%s: %s", pair.Protocol, pair.Transport, count(pair.Turns)))
		}
		row.cells = append(row.cells, strings.Join(mix, "\n"))
	})
	for _, view := range nativeViews {
		if r.Total.ByProtocol[view.protocol] == nil {
			continue
		}
		fmt.Fprintf(out, "\n%s native counts\n", view.title)
		headers := []string{"Turns"}
		for _, column := range view.columns {
			headers = append(headers, column.label)
		}
		renderAggregates(out, r, headers, func(row *tableRow, a report.Aggregate) {
			n := a.ByProtocol[view.protocol]
			if n == nil {
				return
			}
			row.cells = append(row.cells, count(n.Turns))
			for _, column := range view.columns {
				row.metric(strings.ToLower(column.label), n.Usage[column.name], n.Turns)
			}
		})
	}
	fmt.Fprintln(out)
	renderPricingResolutions(out, r.Models)
}

func renderPricingResolutions(out *strings.Builder, models []report.ModelAggregate) {
	fmt.Fprintln(out, "Pricing model resolutions (Reported → Pricing)")
	for _, model := range models {
		match := model.PricingMatch
		fmt.Fprintf(out, "  %s → ", escapeModel(model.Model))
		switch match.Status {
		case report.PricingMatchMatched:
			fmt.Fprintf(out, "%s/%s (%s)\n", escapeModel(match.Provider), escapeModel(match.Model), match.Method)
		case report.PricingMatchUnknown:
			fmt.Fprintln(out, "unknown")
		case report.PricingMatchAmbiguous:
			fmt.Fprintln(out, "ambiguous")
		}
	}
	fmt.Fprintln(out, "A matched Pricing model does not guarantee priceability; rates and native usage must also be complete.")
	fmt.Fprintln(out)
}

type tableRow struct {
	label        string
	cells, notes []string
}

// Walk the daemon's period and model rows together, without adding their
// values. A detail view can omit a row by emitting no cells.
func renderAggregates(out *strings.Builder, r report.Report, headers []string, fill func(*tableRow, report.Aggregate)) {
	var rows [][]string
	var notes []string
	add := func(bucket, model string, a report.Aggregate, subtotal bool) {
		row := tableRow{label: bucket + " / " + model}
		fill(&row, a)
		if len(row.cells) != 0 {
			period := ""
			if subtotal {
				period = bucket
			}
			rows = append(rows, append([]string{period, wrapModel(model)}, row.cells...))
			notes = append(notes, row.notes...)
		}
	}
	remainingRows := r.Rows
	for _, bucket := range r.Buckets {
		add(bucket.StartDate, "All", bucket.Total, true)
		for len(remainingRows) > 0 && remainingRows[0].BucketStart == bucket.StartDate {
			m := remainingRows[0]
			remainingRows = remainingRows[1:]
			add(m.BucketStart, escapeModel(m.Model), m.Aggregate, false)
		}
	}
	add("Total", "All", r.Total, true)
	renderTable(out, append([]string{"Period", "Model(s)"}, headers...), rows)
	for _, note := range notes {
		fmt.Fprintf(out, "  %s\n", note)
	}
}

func (row *tableRow) metric(label string, c report.Count, turns int64) {
	value := "—"
	if c.Sum != nil {
		value = count(*c.Sum)
		if c.CoveredTurns < turns {
			value += "*"
			row.notes = append(row.notes, fmt.Sprintf("%s — %s: %s/%s stored Turns", row.label, label, count(c.CoveredTurns), count(turns)))
		}
	}
	row.cells = append(row.cells, value)
}

func (row *tableRow) cost(cost report.Cost, turns int64) {
	value := "—"
	if cost.Amount != nil {
		value = "$" + formatUSD(*cost.Amount)
		if cost.PricedTurns < turns {
			value += "*"
		}
	}
	row.cells = append(row.cells, value)
	if turns > 0 && cost.PricedTurns < turns {
		parts := []string{fmt.Sprintf("estimated cost: %s/%s stored Turns", count(cost.PricedTurns), count(turns))}
		for _, reason := range []struct {
			name  pricing.ExclusionReason
			count int64
		}{
			{pricing.ExclusionUnknownModel, cost.Unpriced.UnknownModel},
			{pricing.ExclusionAmbiguousModel, cost.Unpriced.AmbiguousModel},
			{pricing.ExclusionMissingRate, cost.Unpriced.MissingRate},
			{pricing.ExclusionMissingUsage, cost.Unpriced.MissingUsage},
			{pricing.ExclusionInconsistentUsage, cost.Unpriced.InconsistentUsage},
		} {
			if reason.count != 0 {
				parts = append(parts, string(reason.name)+"="+count(reason.count))
			}
		}
		row.notes = append(row.notes, row.label+" — "+strings.Join(parts, "; "))
	}
}

// One large identity must not widen every row and border in the table.
// escapeModel produces ASCII, so byte offsets are also display columns.
func wrapModel(escaped string) string {
	const width = 96
	if len(escaped) <= width {
		return escaped
	}
	var cell strings.Builder
	for len(escaped) > width {
		cell.WriteString(escaped[:width])
		cell.WriteByte('\n')
		escaped = escaped[width:]
	}
	cell.WriteString(escaped)
	return cell.String()
}

func escapeASCII(value string) string {
	quoted := strconv.QuoteToASCII(value)
	return quoted[1 : len(quoted)-1]
}

func escapeModel(model string) string {
	start := 0
	for start < len(model) && model[start] == ' ' {
		start++
	}
	end := len(model)
	for end > start && model[end-1] == ' ' {
		end--
	}

	var escaped strings.Builder
	escaped.Grow(len(model))
	for range start {
		escaped.WriteString(`\x20`)
	}
	quoted := strconv.QuoteToASCII(model[start:end])
	escaped.WriteString(quoted[1 : len(quoted)-1])
	for range len(model) - end {
		escaped.WriteString(`\x20`)
	}
	return escaped.String()
}

func renderTable(out *strings.Builder, headers []string, rows [][]string) {
	t := table.New().
		Border(lipgloss.RoundedBorder()).
		BorderRow(true).
		Headers(headers...).
		Rows(rows...).
		Wrap(true).
		StyleFunc(func(_ int, column int) lipgloss.Style {
			style := lipgloss.NewStyle().Padding(0, 1)
			if column >= 2 {
				style = style.Align(lipgloss.Right)
			}
			return style
		})
	fmt.Fprintln(out, t.Render())
}

func formatUSD(amount pricing.Amount) string {
	whole, fraction, _ := strings.Cut(amount.String(), ".")
	fraction += "0000"
	digits := whole + fraction[:3]
	if fraction[3] >= '5' {
		digits = incrementDecimal(digits)
	}
	return digits[:len(digits)-3] + "." + digits[len(digits)-3:]
}

func incrementDecimal(value string) string {
	digits := []byte(value)
	for index := len(digits) - 1; index >= 0; index-- {
		if digits[index] != '9' {
			digits[index]++
			return string(digits)
		}
		digits[index] = '0'
	}
	return "1" + string(digits)
}

func count(n int64) string {
	return commaCount(strconv.FormatInt(n, 10))
}

func commaCount(value string) string {
	for i := len(value) - 3; i > 0; i -= 3 {
		value = value[:i] + "," + value[i:]
	}
	return value
}
