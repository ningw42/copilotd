package usage_test

import (
	"testing"

	"github.com/ningw42/copilotd/internal/usage"
)

func TestProtocolSpecs(t *testing.T) {
	want := map[usage.Protocol]struct {
		basis           usage.InputBasis
		metrics         usage.ComparableMetrics
		tier, websocket bool
	}{
		"messages":  {usage.InputExclusive, usage.ComparableMetrics{Input: "input_tokens", Output: "output_tokens", CacheRead: "cache_read_input_tokens", CacheWrite: "cache_creation_input_tokens"}, false, false},
		"responses": {usage.InputInclusive, usage.ComparableMetrics{Input: "input_tokens", Output: "output_tokens", CacheRead: "cached_tokens", CacheWrite: "cache_write_tokens"}, true, true},
	}
	for spec := range usage.Protocols() {
		p := spec.Protocol()
		w, ok := want[p]
		if !ok {
			t.Fatalf("unexpected or duplicate Protocol %q", p)
		}
		delete(want, p)
		if got, ok := usage.LookupProtocol(p); !ok || got != spec || !p.Valid() || spec.InputBasis() != w.basis || spec.ComparableMetrics() != w.metrics {
			t.Errorf("%s: unexpected descriptor: %v %+v", p, spec.InputBasis(), spec.ComparableMetrics())
		}
		if p.SupportsServiceTier() != w.tier || !p.SupportsTransport("sse") || !p.SupportsTransport("buffered") || p.SupportsTransport("websocket") != w.websocket || p.SupportsTransport("unknown") {
			t.Errorf("%s: wrong capabilities", p)
		}
		t.Run(string(p), func(t *testing.T) { checkCounts(t, spec) })
	}
	if len(want) != 0 {
		t.Errorf("missing Protocols: %v", want)
	}
	if spec, ok := usage.LookupProtocol("all"); ok || spec != (usage.ProtocolSpec{}) || usage.Protocol("all").SupportsTransport("sse") || usage.Protocol("").Valid() {
		t.Error("recognized invalid Protocol")
	}
	if _, ok := usage.SpecFor(nil); ok {
		t.Error("recognized nil Usage")
	}
}

func checkCounts(t *testing.T, spec usage.ProtocolSpec) {
	values := make([]*int64, spec.CountLen())
	names := make([]string, len(values))
	for i, c := range spec.Counts() {
		if index, ok := spec.CountIndex(c.Name); !ok || index != i || c.Path == "" || c.Required != (c.Role == usage.RoleInput || c.Role == usage.RoleOutput) {
			t.Fatalf("bad binding at %d: %+v", i, c)
		}
		values[i], names[i] = pointer(int64(i)), c.Name
	}
	native, err := spec.Decode(values)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := usage.SpecFor(native); !ok || got != spec || !spec.ValidCounts(native) || spec.ValidCounts(nil) {
		t.Fatalf("descriptor did not recognize its own counts: %+v", native)
	}
	if _, err := spec.Decode(values[1:]); err == nil {
		t.Fatal("accepted short vector")
	}
	for i, c := range spec.Counts() {
		*values[i] = -1
		if _, err := spec.Decode(values); err == nil {
			t.Errorf("accepted negative %s", c.Name)
		}
		values[i] = nil
		if _, err := spec.Decode(values); (err != nil) != c.Required {
			t.Errorf("missing %s: %v", c.Name, err)
		}
		values[i] = pointer(0)
	}
	// Reusing the vector must not change any visited value, including zero.
	allocs := testing.AllocsPerRun(100, func() {
		i := 0
		for name, value := range spec.VisitReported(native) {
			if name != names[i] || value != int64(i) {
				t.Fatalf("count %d: %s = %d", i, name, value)
			}
			i++
		}
		if i != len(names) {
			t.Fatalf("visited %d of %d counts", i, len(names))
		}
	})
	if allocs != 0 {
		t.Errorf("VisitReported allocated %v times", allocs)
	}
}
