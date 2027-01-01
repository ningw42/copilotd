// Package report owns independent calendar aggregates of persisted native Turns.
// It performs no logging, writer coordination, or upstream work.
package report

import (
	"context"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/modelmatch"
	"github.com/ningw42/copilotd/internal/usage/pricing"
)

// ProtocolFilter admits the report-only "all" selection. A stored Turn
// and a HistoryScan never carry this sentinel as a Protocol.
type ProtocolFilter string

const AllProtocols ProtocolFilter = "all"

func (f ProtocolFilter) Valid() bool {
	return f == AllProtocols || f == ProtocolFilter(usage.ProtocolMessages) || f == ProtocolFilter(usage.ProtocolResponses)
}

// Query selects daemon-owned calendar aggregation in a named timezone.
// Empty Period selects day. Model selects an exact Reported model; nil selects all.
type Query struct {
	Period   string
	Since    string
	Until    string
	Timezone string
	// Protocol selects unified reporting (all, messages or responses). Until
	// the CLI cuts over, an omitted Protocol selects the v1 Surface report.
	Protocol ProtocolFilter
	Surface  string
	Model    *string
}

// Metric retains the known native sum and its coverage within stored Turns.
// Required metrics alone have a known zero in an empty section; optional sums
// remain nil until at least one Turn reports them, including a reported zero.
type Metric struct {
	Sum           *int64 `json:"sum,string"`
	ReportedTurns int64  `json:"reported_turns,string"`
}

// UnpricedCoverage partitions unpriceable stored Turns by the first applicable
// reason. Together with Cost.PricedTurns these counts always equal Total.Turns.
type UnpricedCoverage struct {
	UnknownModel      int64
	AmbiguousModel    int64
	MissingRate       int64
	MissingUsage      int64
	InconsistentUsage int64
}

// Cost is the exact priced-Turn subtotal and complete valuation coverage for one
// aggregate. Amount is nil only for a nonempty aggregate with no priceable
// Turns. Empty aggregates and priceable free Turns carry a non-nil exact zero.
type Cost struct {
	Amount      *pricing.Amount
	PricedTurns int64
	Unpriced    UnpricedCoverage
}

// PricingMatchStatus describes whether one Reported model selected a Pricing
// model identity.
type PricingMatchStatus string

const (
	PricingMatchMatched   PricingMatchStatus = "matched"
	PricingMatchUnknown   PricingMatchStatus = "unknown"
	PricingMatchAmbiguous PricingMatchStatus = "ambiguous"
)

// PricingMatchMethod identifies the strongest matching policy that selected a
// Pricing model.
type PricingMatchMethod string

const (
	PricingMatchByExact      PricingMatchMethod = "exact"
	PricingMatchByNormalized PricingMatchMethod = "normalized"
	PricingMatchByAlias      PricingMatchMethod = "alias"
	PricingMatchBySuffix     PricingMatchMethod = "suffix"
	PricingMatchByDated      PricingMatchMethod = "dated"
)

// PricingMatch is one Reported model's report-wide immutable resolution.
type PricingMatch struct {
	Status   PricingMatchStatus
	Provider string
	Model    string
	Method   PricingMatchMethod
}

type Total struct {
	Turns int64             `json:"turns,string"`
	Usage map[string]Metric `json:"usage"`
	Cost  Cost              `json:"-"`
}
type ModelTotal struct {
	Model        string       `json:"model"`
	PricingMatch PricingMatch `json:"-"`
	Total
}
type Row struct {
	BucketStart string `json:"bucket_start"`
	ModelTotal
}
type Section struct {
	Rows   []Row        `json:"rows"`
	Models []ModelTotal `json:"models"`
	Total  Total        `json:"total"`
}
type Bucket struct {
	StartDate    string     `json:"start_date"`
	UntilDate    string     `json:"until_date"`
	RangeStart   time.Time  `json:"range_start"`
	RangeEnd     time.Time  `json:"range_end"`
	RangePartial bool       `json:"range_partial"`
	InProgress   bool       `json:"in_progress"`
	Total        *Aggregate `json:"-"` // v2 subtotal, including empty periods
}

// PricingProvenance identifies the original-provider tariff benchmark captured
// once for a report. LastSuccess is a UTC copy of the successful content-fetch
// time, not a tariff effective date; the captured source status is not mutated.
type PricingProvenance struct {
	Dataset          string
	Currency         string
	Basis            string
	CacheWritePolicy string
	Version          string
	Source           string
	LastSuccess      *time.Time
}

// Report is an independent materialized snapshot. Generation time is the query
// clock, not a watermark or a promise that queued observations were persisted.
type Report struct {
	SchemaVersion int              `json:"schema_version"`
	GeneratedAt   time.Time        `json:"generated_at"`
	Timezone      string           `json:"timezone"`
	Period        string           `json:"period"`
	Since         string           `json:"since"`
	Until         string           `json:"until"`
	WindowStart   time.Time        `json:"window_start"`
	WindowEnd     time.Time        `json:"window_end"`
	Scope         string           `json:"scope"`
	Collection    string           `json:"collection"`
	Surface       string           `json:"surface,omitempty"`
	Protocol      ProtocolFilter   `json:"protocol,omitempty"`
	Rows          []ModelRow       `json:"-"`
	Models        []ModelAggregate `json:"-"`
	Total         Aggregate        `json:"-"`
	Model         *string          `json:"model"`
	Buckets       []Bucket         `json:"buckets"`
	// Pricing is always non-nil for Reporter.Query results. A nil value is
	// reserved for a client's validated all-absent response from an older daemon.
	Pricing   *PricingProvenance `json:"-"`
	Anthropic *Section           `json:"anthropic,omitempty"`
	OpenAI    *Section           `json:"openai,omitempty"`
}

// NativeMetric is one count of a Surface's frozen native projection. Every
// stored Turn reports a Required metric, so its sum is always known.
type NativeMetric struct {
	Name     string
	Required bool
}

// OpenAINativeMetrics describes the frozen native projection; subsets are never
// added to their containing counts. The returned list is independent of
// internal state.
func OpenAINativeMetrics() []NativeMetric { return NativeMetrics(usage.ProtocolResponses) }

// AnthropicNativeMetrics describes the frozen native projection. Input is the
// uncached remainder; TTL counts are cache-creation subsets and thinking is
// inside output. The returned list is independent of internal state.
func AnthropicNativeMetrics() []NativeMetric { return NativeMetrics(usage.ProtocolMessages) }

// NativeMetrics returns the Protocol's complete projection or nil if unknown.
func NativeMetrics(protocol usage.Protocol) []NativeMetric {
	switch protocol {
	case usage.ProtocolMessages:
		return nativeMetrics(usage.MessagesProjection())
	case usage.ProtocolResponses:
		return nativeMetrics(usage.ResponsesProjection())
	default:
		return nil
	}
}

// OpenAIMetrics names OpenAINativeMetrics in the same order.
func OpenAIMetrics() []string { return metricNames(OpenAINativeMetrics()) }

// AnthropicMetrics names AnthropicNativeMetrics in the same order.
func AnthropicMetrics() []string { return metricNames(AnthropicNativeMetrics()) }

func nativeMetrics[U usage.Usage](projection usage.Projection[U]) []NativeMetric {
	metrics := make([]NativeMetric, 0, projection.Len())
	for _, count := range projection.All() {
		metrics = append(metrics, NativeMetric{Name: count.Name(), Required: count.Required()})
	}
	return metrics
}

func metricNames(metrics []NativeMetric) []string {
	names := make([]string, 0, len(metrics))
	for _, metric := range metrics {
		names = append(names, metric.Name)
	}
	return names
}

// Reporter aggregates committed history with one pricing snapshot per query.
type Reporter struct {
	history       HistoryReader
	pricingSource pricing.Source
	now           func() time.Time
	limits        readLimits
}

func New(history HistoryReader, pricingSource pricing.Source) *Reporter {
	return &Reporter{history: history, pricingSource: pricingSource, now: time.Now, limits: productionReadLimits()}
}

func (r *Reporter) Query(ctx context.Context, q Query) (result Report, err error) {
	defer func() {
		if err != nil {
			result = Report{}
			err = publicError(ctx, err)
		}
	}()
	if err = ctx.Err(); err != nil {
		return Report{}, err
	}
	budget := readBudget{limits: r.limits, identities: map[string]string{}}
	valuation, status, charged, captureErr := pricing.Capture(ctx, r.pricingSource, budget.remainingIdentityBytes())
	if err = ctx.Err(); err != nil {
		return Report{}, err
	}
	now := r.now().UTC()
	if q.Period == "" {
		q.Period = "day"
	}
	if q.Period != "day" && q.Period != "week" && q.Period != "month" && q.Period != "year" {
		return Report{}, invalid("Select a day/week/month/year period.")
	}
	version := 2
	switch {
	case q.Protocol.Valid():
		if q.Surface != "" {
			return Report{}, invalid("Select a Protocol, not a Surface.")
		}
	case q.Protocol == "": // Temporary v1 compatibility for #342.
		version = 1
		if q.Surface == "" {
			q.Surface = "all"
		}
		if q.Surface != "all" && q.Surface != "openai" && q.Surface != "anthropic" {
			return Report{}, invalid("Select a supported Surface.")
		}
	default:
		return Report{}, invalid("Select all, messages or responses.")
	}
	if q.Model != nil && (*q.Model == "" || !utf8.ValidString(*q.Model)) {
		return Report{}, invalid("Supply a non-empty valid UTF-8 Reported model.")
	}
	// Direct callers do not have the HTTP adapter's raw-query cap. Bounding the
	// filter also ensures the lazy equality predicate cannot read a larger model.
	if q.Model != nil && len(*q.Model) > MaxModelBytes {
		return Report{}, tooLarge()
	}
	buckets, start, end, err := calendar(ctx, &q, now)
	if err != nil {
		return Report{}, err
	}
	if captureErr != nil {
		if errors.Is(captureErr, pricing.ErrProjectionLimit) {
			return Report{}, tooLarge()
		}
		return Report{}, captureErr
	}
	if err := budget.retainIdentityBytes(charged); err != nil {
		return Report{}, err
	}
	result = Report{SchemaVersion: version, Protocol: q.Protocol, GeneratedAt: now, Timezone: q.Timezone, Period: q.Period, Since: q.Since, Until: q.Until, Surface: q.Surface, Model: q.Model, WindowStart: start, WindowEnd: end, Scope: "configured_database", Collection: "best_effort", Buckets: buckets, Pricing: pricingProvenance(status)}
	if err := r.aggregate(ctx, &result, &budget, valuation); err != nil {
		return Report{}, err
	}
	return result, ctx.Err()
}

func reportPricingMatch(resolution modelmatch.Resolution) PricingMatch {
	match := PricingMatch{Status: PricingMatchStatus(resolution.Status)}
	if resolution.Status == modelmatch.StatusMatched {
		match.Provider = resolution.Identity.Provider
		match.Model = resolution.Identity.Model
		match.Method = PricingMatchMethod(resolution.Method)
	}
	return match
}

func pricingProvenance(status pricing.SnapshotStatus) *PricingProvenance {
	provenance := &PricingProvenance{
		Dataset:          "models.dev/api.json",
		Currency:         "USD",
		Basis:            "original_provider",
		CacheWritePolicy: "single_rate",
		Version:          status.Version,
		Source:           status.Source,
	}
	if status.LastSuccess != nil {
		lastSuccess := status.LastSuccess.UTC()
		provenance.LastSuccess = &lastSuccess
	}
	return provenance
}

func strictDate(value string) (time.Time, error) {
	date, err := time.Parse(time.DateOnly, value)
	if err != nil || date.Format(time.DateOnly) != value || value < "1970-01-01" || value > "9999-01-01" {
		return time.Time{}, invalid("Supply since/until dates as YYYY-MM-DD in 1970-01-01 through 9999-01-01.")
	}
	return date, nil
}

func emptyTotal(metrics []NativeMetric) Total {
	zeroAmount := pricing.Amount{}
	total := Total{Usage: map[string]Metric{}, Cost: Cost{Amount: &zeroAmount}}
	for _, metric := range metrics {
		total.Usage[metric.Name] = Metric{}
		if metric.Required {
			zero := int64(0)
			total.Usage[metric.Name] = Metric{Sum: &zero}
		}
	}
	return total
}
