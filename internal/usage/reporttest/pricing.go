package reporttest

import (
	"context"
	"testing"

	"github.com/ningw42/copilotd/internal/usage/pricing"
)

type fixedPricingSource struct {
	snapshot *pricing.Snapshot
	status   pricing.SnapshotStatus
}

func (s *fixedPricingSource) Current(ctx context.Context, limit pricing.ProjectionLimit) (*pricing.Snapshot, pricing.SnapshotStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, pricing.SnapshotStatus{}, err
	}
	if s.snapshot.IdentityBytes() > limit.MaxIdentityBytes {
		return nil, pricing.SnapshotStatus{}, pricing.ErrProjectionLimit
	}
	return s.snapshot, s.status, nil
}

// EmptyPrices excludes every Turn as an unknown model.
func EmptyPrices(t *testing.T) pricing.Source {
	t.Helper()
	return Prices(t, `{}`, pricing.SnapshotStatus{Source: "fallback", Version: "sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"})
}

// Prices supplies synthetic OpenAI models without a cache or network.
func Prices(t *testing.T, models string, status pricing.SnapshotStatus) pricing.Source {
	t.Helper()
	return PricesRaw(t, `{"openai":{"id":"openai","models":`+models+`},"anthropic":{"id":"anthropic","models":{}},"google":{"id":"google","models":{}},"xai":{"id":"xai","models":{}}}`, status)
}

// PricesRaw parses a synthetic multi-provider snapshot.
func PricesRaw(t *testing.T, raw string, status pricing.SnapshotStatus) pricing.Source {
	t.Helper()
	snapshot, err := pricing.ParseSnapshot(context.Background(), []byte(raw))
	if err != nil {
		t.Fatalf("parse pricing fixture: %v", err)
	}
	return &fixedPricingSource{snapshot: snapshot, status: status}
}
