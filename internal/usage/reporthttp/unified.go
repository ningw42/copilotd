package reporthttp

import (
	"bytes"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/report"
)

func (d *wireDecoder) unified(root object, r *report.Report, periods map[string]int64) {
	for _, legacy := range []string{"surface", "openai", "anthropic"} {
		if _, ok := root[legacy]; ok {
			d.invalid()
			return
		}
	}
	r.Total = d.subtotal(d.object(d.member(root, "total")), r.Protocol)
	if d.err != nil {
		return
	}
	// Verify that each row belongs to exactly one period and one Reported
	// model. Do not recalculate the daemon's token or dollar subtotals.
	models := map[string]int{}
	r.Models = []report.ModelAggregate{}
	distinctBytes := 0
	for i, raw := range d.array(root, "models") {
		if d.err != nil {
			return
		}
		model := d.modelAggregate(d.object(raw), r)
		distinctBytes += len(model.Model)
		if distinctBytes > report.MaxDistinctModelBytes || i > 0 && r.Models[i-1].Model >= model.Model {
			d.invalid()
			return
		}
		models[model.Model] = i
		r.Models = append(r.Models, model)
	}
	remaining := r.Total.Turns
	byModel := make([]int64, len(r.Models))
	r.Rows = []report.ModelRow{}
	for i, raw := range d.array(root, "rows") {
		if d.err != nil {
			return
		}
		o := d.object(raw)
		row := report.ModelRow{BucketStart: d.date(o, "bucket_start"), ModelAggregate: d.modelAggregate(o, r)}
		idx, ok := models[row.Model]
		if !ok || row.PricingMatch != r.Models[idx].PricingMatch || row.Turns > periods[row.BucketStart] || row.Turns > remaining {
			d.invalid()
			return
		}
		if i > 0 && !r.Rows[i-1].Less(row) {
			d.invalid()
			return
		}
		remaining -= row.Turns
		periods[row.BucketStart] -= row.Turns
		byModel[idx] += row.Turns
		r.Rows = append(r.Rows, row)
	}
	if remaining != 0 {
		d.invalid()
	}
	for i, m := range r.Models {
		if byModel[i] != m.Turns {
			d.invalid()
		}
	}
	for _, turns := range periods {
		if turns != 0 {
			d.invalid()
		}
	}
}

func (d *wireDecoder) modelAggregate(o object, r *report.Report) report.ModelAggregate {
	a := report.ModelAggregate{Model: d.text(o, "model"), PricingMatch: d.pricingMatch(o), Aggregate: d.aggregate(o, r.Protocol)}
	if a.Turns == 0 || r.Model != nil && *r.Model != a.Model {
		d.invalid()
	}
	if !validPricingMatch(a) {
		d.invalid()
	}
	return a
}

func (d *wireDecoder) subtotal(o object, filter report.ProtocolFilter) report.Aggregate {
	if _, ok := o["pricing_match"]; ok {
		d.invalid()
	}
	return d.aggregate(o, filter)
}

func (d *wireDecoder) aggregate(o object, filter report.ProtocolFilter) report.Aggregate {
	turns := d.count(o, "turns")
	u := d.object(d.member(o, "usage"))
	a := report.Aggregate{
		Turns: turns, Cost: d.cost(d.object(d.member(o, "cost")), turns),
		Usage: report.ComparableUsage{
			Input: d.metric(u, "input", turns, false), Output: d.metric(u, "output", turns, true),
			CacheRead: d.metric(u, "cache_read", turns, false), CacheWrite: d.metric(u, "cache_write", turns, false),
			UncachedInput: d.metric(u, "uncached_input", turns, false),
		},
		ByProtocol: map[usage.Protocol]*report.NativeTotal{}, Transports: []report.TransportTotal{},
	}
	if d.err != nil {
		return a
	}
	if turns > report.MaxRows {
		d.invalid()
		return a
	}
	remaining := turns
	mix := map[usage.Protocol]int64{}
	for name, raw := range d.object(d.member(o, "by_protocol")) {
		protocol := usage.Protocol(name)
		if filter != report.AllProtocols && filter != report.ProtocolFilter(protocol) {
			d.invalid()
			return a
		}
		metrics := report.NativeMetrics(protocol)
		if metrics == nil {
			d.invalid()
			return a
		}
		native := d.object(raw)
		n := &report.NativeTotal{Turns: d.count(native, "turns"), Usage: map[string]report.Count{}}
		if n.Turns == 0 || n.Turns > remaining {
			d.invalid()
			return a
		}
		remaining -= n.Turns
		mix[protocol] = n.Turns
		counts := d.object(d.member(native, "usage"))
		for _, m := range metrics {
			n.Usage[m.Name] = d.metric(counts, m.Name, n.Turns, m.Required)
		}
		a.ByProtocol[protocol] = n
	}
	if d.err != nil {
		return a
	}
	if remaining != 0 || !validCoverage(a, usage.LookupProtocol) {
		d.invalid()
		return a
	}
	for i, raw := range d.array(o, "transports") {
		pair := d.object(raw)
		p := report.TransportTotal{Protocol: usage.Protocol(d.text(pair, "protocol")), Transport: usage.Transport(d.text(pair, "transport")), Turns: d.count(pair, "turns")}
		if !p.Protocol.SupportsTransport(p.Transport) || p.Turns == 0 || p.Turns > mix[p.Protocol] {
			d.invalid()
			return a
		}
		if i > 0 && !a.Transports[i-1].Less(p) {
			d.invalid()
			return a
		}
		mix[p.Protocol] -= p.Turns
		a.Transports = append(a.Transports, p)
	}
	for _, n := range mix {
		if n != 0 {
			d.invalid()
		}
	}
	return a
}

func (d *wireDecoder) metric(o object, name string, turns int64, required bool) report.Count {
	metric := d.object(d.member(o, name))
	c := report.Count{CoveredTurns: d.count(metric, "covered_turns")}
	if !bytes.Equal(d.member(metric, "sum"), []byte("null")) {
		c.Sum = new(d.count(metric, "sum"))
	}
	if c.CoveredTurns > turns || required && c.CoveredTurns != turns || turns == 0 && (c.Sum == nil || *c.Sum != 0) || turns > 0 && (c.Sum == nil) != (c.CoveredTurns == 0) {
		d.invalid()
	}
	return c
}
