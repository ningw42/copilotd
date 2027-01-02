package reportcli

import (
	"strings"
	"testing"

	"github.com/ningw42/copilotd/internal/usage"
)

func TestDetailsCoverEveryNativeMetricExactlyOnce(t *testing.T) {
	want := make(map[usage.Protocol]map[string]bool)
	for spec := range usage.Protocols() {
		columns := make(map[string]bool)
		for _, count := range spec.Counts() {
			columns[count.Name] = true
		}
		want[spec.Protocol()] = columns
	}
	for _, view := range nativeViews {
		columns, ok := want[view.protocol]
		if !ok || strings.TrimSpace(view.title) == "" {
			t.Fatalf("unexpected, duplicate or untitled view for %s", view.protocol)
		}
		delete(want, view.protocol)
		for _, column := range view.columns {
			if !columns[column.name] || strings.TrimSpace(column.label) == "" {
				t.Errorf("%s: unexpected, duplicate or unlabeled column %+v", view.protocol, column)
			}
			delete(columns, column.name)
		}
		if len(columns) != 0 {
			t.Errorf("%s: missing metrics %v", view.protocol, columns)
		}
	}
	for p := range want {
		t.Errorf("missing view for %s", p)
	}
}
