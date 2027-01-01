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
	if !errors.As(err, &failure) || failure.Code != report.TooLarge || r.OpenAI != nil {
		t.Fatalf("oversized filter before scan: %+v %v", r, err)
	}
}

func TestQueryFiltersExactReportedModelAcrossNativeSurfaces(t *testing.T) {
	var turns []usage.Turn
	for _, model := range []string{"Model", "model", " model ", "é", "e\u0301", "模型", " ", "model\x00suffix", "' OR 1=1 --"} {
		requested := "requested-only"
		o := turn("2026-09-01T12:00:00Z", model, usage.OpenAIUsage{InputTokens: 8012, OutputTokens: 9, ReasoningTokens: ptr(4), TotalTokens: ptr(8021)})
		o.RequestedModel = &requested
		a := o
		a.Usage = usage.AnthropicUsage{InputTokens: 12, OutputTokens: 9, CacheCreationInputTokens: ptr(2000), CacheReadInputTokens: ptr(6000)}
		turns = append(turns, a, o)
	}
	history := reporttest.History(turns...)
	for _, surface := range []string{"anthropic", "openai", "all"} {
		for _, model := range []string{"Model", "model", " model ", "é", "e\u0301", "模型", " ", "model\x00suffix", "' OR 1=1 --", "requested-only", "unknown", "MODEL"} {
			t.Run(surface+"/"+model, func(t *testing.T) {
				q := selection()
				q.Surface, q.Model = surface, &model
				r, err := newReporter(t, history).Query(context.Background(), q)
				if err != nil {
					t.Fatal(err)
				}
				if r.Model == nil || *r.Model != model || r.Surface != surface {
					t.Fatalf("effective filter: %+v", r)
				}
				for _, native := range []struct {
					name    string
					section *report.Section
					input   int64
				}{{"anthropic", r.Anthropic, 12}, {"openai", r.OpenAI, 8012}} {
					if surface != "all" && surface != native.name {
						if native.section != nil {
							t.Fatal("unselected section present")
						}
						continue
					}
					s := native.section
					if s == nil {
						t.Fatal("selected section absent")
					}
					if model == "requested-only" || model == "unknown" || model == "MODEL" {
						if s.Rows == nil || s.Models == nil || len(s.Rows) != 0 || len(s.Models) != 0 || s.Total.Turns != 0 || *s.Total.Usage["input_tokens"].Sum != 0 {
							t.Fatalf("selected empty: %+v", s)
						}
						continue
					}
					if len(s.Rows) != 1 || len(s.Models) != 1 || s.Rows[0].Model != model || s.Models[0].Model != model {
						t.Fatalf("exact identity: %+v", s)
					}
					for _, total := range []report.Total{s.Rows[0].Total, s.Models[0].Total, s.Total} {
						if total.Turns != 1 || *total.Usage["input_tokens"].Sum != native.input || *total.Usage["output_tokens"].Sum != 9 {
							t.Fatalf("native total: %+v", total)
						}
					}
				}
			})
		}
	}
}
