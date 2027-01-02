package reporthttp

import (
	"testing"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/report"
)

// Exercise multiple Protocols with the same input basis without adding any
// to the registry. Each synthetic key uses the same real count declaration.
func TestCoverageCannotBorrowInputFromAnotherProtocol(t *testing.T) {
	count := func(sum, turns int64) report.Count { return report.Count{Sum: &sum, CoveredTurns: turns} }
	for spec := range usage.Protocols() {
		t.Run(string(spec.Protocol()), func(t *testing.T) {
			names := spec.ComparableMetrics()
			lookup := func(usage.Protocol) (usage.ProtocolSpec, bool) { return spec, true }
			a := report.Aggregate{
				Turns: 2,
				ByProtocol: map[usage.Protocol]*report.NativeTotal{
					"a": {Turns: 1, Usage: map[string]report.Count{
						names.Input: count(1, 1), names.Output: count(0, 1), names.CacheRead: count(0, 1), names.CacheWrite: count(0, 1),
					}},
					"b": {Turns: 1, Usage: map[string]report.Count{
						names.Input: count(9, 1), names.Output: count(0, 1), names.CacheRead: count(3, 1),
					}},
				},
				Usage: report.ComparableUsage{Input: count(10, 2), UncachedInput: count(10, 2), Output: count(0, 2), CacheRead: count(3, 2), CacheWrite: count(0, 1)},
			}
			derived := &a.Usage.UncachedInput
			if spec.InputBasis() == usage.InputExclusive {
				derived = &a.Usage.Input
			}
			// Only A reports writes. Its full native input must be conserved;
			// neither B's input nor its cache read can affect the derived sum.
			for _, sum := range []int64{1, 0, 10} {
				*derived = count(sum, 1)
				if validCoverage(a, lookup) != (sum == 1) {
					t.Errorf("derived sum %d: only 1 is possible", sum)
				}
			}
		})
	}
}
