package reportcli

import (
	"strings"
	"testing"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/report"
)

func TestDetailsCoverEveryNativeMetricExactlyOnce(t *testing.T) {
	for _, protocol := range []usage.Protocol{usage.ProtocolMessages, usage.ProtocolResponses} {
		want := make(map[string]bool)
		for _, metric := range report.NativeMetrics(protocol) {
			want[metric.Name] = true
		}
		for _, view := range nativeViews {
			if view.protocol != protocol {
				continue
			}
			for _, column := range view.columns {
				if !want[column.name] || strings.TrimSpace(column.label) == "" {
					t.Errorf("%s: unexpected, duplicate or unlabeled column %+v", protocol, column)
				}
				delete(want, column.name)
			}
		}
		if len(want) != 0 {
			t.Errorf("%s: missing metrics %v", protocol, want)
		}
	}
}
