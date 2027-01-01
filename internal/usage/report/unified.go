package report

import (
	"context"
	"math"
	"sort"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/pricing"
)

// Count is a sum over just the Turns for which the quantity is known.
// An empty aggregate has exact zeroes; no coverage in a nonempty one is nil.
type Count struct {
	Sum          *int64 `json:"sum,string"`
	CoveredTurns int64  `json:"covered_turns,string"`
}

type ComparableUsage struct {
	Input         Count `json:"input"`
	Output        Count `json:"output"`
	CacheWrite    Count `json:"cache_write"`
	CacheRead     Count `json:"cache_read"`
	UncachedInput Count `json:"uncached_input"`
}

type NativeTotal struct {
	Turns int64            `json:"turns,string"`
	Usage map[string]Count `json:"usage"`
}

type TransportTotal struct {
	Protocol  usage.Protocol  `json:"protocol"`
	Transport usage.Transport `json:"transport"`
	Turns     int64           `json:"turns,string"`
}

func (t TransportTotal) Less(other TransportTotal) bool {
	return t.Protocol < other.Protocol || t.Protocol == other.Protocol && t.Transport < other.Transport
}

// Aggregate is common to a row, a calendar period, a model and the whole range.
// Only represented Protocols and (Protocol, Transport) pairs are present.
type Aggregate struct {
	Turns      int64                           `json:"turns,string"`
	Usage      ComparableUsage                 `json:"usage"`
	ByProtocol map[usage.Protocol]*NativeTotal `json:"by_protocol"`
	Transports []TransportTotal                `json:"transports"`
	Cost       Cost                            `json:"-"`
}

type ModelAggregate struct {
	Model        string
	PricingMatch PricingMatch
	Aggregate
}

type ModelRow struct {
	BucketStart string
	ModelAggregate
}

func (r ModelRow) Less(other ModelRow) bool {
	return r.BucketStart < other.BucketStart || r.BucketStart == other.BucketStart && r.Model < other.Model
}

// The chronological scan never revisits a finished bucket. Only the latest
// row for each model can receive another Turn, even across a local clock fold.
type modelPosition struct {
	rollup, latestRow int
}

type unifiedBuilder struct {
	result    *Report
	budget    *readBudget
	models    map[string]modelPosition
	valuation *pricing.Valuer
}

func newUnified(result *Report, budget *readBudget, valuation *pricing.Valuer) *unifiedBuilder {
	result.Rows = []ModelRow{}
	result.Models = []ModelAggregate{}
	return &unifiedBuilder{result: result, budget: budget, valuation: valuation, models: map[string]modelPosition{}}
}

type valuedTurn struct {
	cost       pricing.Contribution
	accounting usage.Accounting
}

func (b *unifiedBuilder) add(ctx context.Context, bucket int, turn StoredTurn) error {
	r := b.result
	model := turn.Model
	pos, exists := b.models[model]
	// Charge each exact Reported model once, before valuation. Reuse the
	// rollup's string in later rows rather than retaining another scan copy.
	if exists {
		model = r.Models[pos.rollup].Model
	} else if err := b.budget.retainIdentityBytes(len(model)); err != nil {
		return err
	}
	accounting := usage.Account(turn.Usage, turn.Evidence)
	cost, match, err := b.valuation.Value(ctx, model, accounting, turn.Evidence)
	if err != nil {
		return err
	}
	start := r.Buckets[bucket].StartDate
	if !exists || r.Rows[pos.latestRow].BucketStart != start {
		if len(r.Rows) >= b.budget.limits.maxGroups {
			return tooLarge()
		}
		group := ModelAggregate{Model: model, PricingMatch: reportPricingMatch(match)}
		if !exists {
			pos.rollup = len(r.Models)
			r.Models = append(r.Models, group)
		}
		pos.latestRow = len(r.Rows)
		r.Rows = append(r.Rows, ModelRow{BucketStart: start, ModelAggregate: group})
		b.models[model] = pos
	}
	valued := valuedTurn{cost: cost, accounting: accounting}
	totals := [...]*Aggregate{&r.Rows[pos.latestRow].Aggregate, &r.Buckets[bucket].Total, &r.Models[pos.rollup].Aggregate, &r.Total}
	switch native := turn.Usage.(type) {
	case usage.MessagesUsage:
		// HistoryReader has ruled out negative counts. With both cache
		// counts known, a missing signed sum means overflow, not a gap.
		if !accounting.MissingUsage && accounting.CompleteInputInt64 == nil {
			return overflow()
		}
		return accumulate(totals[:], valued, turn.Transport, usage.MessagesProjection(), native)
	case usage.ResponsesUsage:
		return accumulate(totals[:], valued, turn.Transport, usage.ResponsesProjection(), native)
	default:
		return ErrHistoryUnavailable
	}
}

func accumulate[U usage.Usage](totals []*Aggregate, turn valuedTurn, transport usage.Transport, projection usage.Projection[U], native U) error {
	protocol := native.Protocol()
	if !protocol.SupportsTransport(transport) {
		return ErrHistoryUnavailable
	}
	for _, total := range totals {
		if total.ByProtocol == nil {
			total.ByProtocol = make(map[usage.Protocol]*NativeTotal)
		}
		n := total.ByProtocol[protocol]
		if n == nil {
			n = &NativeTotal{Usage: make(map[string]Count, projection.Len())}
			for _, field := range projection.All() {
				n.Usage[field.Name()] = Count{}
			}
			total.ByProtocol[protocol] = n
		}
		// All Turn counters are bounded by the scan's MaxRows.
		total.Turns++
		n.Turns++
		total.recordTransport(protocol, transport)
		if err := total.Usage.add(turn.accounting); err != nil {
			return err
		}
		if err := addCost(&total.Cost, turn.cost); err != nil {
			return err
		}
	}
	for _, field := range projection.All() {
		value, ok := field.Value(native)
		if !ok {
			continue
		}
		for _, total := range totals {
			counts := total.ByProtocol[protocol].Usage
			count := counts[field.Name()]
			if !count.add(&value) {
				return overflow()
			}
			counts[field.Name()] = count
		}
	}
	return nil
}

func (a *Aggregate) recordTransport(protocol usage.Protocol, transport usage.Transport) {
	for i, pair := range a.Transports {
		if pair.Protocol == protocol && pair.Transport == transport {
			a.Transports[i].Turns++
			return
		}
	}
	a.Transports = append(a.Transports, TransportTotal{Protocol: protocol, Transport: transport, Turns: 1})
	sort.Slice(a.Transports, func(i, j int) bool {
		return a.Transports[i].Less(a.Transports[j])
	})
}

func (u *ComparableUsage) add(a usage.Accounting) error {
	if !u.Input.add(a.CompleteInputInt64) || !u.Output.add(&a.Output) || !u.CacheWrite.add(a.CacheWrite) || !u.CacheRead.add(a.CacheRead) || !u.UncachedInput.add(a.OrdinaryInput) {
		return overflow()
	}
	return nil
}

func (c *Count) add(value *int64) bool {
	if value == nil {
		return true
	}
	if c.Sum == nil {
		c.Sum = new(int64)
	}
	if *value > math.MaxInt64-*c.Sum {
		return false
	}
	*c.Sum += *value
	c.CoveredTurns++
	return true
}

func (a *Aggregate) finish() {
	if a.Turns != 0 {
		return
	}
	a.Cost.Amount = new(pricing.Amount)
	a.ByProtocol = map[usage.Protocol]*NativeTotal{}
	a.Transports = []TransportTotal{}
	for _, count := range []*Count{&a.Usage.Input, &a.Usage.Output, &a.Usage.CacheRead, &a.Usage.CacheWrite, &a.Usage.UncachedInput} {
		count.Sum = new(int64)
	}
}

func (b *unifiedBuilder) finish(ctx context.Context) error {
	r := b.result
	r.Total.finish()
	for i := range r.Buckets {
		r.Buckets[i].Total.finish()
	}
	sort.Slice(r.Rows, func(i, j int) bool {
		return r.Rows[i].Less(r.Rows[j])
	})
	sort.Slice(r.Models, func(i, j int) bool { return r.Models[i].Model < r.Models[j].Model })
	return ctx.Err()
}
