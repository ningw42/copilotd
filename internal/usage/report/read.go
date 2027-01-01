package report

import (
	"context"
	"errors"
	"math"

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
	limits        readLimits
	identities    map[string]string
	retainedBytes int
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

func (r *Reporter) aggregate(ctx context.Context, result *Report, budget *readBudget, valuation *pricing.Valuer) error {
	scan := HistoryScan{StartMS: result.WindowStart.UnixMilli(), EndMS: result.WindowEnd.UnixMilli(), Model: result.Model, MaxRows: budget.limits.maxRows}
	if result.Protocol != AllProtocols {
		scan.Protocol = usage.Protocol(result.Protocol)
	}
	builder := newUnified(result, budget)
	buckets := result.Buckets
	bucket := 0
	err := r.history.Scan(ctx, scan, func(turn StoredTurn) error {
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
		return builder.add(bucket, turn, valuedTurn{key: groupKey{buckets[bucket].StartDate, model}, match: reportPricingMatch(match), cost: contribution, accounting: accounting})
	})
	if err != nil {
		return err
	}
	return builder.finish(ctx)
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
