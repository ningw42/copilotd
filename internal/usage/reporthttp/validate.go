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
func decodeReport(ctx context.Context, body []byte, q report.Query) (report.Report, error) {
	if err := unambiguousJSON(ctx, body); err != nil {
		return report.Report{}, err
	}
	d := wireDecoder{ctx: ctx}
	root := d.object(body)
	r := report.Report{SchemaVersion: d.integer(root, "schema_version"), GeneratedAt: d.instant(root, "generated_at"), Timezone: d.text(root, "timezone"), Period: d.text(root, "period"), Since: d.date(root, "since"), Until: d.date(root, "until"), WindowStart: d.instant(root, "window_start"), WindowEnd: d.instant(root, "window_end"), Scope: d.text(root, "scope"), Collection: d.text(root, "collection"), Buckets: []report.Bucket{}}
	r.Pricing = d.pricing(d.object(d.member(root, "pricing")))
	model := d.member(root, "model")
	if !bytes.Equal(model, []byte("null")) {
		value := d.text(root, "model")
		r.Model = &value
		if value == "" || len(value) > report.MaxModelBytes {
			d.invalid()
		}
	}
	if r.SchemaVersion != 2 || r.Scope != "configured_database" || r.Collection != "best_effort" || r.Timezone == "" || r.Since < "1970-01-01" || r.Until > "9999-01-01" || r.Since >= r.Until || !r.WindowStart.Before(r.WindowEnd) {
		d.invalid()
	}
	r.Protocol = report.ProtocolFilter(d.text(root, "protocol"))
	if r.Protocol != q.Protocol || !r.Protocol.Valid() {
		d.invalid()
	}
	if q.Period == "" {
		q.Period = "day"
	}
	for _, pair := range [][2]string{{q.Timezone, r.Timezone}, {q.Period, r.Period}, {q.Since, r.Since}, {q.Until, r.Until}} {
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
		if bucket.StartDate >= bucket.UntilDate || !bucket.RangeStart.Before(bucket.RangeEnd) || bucket.RangeStart.Before(r.WindowStart) || bucket.RangeEnd.After(r.WindowEnd) {
			d.invalid()
		}
		if len(r.Buckets) > 0 {
			previous := r.Buckets[len(r.Buckets)-1]
			if previous.StartDate >= bucket.StartDate || !previous.RangeEnd.Equal(bucket.RangeStart) {
				d.invalid()
			}
		}
		bucket.Total = d.subtotal(d.object(d.member(b, "total")), r.Protocol)
		periods[bucket.StartDate] = bucket.Total.Turns
		r.Buckets = append(r.Buckets, bucket)
	}
	if len(r.Buckets) == 0 {
		d.invalid()
	} else if !r.Buckets[0].RangeStart.Equal(r.WindowStart) || !r.Buckets[len(r.Buckets)-1].RangeEnd.Equal(r.WindowEnd) {
		d.invalid()
	}
	d.unified(root, &r, periods)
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
func (d *wireDecoder) pricing(o object) report.PricingProvenance {
	value := report.PricingProvenance{
		Dataset: d.text(o, "dataset"), Currency: d.text(o, "currency"), Basis: d.text(o, "basis"),
		CacheWritePolicy: d.text(o, "cache_write_policy"), Version: d.text(o, "version"), Source: d.text(o, "source"),
	}
	lastSuccess := d.member(o, "last_success")
	if !bytes.Equal(lastSuccess, []byte("null")) {
		instant := d.instant(o, "last_success")
		value.LastSuccess = &instant
	}
	if !validPricingMetadata(value) {
		d.invalid()
	}
	return value
}

func validPricingMetadata(p report.PricingProvenance) bool {
	return p.Dataset == "models.dev/api.json" && p.Currency == "USD" &&
		p.Basis == "original_provider" && p.CacheWritePolicy == "single_rate" &&
		validContentVersion(p.Version) && (p.Source == "fallback" || p.Source == "fetched")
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

func (d *wireDecoder) pricingMatch(o object) report.PricingMatch {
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
