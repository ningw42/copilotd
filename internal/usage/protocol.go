package usage

import (
	"iter"
	"slices"
)

// CountRole identifies the native operands of comparable accounting. Detail
// counts are reported verbatim but are not separate chargeable quantities.
type CountRole uint8

const (
	RoleInput CountRole = iota + 1
	RoleOutput
	RoleCacheRead
	RoleCacheWrite
	RoleDetail
)

// CountSpec is a copy of one native count's declaration, without typed accessors.
type CountSpec struct {
	Name, Path string
	Required   bool
	Role       CountRole
}

type ComparableMetrics struct {
	Input, Output, CacheRead, CacheWrite string
}

// ProtocolSpec is an immutable handle to a registered Protocol. The zero value
// is invalid. Look up a spec before using it to interpret native counts.
type ProtocolSpec struct{ def *protocolDef }

type protocolDef struct {
	id          Protocol
	basis       InputBasis
	transports  []Transport
	serviceTier bool
	metrics     ComparableMetrics
	counts      []CountSpec
	accepts     func(Usage) bool
	decode      func([]*int64) (Usage, error)
	value       func(Usage, int) (int64, bool)
}

const (
	noServiceTier      = false
	reportsServiceTier = true
)

var protocols = registry(
	declare(MessagesProjection(), noServiceTier, TransportBuffered, TransportSSE),
	declare(ResponsesProjection(), reportsServiceTier, TransportBuffered, TransportSSE, TransportWebSocket),
)

func registry(specs ...ProtocolSpec) []ProtocolSpec {
	seen := make(map[Protocol]bool)
	for _, s := range specs {
		p := s.Protocol()
		if p == "" || p == "all" || seen[p] {
			panic("invalid or duplicate Protocol: " + p)
		}
		seen[p] = true
	}
	return specs
}

// Erase the native type only here. The typed wire projection and the generic
// storage/report interface share the same count order and field bindings.
func declare[U Usage](p Projection[U], tier bool, transports ...Transport) ProtocolSpec {
	var native U
	d := &protocolDef{
		id: native.Protocol(), basis: native.Account().InputBasis, serviceTier: tier, transports: transports,
		accepts: func(u Usage) bool { _, ok := u.(U); return ok },
		decode: func(values []*int64) (Usage, error) {
			u, err := p.Usage(values)
			if err != nil {
				return nil, err
			}
			return u, nil
		},
		value: func(u Usage, i int) (int64, bool) { return p.counts[i].Value(u.(U)) },
	}
	if d.basis != InputInclusive && d.basis != InputExclusive || len(transports) == 0 {
		panic("incomplete Protocol: " + d.id)
	}
	for i, t := range transports {
		if t != TransportBuffered && t != TransportSSE && t != TransportWebSocket || slices.Contains(transports[:i], t) {
			panic("invalid or duplicate Transport: " + t)
		}
	}
	names, paths := map[string]bool{}, map[string]bool{}
	roles := map[CountRole]string{}
	for _, count := range p.All() {
		c := count.spec
		if c.Name == "" || names[c.Name] || c.Path == "" || paths[c.Path] {
			panic("invalid or duplicate native count: " + c.Name)
		}
		if c.Role < RoleInput || c.Role > RoleDetail || c.Role != RoleDetail && roles[c.Role] != "" || c.Required != (c.Role == RoleInput || c.Role == RoleOutput) {
			panic("invalid native count role: " + c.Name)
		}
		names[c.Name], paths[c.Path], roles[c.Role] = true, true, c.Name
		d.counts = append(d.counts, c)
	}
	if roles[RoleInput] == "" || roles[RoleOutput] == "" {
		panic("missing input or output: " + d.id)
	}
	d.metrics = ComparableMetrics{roles[RoleInput], roles[RoleOutput], roles[RoleCacheRead], roles[RoleCacheWrite]}
	return ProtocolSpec{d}
}

// Protocols yields all metered Protocols in declaration order.
func Protocols() iter.Seq[ProtocolSpec] { return slices.Values(protocols) }

func LookupProtocol(p Protocol) (ProtocolSpec, bool) {
	for _, s := range protocols {
		if s.Protocol() == p {
			return s, true
		}
	}
	return ProtocolSpec{}, false
}

// SpecFor recognizes only registered native values, not pointers or wrappers.
func SpecFor(native Usage) (ProtocolSpec, bool) {
	for _, s := range protocols {
		if s.def.accepts(native) {
			return s, true
		}
	}
	return ProtocolSpec{}, false
}

func (s ProtocolSpec) Protocol() Protocol { return s.def.id }
func (s ProtocolSpec) SupportsTransport(t Transport) bool {
	return slices.Contains(s.def.transports, t)
}
func (s ProtocolSpec) SupportsServiceTier() bool            { return s.def.serviceTier }
func (s ProtocolSpec) InputBasis() InputBasis               { return s.def.basis }
func (s ProtocolSpec) ComparableMetrics() ComparableMetrics { return s.def.metrics }
func (s ProtocolSpec) CountLen() int                        { return len(s.def.counts) }
func (s ProtocolSpec) Counts() iter.Seq2[int, CountSpec]    { return slices.All(s.def.counts) }

func (s ProtocolSpec) CountIndex(name string) (int, bool) {
	for i, c := range s.def.counts {
		if c.Name == name {
			return i, true
		}
	}
	return 0, false
}

// Decode owns a copy of each reported value, in Counts order.
func (s ProtocolSpec) Decode(values []*int64) (Usage, error) { return s.def.decode(values) }

// VisitReported skips absent optional counts, never reported zeroes.
func (s ProtocolSpec) VisitReported(native Usage) iter.Seq2[string, int64] {
	return func(yield func(string, int64) bool) {
		if !s.def.accepts(native) {
			return
		}
		for i, c := range s.def.counts {
			if n, ok := s.def.value(native, i); ok && !yield(c.Name, n) {
				return
			}
		}
	}
}

// ValidCounts checks storage validity, not cross-count accounting consistency.
func (s ProtocolSpec) ValidCounts(native Usage) bool {
	if !s.def.accepts(native) {
		return false
	}
	for _, n := range s.VisitReported(native) {
		if n < 0 {
			return false
		}
	}
	return true
}
