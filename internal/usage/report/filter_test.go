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
	for _, model := range []string{"Model", "model", " model ", "é", "e\u0301", "模型", " ", "model\x00suffix", "' OR 1=1 --"} {
		requested := "requested-only"
		responses := turn("2026-09-01T12:00:00Z", model, usage.ResponsesUsage{InputTokens: 8012, OutputTokens: 9, ReasoningTokens: ptr(4), TotalTokens: ptr(8021)})
		responses.RequestedModel = &requested
		messages := responses
		messages.Usage = usage.MessagesUsage{InputTokens: 12, OutputTokens: 9, CacheCreationInputTokens: ptr(2000), CacheReadInputTokens: ptr(6000)}
		turns = append(turns, messages, responses)
	}
	history := reporttest.History(turns...)
	for _, protocol := range []report.ProtocolFilter{"messages", "responses", "all"} {
		for _, model := range []string{"Model", "model", " model ", "é", "e\u0301", "模型", " ", "model\x00suffix", "' OR 1=1 --", "requested-only", "unknown", "MODEL"} {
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
				if model == "requested-only" || model == "unknown" || model == "MODEL" {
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
					want = 2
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
