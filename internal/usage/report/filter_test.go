package report_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/reporttest"
)

func TestQueryRejectsOversizedModelFilterBeforeScanningHistory(t *testing.T) {
	// Unlike raw HTTP, direct Query callers are not under the 16 KiB query cap.
	// Never compare a too-large matching identity before applying its size cap.
	model := strings.Repeat("x", report.MaxModelBytes+1)
	q := selection()
	q.Model = &model
	r, err := newReporter(t, reporttest.UnexpectedHistory{T: t}).Query(context.Background(), q)
	var failure *report.Error
	if !errors.As(err, &failure) || failure.Code != report.TooLarge || r.SchemaVersion != 0 {
		t.Fatalf("oversized filter before scan: %+v %v", r, err)
	}
}

func TestQueryFiltersExactReportedModelAcrossProtocols(t *testing.T) {
	var turns []usage.Turn
	filters := []report.ProtocolFilter{report.AllProtocols}
	for spec := range usage.Protocols() {
		filters = append(filters, report.ProtocolFilter(spec.Protocol()))
		counts := make([]*int64, spec.CountLen())
		for i, count := range spec.Counts() {
			switch count.Role {
			case usage.RoleInput:
				counts[i] = ptr(8012)
			case usage.RoleOutput:
				counts[i] = ptr(9)
			case usage.RoleCacheRead, usage.RoleCacheWrite:
				counts[i] = ptr(0)
			}
		}
		native, err := spec.Decode(counts)
		if err != nil {
			t.Fatal(err)
		}
		for _, model := range []string{"Model", "model", " model ", "é", "e\u0301", "模型", " ", "model\x00suffix", "' OR 1=1 --"} {
			turns = append(turns, turn("2026-09-01T12:00:00Z", model, native))
		}
	}
	history := reporttest.History(turns...)
	for _, protocol := range filters {
		for _, model := range []string{"Model", "model", " model ", "é", "e\u0301", "模型", " ", "model\x00suffix", "' OR 1=1 --", "unknown", "MODEL"} {
			t.Run(string(protocol)+"/"+model, func(t *testing.T) {
				q := selection()
				q.Protocol, q.Model = protocol, &model
				r, err := newReporter(t, history).Query(context.Background(), q)
				if err != nil {
					t.Fatal(err)
				}
				if r.Model == nil || *r.Model != model || r.Protocol != protocol {
					t.Fatalf("effective filter: %+v", r)
				}
				if model == "unknown" || model == "MODEL" {
					if r.Rows == nil || r.Models == nil || len(r.Rows) != 0 || len(r.Models) != 0 || r.Total.Turns != 0 || *r.Total.Usage.Input.Sum != 0 {
						t.Fatalf("selected empty: %+v", r)
					}
					return
				}
				if len(r.Rows) != 1 || len(r.Models) != 1 || r.Rows[0].Model != model || r.Models[0].Model != model {
					t.Fatalf("exact identity: %+v", r)
				}
				want := int64(1)
				if protocol == "all" {
					want = int64(len(filters) - 1)
				}
				for _, a := range []report.Aggregate{r.Rows[0].Aggregate, r.Models[0].Aggregate, r.Total} {
					if a.Turns != want || *a.Usage.Input.Sum != 8012*want || *a.Usage.Output.Sum != 9*want {
						t.Fatalf("comparable total: %+v", a)
					}
				}
			})
		}
	}
}
