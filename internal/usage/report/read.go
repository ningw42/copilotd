package report

import (
	"context"
	"errors"
	"math"
	"sort"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/pricing"
)

const (
	MaxRows               = 1000000
	MaxGroups             = 10000
	MaxDistinctModelBytes = 1 << 20
)

type readLimits struct {
	maxRows, maxGroups, maxDistinctModelBytes int
}

func productionReadLimits() readLimits {
	return readLimits{
		maxRows:               MaxRows,
		maxGroups:             MaxGroups,
		maxDistinctModelBytes: MaxDistinctModelBytes,
	}
}

type readBudget struct {
	limits                readLimits
	identities            map[string]string
	retainedBytes, groups int
}

func (b *readBudget) remainingIdentityBytes() int {
	return max(0, b.limits.maxDistinctModelBytes-b.retainedBytes)
}

func (b *readBudget) retainIdentityBytes(size int) error {
	if size < 0 || size > b.remainingIdentityBytes() {
		return tooLarge()
	}
	b.retainedBytes += size
	return nil
}

type groupKey struct{ bucket, model string }

type valuedTurn struct {
	key        groupKey
	match      PricingMatch
	cost       pricing.Contribution
	accounting usage.Accounting
}

type sectionBuilder struct {
	metrics []NativeMetric
	models  map[string]*ModelTotal
	groups  map[groupKey]*Total
	section *Section
}

func newSection(metrics []NativeMetric) *sectionBuilder {
	return &sectionBuilder{
		metrics: metrics,
		models:  map[string]*ModelTotal{},
		groups:  map[groupKey]*Total{},
		section: &Section{Rows: []Row{}, Models: []ModelTotal{}, Total: emptyTotal(metrics)},
	}
}

func (r *Reporter) aggregate(ctx context.Context, result *Report, budget *readBudget, valuation *pricing.Valuer) error {
	scan := HistoryScan{StartMS: result.WindowStart.UnixMilli(), EndMS: result.WindowEnd.UnixMilli(), Model: result.Model, MaxRows: budget.limits.maxRows}
	if result.SchemaVersion == 1 {
		return r.aggregateV1(ctx, result, budget, valuation, scan)
	}
	if result.Protocol != AllProtocols {
		scan.Protocol = usage.Protocol(result.Protocol)
	}
	builder := newUnified(result, budget)
	if err := r.scan(ctx, result.Buckets, scan, budget, valuation, builder.add); err != nil {
		return err
	}
	return builder.finish(ctx)
}

// The v1 projection stays independent: its native-only sums need not fit the
// comparable complete-input count, and its group budget counts each Surface.
func (r *Reporter) aggregateV1(ctx context.Context, result *Report, budget *readBudget, valuation *pricing.Valuer, scan HistoryScan) error {
	var messages, responses *sectionBuilder
	if result.Surface == "anthropic" {
		scan.Protocol = usage.ProtocolMessages
	} else if result.Surface == "openai" {
		scan.Protocol = usage.ProtocolResponses
	}
	if scan.Includes(usage.ProtocolMessages) {
		messages = newSection(AnthropicNativeMetrics())
		result.Anthropic = messages.section
	}
	if scan.Includes(usage.ProtocolResponses) {
		responses = newSection(OpenAINativeMetrics())
		result.OpenAI = responses.section
	}
	err := r.scan(ctx, result.Buckets, scan, budget, valuation, func(_ int, turn StoredTurn, valued valuedTurn) error {
		switch native := turn.Usage.(type) {
		case usage.MessagesUsage:
			return addTurn(messages, budget, valued, usage.MessagesProjection(), native)
		case usage.ResponsesUsage:
			return addTurn(responses, budget, valued, usage.ResponsesProjection(), native)
		default:
			return ErrHistoryUnavailable
		}
	})
	if err != nil {
		return err
	}
	for _, section := range []*sectionBuilder{messages, responses} {
		if section != nil {
			if err := section.finish(ctx); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

func (r *Reporter) scan(ctx context.Context, buckets []Bucket, scan HistoryScan, budget *readBudget, valuation *pricing.Valuer, visit func(int, StoredTurn, valuedTurn) error) error {
	bucket := 0
	return r.history.Scan(ctx, scan, func(turn StoredTurn) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Use UTC intervals even when a historical clock reversal displays yesterday.
		for bucket < len(buckets) && turn.AtMS >= buckets[bucket].RangeEnd.UnixMilli() {
			bucket++
		}
		if bucket == len(buckets) || turn.AtMS < buckets[bucket].RangeStart.UnixMilli() {
			return ErrHistoryUnavailable
		}
		model, interned := budget.identities[turn.Model]
		if !interned {
			if err := budget.retainIdentityBytes(len(turn.Model)); err != nil {
				return err
			}
			model = turn.Model
			budget.identities[model] = model
		}
		accounting := usage.Account(turn.Usage, turn.Evidence)
		contribution, match, err := valuation.Value(ctx, model, accounting, turn.Evidence)
		if err != nil {
			return err
		}
		return visit(bucket, turn, valuedTurn{key: groupKey{buckets[bucket].StartDate, model}, match: reportPricingMatch(match), cost: contribution, accounting: accounting})
	})
}

func addTurn[U usage.Usage](s *sectionBuilder, budget *readBudget, turn valuedTurn, projection usage.Projection[U], native U) error {
	if s == nil {
		return ErrHistoryUnavailable
	}
	key := turn.key
	if s.groups[key] == nil {
		budget.groups++
		if budget.groups > budget.limits.maxGroups {
			return tooLarge()
		}
		total := emptyTotal(s.metrics)
		s.groups[key] = &total
	}
	if s.models[key.model] == nil {
		s.models[key.model] = &ModelTotal{Model: key.model, PricingMatch: turn.match, Total: emptyTotal(s.metrics)}
	}
	totals := [...]*Total{s.groups[key], &s.models[key.model].Total, &s.section.Total}
	for _, total := range totals {
		if total.Turns == math.MaxInt64 {
			return overflow()
		}
		total.Turns++
		if err := addCost(&total.Cost, turn.cost); err != nil {
			return err
		}
	}
	for _, count := range projection.All() {
		value, ok := count.Value(native)
		if !ok {
			continue
		}
		for _, total := range totals {
			m := total.Usage[count.Name()]
			if m.Sum == nil {
				m.Sum = new(int64)
			}
			if value > math.MaxInt64-*m.Sum || m.ReportedTurns == math.MaxInt64 {
				return overflow()
			}
			*m.Sum += value
			m.ReportedTurns++
			total.Usage[count.Name()] = m
		}
	}
	return nil
}

func (s *sectionBuilder) finish(ctx context.Context) error {
	section := s.section
	for key, total := range s.groups {
		if err := ctx.Err(); err != nil {
			return err
		}
		section.Rows = append(section.Rows, Row{BucketStart: key.bucket, ModelTotal: ModelTotal{Model: key.model, Total: *total, PricingMatch: s.models[key.model].PricingMatch}})
	}
	for _, model := range s.models {
		if err := ctx.Err(); err != nil {
			return err
		}
		section.Models = append(section.Models, *model)
	}
	sort.Slice(section.Rows, func(i, j int) bool {
		a, b := section.Rows[i], section.Rows[j]
		return a.BucketStart < b.BucketStart || a.BucketStart == b.BucketStart && a.Model < b.Model
	})
	sort.Slice(section.Models, func(i, j int) bool { return section.Models[i].Model < section.Models[j].Model })
	return ctx.Err()
}

func addCost(cost *Cost, contribution pricing.Contribution) error {
	if contribution.Reason != "" {
		if cost.PricedTurns == 0 {
			cost.Amount = nil
		}
		var count *int64
		switch contribution.Reason {
		case pricing.ExclusionUnknownModel:
			count = &cost.Unpriced.UnknownModel
		case pricing.ExclusionAmbiguousModel:
			count = &cost.Unpriced.AmbiguousModel
		case pricing.ExclusionMissingRate:
			count = &cost.Unpriced.MissingRate
		case pricing.ExclusionMissingUsage:
			count = &cost.Unpriced.MissingUsage
		case pricing.ExclusionInconsistentUsage:
			count = &cost.Unpriced.InconsistentUsage
		default:
			return errors.New("invalid pricing exclusion")
		}
		if *count == math.MaxInt64 {
			return overflow()
		}
		*count = *count + 1
		return nil
	}
	if cost.PricedTurns == math.MaxInt64 {
		return overflow()
	}
	var current pricing.Amount
	if cost.Amount != nil {
		current = *cost.Amount
	}
	total, err := current.Add(contribution.Amount)
	if err != nil {
		return err
	}
	cost.PricedTurns++
	cost.Amount = &total
	return nil
}

func overflow() error {
	return &Error{Code: Overflow, Message: "Exact aggregation exceeds supported numeric bounds; narrow the date range or model selection."}
}
