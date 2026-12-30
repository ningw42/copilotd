package reportcli

import (
	"image/color"
	"slices"
	"testing"

	"charm.land/lipgloss/v2"
	"github.com/ningw42/copilotd/internal/usage/report"
)

func TestSurfaceTitleStylesUseTerminalBaseAndDistinctBrandBackgrounds(t *testing.T) {
	terminalBase := lipgloss.Color("#1E1E2E")
	for _, tc := range []struct {
		name       string
		background color.Color
	}{
		{"Anthropic", anthropicSurfaceColor},
		{"OpenAI", openAISurfaceColor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			style := surfaceTitleStyle(terminalBase, tc.background)
			if !style.GetBold() {
				t.Error("Surface title is not bold")
			}
			if got := style.GetForeground(); got != terminalBase {
				t.Errorf("foreground = %v, want terminal base %v", got, terminalBase)
			}
			if got := style.GetBackground(); got != tc.background {
				t.Errorf("background = %v, want %v", got, tc.background)
			}
			if top, right, bottom, left := style.GetPadding(); top != 0 || right != 1 || bottom != 0 || left != 1 {
				t.Errorf("padding = (%d, %d, %d, %d), want (0, 1, 0, 1)", top, right, bottom, left)
			}
		})
	}
	if anthropicSurfaceColor == openAISurfaceColor {
		t.Fatal("Surface backgrounds must remain distinct")
	}
}

func TestSurfaceColumnsCoverEachReportMetricExactlyOnce(t *testing.T) {
	for _, tc := range []struct {
		name    string
		columns surfaceColumns
		metrics []string
	}{
		{"Anthropic", anthropicColumns, report.AnthropicMetrics()},
		{"OpenAI", openAIColumns, report.OpenAIMetrics()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var shown []string
			for _, column := range slices.Concat(tc.columns.primary, tc.columns.secondary) {
				if column.label == "" {
					t.Errorf("column %s has no label", column.name)
				}
				shown = append(shown, column.name)
			}
			slices.Sort(shown)
			want := slices.Sorted(slices.Values(tc.metrics))
			if !slices.Equal(shown, want) {
				t.Errorf("primary and secondary columns = %v, want each report metric exactly once %v", shown, want)
			}
		})
	}
}
