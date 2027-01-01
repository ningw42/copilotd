package report

import (
	"context"
	"errors"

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

func (r *Reporter) aggregate(ctx context.Context, result *Report, budget *readBudget, valuation *pricing.Valuer) error {
	scan := HistoryScan{StartMS: result.WindowStart.UnixMilli(), EndMS: result.WindowEnd.UnixMilli(), Model: result.Model, MaxRows: budget.limits.maxRows}
	if result.Protocol != AllProtocols {
		scan.Protocol = usage.Protocol(result.Protocol)
	}
	builder := newUnified(result, budget, valuation)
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
		return builder.add(ctx, bucket, turn)
	})
	if err != nil {
		return err
	}
	return builder.finish(ctx)
}

func addCost(cost *Cost, contribution pricing.Contribution) error {
	if contribution.Reason != "" {
		switch contribution.Reason {
		case pricing.ExclusionUnknownModel:
			cost.Unpriced.UnknownModel++
		case pricing.ExclusionAmbiguousModel:
			cost.Unpriced.AmbiguousModel++
		case pricing.ExclusionMissingRate:
			cost.Unpriced.MissingRate++
		case pricing.ExclusionMissingUsage:
			cost.Unpriced.MissingUsage++
		case pricing.ExclusionInconsistentUsage:
			cost.Unpriced.InconsistentUsage++
		default:
			return errors.New("invalid pricing exclusion")
		}
		return nil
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
