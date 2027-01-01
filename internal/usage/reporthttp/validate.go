package reporthttp

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"math"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/ningw42/copilotd/internal/usage/pricing"
	"github.com/ningw42/copilotd/internal/usage/report"
)

var errProtocol = errors.New("invalid Usage report protocol")

// Validate only the wire contract, never aggregate totals or reconstruct the
// daemon's calendar. Each known member is looked up case-sensitively; additive
// fields cannot override it through encoding/json's case-insensitive structs.
func decodeReport(ctx context.Context, body []byte, q report.Query, version int) (report.Report, error) {
	if err := unambiguousJSON(ctx, body); err != nil {
		return report.Report{}, err
	}
	d := wireDecoder{ctx: ctx}
	root := d.object(body)
	r := report.Report{SchemaVersion: d.integer(root, "schema_version"), GeneratedAt: d.instant(root, "generated_at"), Timezone: d.text(root, "timezone"), Period: d.text(root, "period"), Since: d.date(root, "since"), Until: d.date(root, "until"), WindowStart: d.instant(root, "window_start"), WindowEnd: d.instant(root, "window_end"), Scope: d.text(root, "scope"), Collection: d.text(root, "collection"), Buckets: []report.Bucket{}}
	_, pricingPresent := root["pricing"]
	if pricingPresent {
		r.Pricing = d.pricing(d.object(root["pricing"]))
	}
	model := d.member(root, "model")
	if !bytes.Equal(model, []byte("null")) {
		value := d.text(root, "model")
		r.Model = &value
		if value == "" || len(value) > report.MaxModelBytes {
			d.invalid()
		}
	}
	if r.SchemaVersion != version || r.Scope != "configured_database" || r.Collection != "best_effort" || r.Timezone == "" || r.Since < "1970-01-01" || r.Until > "9999-01-01" || r.Since >= r.Until || !r.WindowStart.Before(r.WindowEnd) {
		d.invalid()
	}
	if version == 2 {
		r.Protocol = report.ProtocolFilter(d.text(root, "protocol"))
		if !pricingPresent || r.Protocol != q.Protocol || !r.Protocol.Valid() {
			d.invalid()
		}
		if q.Period == "" {
			q.Period = "day"
		}
	} else {
		r.Surface = d.text(root, "surface")
		if r.Surface != "all" && r.Surface != "anthropic" && r.Surface != "openai" {
			d.invalid()
		}
		if q.Surface == "" {
			q.Surface = "all"
		}
	}
	for _, pair := range [][2]string{{q.Timezone, r.Timezone}, {q.Period, r.Period}, {q.Since, r.Since}, {q.Until, r.Until}, {q.Surface, r.Surface}} {
		if pair[0] != "" && pair[0] != pair[1] {
			d.invalid()
		}
	}
	if q.Model == nil && r.Model != nil || q.Model != nil && (r.Model == nil || *q.Model != *r.Model) {
		d.invalid()
	}
	switch r.Period {
	case "day", "week", "month", "year":
	default:
		d.invalid()
	}
	periods := map[string]int64{}
	for _, raw := range d.array(root, "buckets") {
		if d.err != nil {
			return report.Report{}, d.err
		}
		if len(r.Buckets) >= report.MaxBuckets {
			return report.Report{}, errProtocol
		}
		b := d.object(raw)
		bucket := report.Bucket{StartDate: d.date(b, "start_date"), UntilDate: d.date(b, "until_date"), RangeStart: d.instant(b, "range_start"), RangeEnd: d.instant(b, "range_end"), RangePartial: d.boolean(b, "range_partial"), InProgress: d.boolean(b, "in_progress")}
		if _, duplicate := periods[bucket.StartDate]; duplicate || bucket.StartDate >= bucket.UntilDate || !bucket.RangeStart.Before(bucket.RangeEnd) || bucket.RangeStart.Before(r.WindowStart) || bucket.RangeEnd.After(r.WindowEnd) {
			d.invalid()
		}
		if len(r.Buckets) > 0 {
			previous := r.Buckets[len(r.Buckets)-1]
			if !previous.RangeEnd.Equal(bucket.RangeStart) {
				d.invalid()
			}
		}
		periods[bucket.StartDate] = 0
		if version == 2 {
			total := d.subtotal(d.object(d.member(b, "total")), r.Protocol)
			bucket.Total = &total
			periods[bucket.StartDate] = total.Turns
		}
		r.Buckets = append(r.Buckets, bucket)
	}
	if len(r.Buckets) == 0 {
		d.invalid()
	} else if !r.Buckets[0].RangeStart.Equal(r.WindowStart) || !r.Buckets[len(r.Buckets)-1].RangeEnd.Equal(r.WindowEnd) {
		d.invalid()
	}
	if version == 2 {
		d.unified(root, &r, periods)
		if d.err != nil {
			return report.Report{}, d.err
		}
		return r, ctx.Err()
	}
	for _, native := range []struct {
		name    string
		metrics []report.NativeMetric
		dest    **report.Section
	}{{"anthropic", report.AnthropicNativeMetrics(), &r.Anthropic}, {"openai", report.OpenAINativeMetrics(), &r.OpenAI}} {
		if r.Surface != "all" && r.Surface != native.name {
			if _, present := root[native.name]; present {
				d.invalid()
			}
			continue
		}
		section := d.object(d.member(root, native.name))
		s := report.Section{Rows: []report.Row{}, Models: []report.ModelTotal{}, Total: d.total(d.object(d.member(section, "total")), true, native.metrics, pricingPresent)}
		for _, raw := range d.array(section, "rows") {
			o := d.object(raw)
			row := report.Row{BucketStart: d.date(o, "bucket_start"), ModelTotal: report.ModelTotal{Model: d.text(o, "model"), Total: d.total(o, false, native.metrics, pricingPresent)}}
			row.PricingMatch = d.pricingMatch(o, pricingPresent)
			if _, ok := periods[row.BucketStart]; !ok || r.Model != nil && row.Model != *r.Model {
				d.invalid()
			}
			if len(s.Rows) > 0 {
				previous := s.Rows[len(s.Rows)-1]
				if previous.BucketStart > row.BucketStart || previous.BucketStart == row.BucketStart && previous.Model >= row.Model {
					d.invalid()
				}
			}
			s.Rows = append(s.Rows, row)
		}
		for _, raw := range d.array(section, "models") {
			o := d.object(raw)
			model := report.ModelTotal{Model: d.text(o, "model"), Total: d.total(o, false, native.metrics, pricingPresent)}
			model.PricingMatch = d.pricingMatch(o, pricingPresent)
			if r.Model != nil && model.Model != *r.Model {
				d.invalid()
			}
			if len(s.Models) > 0 && s.Models[len(s.Models)-1].Model >= model.Model {
				d.invalid()
			}
			s.Models = append(s.Models, model)
		}
		if s.Total.Turns == 0 && (len(s.Rows) != 0 || len(s.Models) != 0) || s.Total.Turns > 0 && (len(s.Rows) == 0 || len(s.Models) == 0) {
			d.invalid()
		}
		*native.dest = &s
	}
	if d.err != nil {
		return report.Report{}, d.err
	}
	return r, ctx.Err()
}

type object map[string]json.RawMessage
type wireDecoder struct {
	ctx context.Context
	err error
}

// A missing member after cancellation must not turn a canceled request into
// a malformed report. Keep the original failure through nested validation.
func (d *wireDecoder) invalid() {
	if d.err == nil {
		d.err = errProtocol
	}
}

func (d *wireDecoder) object(raw json.RawMessage) object {
	var o object
	if err := d.ctx.Err(); err != nil {
		d.err = err
		return o
	}
	if err := json.Unmarshal(raw, &o); err != nil || o == nil {
		d.invalid()
	}
	return o
}
func (d *wireDecoder) member(o object, key string) json.RawMessage {
	raw, ok := o[key]
	if !ok {
		d.invalid()
	}
	return raw
}
func (d *wireDecoder) text(o object, key string) string {
	raw := d.member(o, key)
	var value string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &value) != nil {
		d.invalid()
	}
	return value
}
func (d *wireDecoder) integer(o object, key string) int {
	raw := d.member(o, key)
	var value int
	if bytes.Equal(raw, []byte("null")) || json.Unmarshal(raw, &value) != nil {
		d.invalid()
	}
	return value
}
func (d *wireDecoder) boolean(o object, key string) bool {
	raw := d.member(o, key)
	var value bool
	if !bytes.Equal(raw, []byte("true")) && !bytes.Equal(raw, []byte("false")) {
		d.invalid()
	}
	_ = json.Unmarshal(raw, &value)
	return value
}
func (d *wireDecoder) count(o object, key string) int64 {
	value := d.text(o, key)
	if value == "" || len(value) > 1 && value[0] == '0' {
		d.invalid()
		return 0
	}
	for _, c := range value {
		if c < '0' || c > '9' {
			d.invalid()
			return 0
		}
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		d.invalid()
	}
	return n
}
func (d *wireDecoder) instant(o object, key string) time.Time {
	value := d.text(o, key)
	t, err := time.Parse(time.RFC3339Nano, value)
	_, offset := t.Zone()
	if err != nil || offset != 0 || len(value) < len("2006-01-02T15:04:05Z") || value[len("2006-01-02T15")] != ':' || value[len("2006-01-02T15:04:05")] == ',' {
		d.invalid()
	}
	return t
}
func (d *wireDecoder) date(o object, key string) string {
	value := d.text(o, key)
	t, err := time.Parse(time.DateOnly, value)
	if err != nil || t.Format(time.DateOnly) != value {
		d.invalid()
	}
	return value
}
func (d *wireDecoder) array(o object, key string) []json.RawMessage {
	raw := d.member(o, key)
	var values []json.RawMessage
	if json.Unmarshal(raw, &values) != nil || values == nil {
		d.invalid()
	}
	return values
}
func (d *wireDecoder) total(o object, section bool, metrics []report.NativeMetric, pricingPresent bool) report.Total {
	total := report.Total{Turns: d.count(o, "turns"), Usage: map[string]report.Metric{}}
	if section {
		if _, present := o["pricing_match"]; present {
			d.invalid()
		}
	} else if total.Turns == 0 {
		d.invalid()
	}
	usage := d.object(d.member(o, "usage"))
	for _, declared := range metrics {
		m := d.object(d.member(usage, declared.Name))
		metric := report.Metric{ReportedTurns: d.count(m, "reported_turns")}
		sum := d.member(m, "sum")
		if !bytes.Equal(sum, []byte("null")) {
			n := d.count(m, "sum")
			metric.Sum = &n
		}
		if metric.ReportedTurns > total.Turns {
			d.invalid()
		}
		if declared.Required {
			if metric.Sum == nil || metric.ReportedTurns != total.Turns || total.Turns == 0 && *metric.Sum != 0 {
				d.invalid()
			}
		} else if (metric.Sum == nil) != (metric.ReportedTurns == 0) {
			d.invalid()
		}
		total.Usage[declared.Name] = metric
	}
	if pricingPresent {
		total.Cost = d.cost(d.object(d.member(o, "cost")), total.Turns)
	} else if _, present := o["cost"]; present {
		d.invalid()
	}
	return total
}

func (d *wireDecoder) pricing(o object) *report.PricingProvenance {
	value := &report.PricingProvenance{
		Dataset: d.text(o, "dataset"), Currency: d.text(o, "currency"), Basis: d.text(o, "basis"),
		CacheWritePolicy: d.text(o, "cache_write_policy"), Version: d.text(o, "version"), Source: d.text(o, "source"),
	}
	lastSuccess := d.member(o, "last_success")
	if !bytes.Equal(lastSuccess, []byte("null")) {
		instant := d.instant(o, "last_success")
		value.LastSuccess = &instant
	}
	if value.Dataset != "models.dev/api.json" || value.Currency != "USD" || value.Basis != "original_provider" || value.CacheWritePolicy != "single_rate" || !validContentVersion(value.Version) || value.Source != "fallback" && value.Source != "fetched" {
		d.invalid()
	}
	return value
}

func validContentVersion(value string) bool {
	if len(value) != len("sha256:")+64 || value[:len("sha256:")] != "sha256:" {
		return false
	}
	for _, digit := range value[len("sha256:"):] {
		if !('0' <= digit && digit <= '9') && !('a' <= digit && digit <= 'f') {
			return false
		}
	}
	return true
}

func (d *wireDecoder) cost(o object, turns int64) report.Cost {
	cost := report.Cost{PricedTurns: d.count(o, "priced_turns")}
	rawAmount := d.member(o, "amount")
	if !bytes.Equal(rawAmount, []byte("null")) {
		amountText := d.text(o, "amount")
		amount, err := pricing.ParseAmount(amountText)
		if err != nil {
			d.invalid()
		} else {
			cost.Amount = &amount
		}
	}
	unpriced := d.object(d.member(o, "unpriced"))
	cost.Unpriced = report.UnpricedCoverage{
		UnknownModel: d.count(unpriced, "unknown_model"), AmbiguousModel: d.count(unpriced, "ambiguous_model"),
		MissingRate: d.count(unpriced, "missing_rate"), MissingUsage: d.count(unpriced, "missing_usage"),
		InconsistentUsage: d.count(unpriced, "inconsistent_usage"),
	}
	total := cost.PricedTurns
	for _, count := range []int64{cost.Unpriced.UnknownModel, cost.Unpriced.AmbiguousModel, cost.Unpriced.MissingRate, cost.Unpriced.MissingUsage, cost.Unpriced.InconsistentUsage} {
		if count > math.MaxInt64-total {
			d.invalid()
			break
		}
		total += count
	}
	if total != turns || turns == 0 && (cost.Amount == nil || cost.Amount.String() != "0") || turns > 0 && cost.PricedTurns == 0 && cost.Amount != nil || cost.PricedTurns > 0 && cost.Amount == nil {
		d.invalid()
	}
	return cost
}

func (d *wireDecoder) pricingMatch(o object, pricingPresent bool) report.PricingMatch {
	if !pricingPresent {
		if _, present := o["pricing_match"]; present {
			d.invalid()
		}
		return report.PricingMatch{}
	}
	matchObject := d.object(d.member(o, "pricing_match"))
	match := report.PricingMatch{Status: report.PricingMatchStatus(d.text(matchObject, "status"))}
	switch match.Status {
	case report.PricingMatchMatched:
		match.Provider = d.text(matchObject, "provider")
		match.Model = d.text(matchObject, "model")
		match.Method = report.PricingMatchMethod(d.text(matchObject, "method"))
		if !validPricingIdentity(match.Provider) || !validPricingIdentity(match.Model) {
			d.invalid()
		}
		switch match.Method {
		case report.PricingMatchByExact, report.PricingMatchByNormalized, report.PricingMatchByAlias, report.PricingMatchBySuffix, report.PricingMatchByDated:
		default:
			d.invalid()
		}
	case report.PricingMatchUnknown, report.PricingMatchAmbiguous:
		for _, key := range []string{"provider", "model", "method"} {
			if _, present := matchObject[key]; present {
				d.invalid()
			}
		}
	default:
		d.invalid()
	}
	return match
}

func validPricingIdentity(value string) bool {
	return value != "" && len(value) <= 1024 && utf8.ValidString(value)
}

// jsontext validates strict Unicode and unique decoded member names by default.
func unambiguousJSON(ctx context.Context, body []byte) error {
	decoder := jsontext.NewDecoder(bytes.NewReader(body))
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := decoder.ReadToken(); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errProtocol
		}
		if decoder.StackDepth() == 0 {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := decoder.ReadToken(); err != io.EOF {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errProtocol
	}
	return ctx.Err()
}
