// Package reportcli orchestrates a one-shot HTTP report and safe terminal
// presentation. It never opens SQLite or replaces server aggregates; text
// derives checked, presentation-only period subtotals and renders each
// Surface's validated whole-range total.
package reportcli

import (
	"context"
	"fmt"
	"image/color"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/table"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/term"
	"github.com/ningw42/copilotd/internal/usage/pricing"
	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/reporthttp"
)

type Options struct {
	Endpoint string
	Query    report.Query
	Timezone *string
	Details  bool
	JSON     bool
	Timeout  time.Duration

	localSystem *localTimezoneSystem
}

func Run(ctx context.Context, client *reporthttp.Client, options Options, stdout io.Writer) error {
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
	result, err := client.Query(ctx, q)
	if err != nil {
		return err
	}
	var text string
	if options.JSON {
		text = string(result.JSON) + "\n"
	} else {
		text, err = render(stdout, options.Endpoint, result.Report, options.Details)
		if err != nil {
			return err
		}
	}
	n, err := io.WriteString(stdout, text)
	if err == nil && n != len(text) {
		err = io.ErrShortWrite
	}
	return err
}

var (
	anthropicSurfaceColor = lipgloss.Color("#D97757")
	openAISurfaceColor    = lipgloss.Color("#3C6AC8")
)

// surfaceColumns labels and places each report metric of one Surface: primary
// columns are always shown, secondary ones only with details.
type surfaceColumns struct{ primary, secondary []metricColumn }

var (
	anthropicColumns = surfaceColumns{
		primary:   []metricColumn{{"input_tokens", "Uncached input"}, {"output_tokens", "Output"}, {"cache_creation_input_tokens", "Cache create"}, {"cache_read_input_tokens", "Cache read"}},
		secondary: []metricColumn{{"thinking_tokens", "Thinking"}, {"ephemeral_5m_input_tokens", "Cache create 5m"}, {"ephemeral_1h_input_tokens", "Cache create 1h"}},
	}
	openAIColumns = surfaceColumns{
		primary:   []metricColumn{{"input_tokens", "Input"}, {"output_tokens", "Output"}, {"cache_write_tokens", "Cache write"}, {"cached_tokens", "Cache read"}},
		secondary: []metricColumn{{"reasoning_tokens", "Reasoning"}, {"total_tokens", "Reported total"}},
	}
)

func render(stdout io.Writer, endpoint string, r report.Report, details bool) (string, error) {
	var out strings.Builder

	// Only Surface titles are styled. Detect capabilities on the destination,
	// but convert in the buffer so Run still checks the final write length.
	profile := colorprofile.Detect(stdout, os.Environ())
	titleWriter := &colorprofile.Writer{Forward: &out, Profile: profile}
	surfaceTextColor := prepareTitleTerminal(stdout, profile)

	fmt.Fprintf(&out, "Endpoint: %s\nTimezone: %s\nRange: %s to %s (exclusive)\nPeriod: %s\nQuery time: %s\n", escapeASCII(endpoint), r.Timezone, r.Since, r.Until, r.Period, r.GeneratedAt.Format(time.RFC3339Nano))
	if r.Pricing == nil {
		fmt.Fprintln(&out, "Estimated cost unavailable (daemon does not provide prices)")
	} else {
		fmt.Fprintf(&out, "Pricing snapshot: %s", r.Pricing.Version)
		if r.Pricing.LastSuccess != nil {
			fmt.Fprintf(&out, " (%s)", r.Pricing.LastSuccess.UTC().Format(time.RFC3339Nano))
		}
		fmt.Fprintln(&out)
	}
	fmt.Fprintln(&out)
	for _, native := range []struct {
		title      string
		background color.Color
		section    *report.Section
		surfaceColumns
	}{
		{"Anthropic", anthropicSurfaceColor, r.Anthropic, anthropicColumns},
		{"OpenAI", openAISurfaceColor, r.OpenAI, openAIColumns},
	} {
		if native.section == nil {
			continue
		}
		fmt.Fprintln(titleWriter, surfaceTitleStyle(surfaceTextColor, native.background).Render(native.title))
		if native.section.Total.Turns == 0 {
			fmt.Fprintln(&out, "No stored Turns in the selected range.")
		}
		if err := renderTables(&out, r.Period, native.section, native.primary, true, r.Pricing != nil); err != nil {
			return "", err
		}
		if details {
			fmt.Fprintln(&out, "Secondary native counts")
			if err := renderTables(&out, r.Period, native.section, native.secondary, false, r.Pricing != nil); err != nil {
				return "", err
			}
		}
		fmt.Fprintln(&out)
	}
	if details && r.Pricing != nil {
		renderPricingResolutions(&out, r)
	}
	if r.Pricing == nil {
		fmt.Fprintln(&out, "Persisted successful Turns observed by the Usage meter; best-effort and potentially incomplete. Optional-count coverage refers only to stored Turns.")
	}
	return out.String(), nil
}

// prepareTitleTerminal enables ANSI where needed and returns the terminal
// background for use as the Surface title foreground.
func prepareTitleTerminal(stdout io.Writer, profile colorprofile.Profile) color.Color {
	// Forced color can select a color profile even for redirected output.
	file, ok := stdout.(*os.File)
	if !ok || profile == colorprofile.NoTTY || !term.IsTerminal(file.Fd()) {
		return lipgloss.NoColor{}
	}
	// NO_COLOR still permits ANSI text decoration such as bold.
	lipgloss.EnableLegacyWindowsANSI(file)
	if profile == colorprofile.ASCII {
		return lipgloss.NoColor{}
	}
	background, err := lipgloss.BackgroundColor(os.Stdin, file)
	if err != nil || background == nil {
		return lipgloss.NoColor{}
	}
	return background
}

func surfaceTitleStyle(foreground, background color.Color) lipgloss.Style {
	return lipgloss.NewStyle().
		Bold(true).
		Foreground(foreground).
		Background(background).
		Padding(0, 1)
}

type metricColumn struct{ name, label string }

// The two native projections share presentation mechanics. Period totals are
// derived only for terminal display; errors reach Run before its stdout write.
func renderTables(out *strings.Builder, period string, section *report.Section, columns []metricColumn, includeCost, pricingAvailable bool) error {
	rows, notes, err := groupedRows(section.Rows, columns, includeCost, pricingAvailable)
	if err != nil || len(rows) == 0 {
		return err
	}
	if includeCost {
		rendered, coverage := renderTotal("All", section.Total, columns, true, pricingAvailable)
		rows = append(rows, append([]string{"Total"}, rendered...))
		for _, note := range coverage {
			notes = append(notes, "Total / All — "+note)
		}
	}
	renderTable(out, tableHeaders(period, columns, includeCost), rows)
	renderCoverage(out, notes)
	return nil
}

func groupedRows(rows []report.Row, columns []metricColumn, includeCost, pricingAvailable bool) ([][]string, []string, error) {
	renderedGroups := make([][]string, 0, 2*len(rows))
	var notes []string
	for start := 0; start < len(rows); {
		bucket := rows[start].BucketStart
		end := start + 1
		for end < len(rows) && rows[end].BucketStart == bucket {
			end++
		}

		total, err := periodTotal(rows[start:end], columns, includeCost && pricingAvailable)
		if err != nil {
			return nil, nil, err
		}
		renderedTotal, totalCoverage := renderTotal("All", total, columns, includeCost, pricingAvailable)
		renderedGroups = append(renderedGroups, append([]string{bucket}, renderedTotal...))
		for _, note := range totalCoverage {
			notes = append(notes, bucket+" / All — "+note)
		}

		width := 3 + len(columns)
		if includeCost {
			width++
		}
		cells := make([][]string, width)
		for index := start; index < end; index++ {
			model := escapeModel(rows[index].Model)
			cells[0] = append(cells[0], "")
			rendered, coverage := renderTotal(model, rows[index].Total, columns, includeCost, pricingAvailable)
			for column, value := range rendered {
				cells[column+1] = append(cells[column+1], value)
			}
			for _, note := range coverage {
				notes = append(notes, bucket+" / "+model+" — "+note)
			}
		}
		groupRow := make([]string, len(cells))
		for column := range cells {
			groupRow[column] = strings.Join(cells[column], "\n")
		}
		renderedGroups = append(renderedGroups, groupRow)
		start = end
	}
	return renderedGroups, notes, nil
}

// periodTotal derives a terminal-only subtotal from validated model rows.
// Independently valid rows may be mutually inconsistent; checked int64 addition
// rejects their overflow rather than wrapping, saturating, or changing JSON.
func periodTotal(rows []report.Row, columns []metricColumn, includeCost bool) (report.Total, error) {
	total := report.Total{Usage: make(map[string]report.Metric, len(columns))}
	for _, row := range rows {
		if err := addPeriodCount(&total.Turns, row.Turns, "Turns"); err != nil {
			return report.Total{}, err
		}
		if includeCost {
			for _, counter := range []struct {
				total *int64
				value int64
				name  string
			}{
				{&total.Cost.PricedTurns, row.Cost.PricedTurns, "priced Turns"},
				{&total.Cost.Unpriced.UnknownModel, row.Cost.Unpriced.UnknownModel, "unknown-model exclusions"},
				{&total.Cost.Unpriced.AmbiguousModel, row.Cost.Unpriced.AmbiguousModel, "ambiguous-model exclusions"},
				{&total.Cost.Unpriced.MissingRate, row.Cost.Unpriced.MissingRate, "missing-rate exclusions"},
				{&total.Cost.Unpriced.MissingUsage, row.Cost.Unpriced.MissingUsage, "missing-usage exclusions"},
				{&total.Cost.Unpriced.InconsistentUsage, row.Cost.Unpriced.InconsistentUsage, "inconsistent-usage exclusions"},
			} {
				if err := addPeriodCount(counter.total, counter.value, counter.name); err != nil {
					return report.Total{}, err
				}
			}
			if row.Cost.Amount != nil {
				if total.Cost.Amount == nil {
					amount := *row.Cost.Amount
					total.Cost.Amount = &amount
				} else {
					amount, err := total.Cost.Amount.Add(*row.Cost.Amount)
					if err != nil {
						return report.Total{}, fmt.Errorf("terminal text period cost subtotal overflow: %w; narrow the date range or model/Surface selection", err)
					}
					total.Cost.Amount = &amount
				}
			}
		}
		for _, column := range columns {
			source := row.Usage[column.name]
			metric := total.Usage[column.name]
			if err := addPeriodCount(&metric.ReportedTurns, source.ReportedTurns, column.label+" coverage"); err != nil {
				return report.Total{}, err
			}
			if source.Sum != nil {
				if metric.Sum == nil {
					metric.Sum = new(int64)
				}
				if err := addPeriodCount(metric.Sum, *source.Sum, column.label+" sum"); err != nil {
					return report.Total{}, err
				}
			}
			total.Usage[column.name] = metric
		}
	}
	return total, nil
}

func addPeriodCount(total *int64, value int64, field string) error {
	if value > math.MaxInt64-*total {
		return periodSubtotalOverflow(field)
	}
	*total += value
	return nil
}

func periodSubtotalOverflow(field string) error {
	return fmt.Errorf("terminal text period subtotal exceeds int64 while accumulating %s; narrow the date range or model/Surface selection", field)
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

func tableHeaders(period string, columns []metricColumn, includeCost bool) []string {
	heading := strings.ToUpper(period[:1]) + period[1:]
	headers := []string{heading, "Model(s)"}
	if includeCost {
		headers = append(headers, "Est. Cost ($)")
	}
	headers = append(headers, "Turns")
	for _, column := range columns {
		headers = append(headers, column.label)
	}
	return headers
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

func renderTotal(model string, total report.Total, columns []metricColumn, includeCost, pricingAvailable bool) ([]string, []string) {
	row := []string{model}
	var coverage []string
	if includeCost {
		value := "—"
		if pricingAvailable && total.Cost.Amount != nil {
			value = "$" + formatUSD(*total.Cost.Amount)
			if total.Cost.PricedTurns < total.Turns {
				value += "*"
			}
		}
		row = append(row, value)
		if pricingAvailable && total.Turns > 0 && total.Cost.PricedTurns < total.Turns {
			parts := []string{fmt.Sprintf("estimated cost: %s/%s priced stored Turns", count(total.Cost.PricedTurns), count(total.Turns))}
			for _, reason := range []struct {
				name  string
				count int64
			}{
				{"unknown_model", total.Cost.Unpriced.UnknownModel},
				{"ambiguous_model", total.Cost.Unpriced.AmbiguousModel},
				{"missing_rate", total.Cost.Unpriced.MissingRate},
				{"missing_usage", total.Cost.Unpriced.MissingUsage},
				{"inconsistent_usage", total.Cost.Unpriced.InconsistentUsage},
			} {
				if reason.count != 0 {
					parts = append(parts, reason.name+"="+count(reason.count))
				}
			}
			coverage = append(coverage, strings.Join(parts, "; "))
		}
	}
	row = append(row, count(total.Turns))
	for _, column := range columns {
		metric := total.Usage[column.name]
		value := "—"
		if metric.Sum != nil {
			value = count(*metric.Sum)
			if metric.ReportedTurns < total.Turns {
				value += "*"
			}
		}
		row = append(row, value)
		if metric.ReportedTurns > 0 && metric.ReportedTurns < total.Turns {
			coverage = append(coverage, fmt.Sprintf("%s: %s/%s stored Turns", strings.ToLower(column.label), count(metric.ReportedTurns), count(total.Turns)))
		}
	}
	return row, coverage
}

func renderCoverage(out *strings.Builder, notes []string) {
	for _, note := range notes {
		fmt.Fprintf(out, "  %s\n", note)
	}
}

func renderPricingResolutions(out *strings.Builder, r report.Report) {
	type resolution struct {
		reported string
		match    report.PricingMatch
	}
	seen := make(map[resolution]struct{})
	var resolutions []resolution
	appendResolution := func(model report.ModelTotal) {
		item := resolution{reported: model.Model, match: model.PricingMatch}
		if _, duplicate := seen[item]; duplicate {
			return
		}
		seen[item] = struct{}{}
		resolutions = append(resolutions, item)
	}
	for _, section := range []*report.Section{r.Anthropic, r.OpenAI} {
		if section == nil {
			continue
		}
		for _, row := range section.Rows {
			appendResolution(row.ModelTotal)
		}
		for _, model := range section.Models {
			appendResolution(model)
		}
	}
	if len(resolutions) == 0 {
		return
	}
	fmt.Fprintln(out, "Pricing model resolutions (Reported → Pricing)")
	for _, item := range resolutions {
		fmt.Fprintf(out, "  %s → ", escapeModel(item.reported))
		switch item.match.Status {
		case report.PricingMatchMatched:
			fmt.Fprintf(out, "%s/%s (%s)\n", escapeModel(item.match.Provider), escapeModel(item.match.Model), item.match.Method)
		case report.PricingMatchUnknown:
			fmt.Fprintln(out, "unknown")
		case report.PricingMatchAmbiguous:
			fmt.Fprintln(out, "ambiguous")
		}
	}
	fmt.Fprintln(out, "A matched Pricing model does not guarantee priceability; rates and native usage must also be complete.")
	fmt.Fprintln(out)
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
