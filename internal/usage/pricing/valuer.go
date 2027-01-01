package pricing

import (
	"context"
	"errors"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/modelmatch"
)

// Valuer belongs to one report. Its matcher shares the immutable snapshot's
// identities; the caller budgets and interns Reported model strings separately.
type Valuer struct {
	snapshot *Snapshot
	matcher  *modelmatch.Matcher
	memo     map[string]selection
}

type selection struct {
	match  modelmatch.Resolution
	tariff Tariff
}

// Capture takes one local snapshot and returns the exact identity-byte charge
// for the snapshot and matcher together. It never refreshes the source.
func Capture(ctx context.Context, source Source, maxIdentityBytes int) (*Valuer, SnapshotStatus, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, SnapshotStatus{}, 0, err
	}
	if source == nil {
		return nil, SnapshotStatus{}, 0, errors.New("pricing source is unavailable")
	}
	snapshot, status, err := source.Current(ctx, ProjectionLimit{MaxIdentityBytes: maxIdentityBytes})
	if err != nil {
		return nil, SnapshotStatus{}, 0, err
	}
	if snapshot == nil {
		return nil, SnapshotStatus{}, 0, errors.New("pricing source returned no snapshot")
	}
	charged := snapshot.IdentityBytes()
	if charged > maxIdentityBytes {
		return nil, SnapshotStatus{}, 0, ErrProjectionLimit
	}
	matcher, err := modelmatch.New(ctx, snapshot.identities, modelmatch.RetentionLimit{MaxIdentityBytes: maxIdentityBytes - charged})
	if errors.Is(err, modelmatch.ErrRetentionLimit) {
		return nil, SnapshotStatus{}, 0, ErrProjectionLimit
	}
	if err != nil {
		return nil, SnapshotStatus{}, 0, err
	}
	return &Valuer{snapshot: snapshot, matcher: matcher, memo: make(map[string]selection)}, status, charged + matcher.RetainedIdentityBytes(), nil
}

// Value memoizes only the model selection, never the schedule, context band
// or contribution. Calls within a report must be sequential.
func (v *Valuer) Value(ctx context.Context, reportedModel string, a usage.Accounting, evidence usage.Evidence) (Contribution, modelmatch.Resolution, error) {
	if err := ctx.Err(); err != nil {
		return Contribution{}, modelmatch.Resolution{}, err
	}
	selected, ok := v.memo[reportedModel]
	if !ok {
		// Normalizing a large Reported model can take several passes over
		// its bytes. Check cancellation again before retaining the result.
		selected.match = v.matcher.Resolve(reportedModel)
		if err := ctx.Err(); err != nil {
			return Contribution{}, modelmatch.Resolution{}, err
		}
		if selected.match.Status == modelmatch.StatusMatched {
			// A known model with no tariff has no rates, not an unknown identity.
			selected.tariff, _ = v.snapshot.Tariff(selected.match.Identity)
		}
		v.memo[reportedModel] = selected
	}
	switch selected.match.Status {
	case modelmatch.StatusUnknown:
		return Contribution{Reason: ExclusionUnknownModel}, selected.match, nil
	case modelmatch.StatusAmbiguous:
		return Contribution{Reason: ExclusionAmbiguousModel}, selected.match, nil
	case modelmatch.StatusMatched:
		value, err := selected.tariff.Value(a, evidence)
		return value, selected.match, err
	default:
		return Contribution{}, modelmatch.Resolution{}, errors.New("invalid pricing resolution")
	}
}
