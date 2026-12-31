package shim_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/shim"
	"github.com/ningw42/copilotd/internal/shimregistry"
	"github.com/ningw42/copilotd/internal/usage"
)

// enableOnly enables exactly the named canonical registrations, as the
// composition root does from configuration.
func enableOnly(t *testing.T, registry shim.Registry, names ...string) shim.Registry {
	t.Helper()
	for i := range registry {
		registry[i].Enabled = slices.Contains(names, registry[i].Name)
	}
	for _, name := range names {
		if !slices.ContainsFunc(registry, func(r shim.Registration) bool { return r.Name == name }) {
			t.Fatalf("shimregistry.Canonical has no %s registration", name)
		}
	}
	return registry
}

// overrideHTTPBody runs one inbound HTTP request body through the enabled
// Model override on ep and returns the upstream-bound body.
func overrideHTTPBody(t *testing.T, rules map[string]string, ep endpoint.HTTPForward, body string) string {
	t.Helper()
	chain := enableOnly(t, shimregistry.Canonical(nil, rules), "model-override").BindHTTP(ep).NewChain(t.Context())
	_, got, err := chain.RunRequest(context.Background(), "", http.Header{}, []byte(body))
	if err != nil {
		t.Fatalf("RunRequest() error = %v, want the Model override to never reject", err)
	}
	return string(got)
}

var modelOverrideHTTPEndpoints = []endpoint.HTTPForward{
	endpoint.AnthropicMessages(), endpoint.AnthropicCountTokens(), endpoint.OpenAIResponsesHTTP(),
	endpoint.OpenAIChatCompletions(), endpoint.GoogleInteractions(),
}

// assertOverride checks the shared matching and passthrough contract on every HTTP Endpoint.
func assertOverride(t *testing.T, rules map[string]string, body, want string) {
	t.Helper()
	for _, ep := range modelOverrideHTTPEndpoints {
		if got := overrideHTTPBody(t, rules, ep, body); got != want {
			t.Errorf("%s: upstream body for %q =\n  %q\nwant\n  %q", ep.Upstream(), body, got, want)
		}
	}
}

func TestModelOverrideUsesOneExactCaseSensitiveLookup(t *testing.T) {
	rules := map[string]string{
		"A": "B", "B": "C", // chained rules apply once: A reaches B, never C
		"X": "Y", "Y": "X", // reciprocal rules cannot loop
		"S": "S", // self-mapping is a no-op
		"é": "precomposed-target",
	}
	for _, tc := range []struct{ name, body, want string }{
		{name: "A=B,B=C sends A to B only", body: `{"model":"A"}`, want: `{"model":"B"}`},
		{name: "A=B,B=C sends B to C", body: `{"model":"B"}`, want: `{"model":"C"}`},
		{name: "reciprocal forward", body: `{"model":"X"}`, want: `{"model":"Y"}`},
		{name: "reciprocal reverse", body: `{"model":"Y"}`, want: `{"model":"X"}`},
		{name: "unmapped target ID", body: `{"model":"C"}`, want: `{"model":"C"}`},
		{name: "model prefix is not stripped", body: `{"model":"models/A"}`, want: `{"model":"models/A"}`},
		{name: "case-sensitive", body: `{"model":"a"}`, want: `{"model":"a"}`},
		{name: "leading space is not trimmed", body: `{"model":" A"}`, want: `{"model":" A"}`},
		{name: "trailing tab is not trimmed", body: `{"model":"A\t"}`, want: `{"model":"A\t"}`},
		{name: "Unicode is not normalized", body: `{"model":"e\u0301"}`, want: `{"model":"e\u0301"}`},
		{name: "self-mapping", body: `{"model":"S"}`, want: `{"model":"S"}`},
		{name: "escaped self-mapping stays escaped", body: `{"model":"\u0053"}`, want: `{"model":"\u0053"}`},
		{name: "empty model", body: `{"model":""}`, want: `{"model":""}`},
	} {
		t.Run(tc.name, func(t *testing.T) { assertOverride(t, rules, tc.body, tc.want) })
	}
}

// nestedArrays wraps 0 in depth JSON arrays.
func nestedArrays(depth int) string {
	return strings.Repeat("[", depth) + "0" + strings.Repeat("]", depth)
}

func TestModelOverrideReplacesOnlyTheTopLevelModelValueBytes(t *testing.T) {
	rules := map[string]string{"gpt-5.6-sol": "gpt-5.6-sol-fast", "quoted": `quo"te\back/雪<&>`}
	for _, tc := range []struct{ name, body, want string }{
		{
			name: "deep nesting within the JSON decoder's depth limit",
			body: `{"x":` + nestedArrays(5000) + `,"model":"gpt-5.6-sol"}`,
			want: `{"x":` + nestedArrays(5000) + `,"model":"gpt-5.6-sol-fast"}`,
		},
		{
			name: "escaped key",
			body: `{"mod\u0065l":"gpt-5.6-sol"}`,
			want: `{"mod\u0065l":"gpt-5.6-sol-fast"}`,
		},
		{
			name: "escaped source value",
			body: `{"model":"gpt-5.6-\u0073ol"}`,
			want: `{"model":"gpt-5.6-sol-fast"}`,
		},
		{
			name: "target is properly JSON-encoded",
			body: `{"model":"quoted"}`,
			want: `{"model":"quo\"te\\back/雪<&>"}`,
		},
		{
			name: "nested model fields and prompt occurrences of the source ID",
			body: `{"metadata":{"model":"gpt-5.6-sol"},"input":[{"role":"user","content":"use \"gpt-5.6-sol\" via model gpt-5.6-sol","model":"gpt-5.6-sol"}],"model":"gpt-5.6-sol","tools":[{"model":"gpt-5.6-sol"}]}`,
			want: `{"metadata":{"model":"gpt-5.6-sol"},"input":[{"role":"user","content":"use \"gpt-5.6-sol\" via model gpt-5.6-sol","model":"gpt-5.6-sol"}],"model":"gpt-5.6-sol-fast","tools":[{"model":"gpt-5.6-sol"}]}`,
		},
		{
			name: "unknown fields and whitespace",
			body: "\n\t{ \"x-unknown\" : {\"deep\":[1, 2,{\"a\":null}]} ,\r\n  \"model\"\t:\t\"gpt-5.6-sol\"\t,\n\"stream\" :true }  \n",
			want: "\n\t{ \"x-unknown\" : {\"deep\":[1, 2,{\"a\":null}]} ,\r\n  \"model\"\t:\t\"gpt-5.6-sol-fast\"\t,\n\"stream\" :true }  \n",
		},
		{
			name: "unrelated duplicate keys",
			body: `{"temperature":1,"model":"gpt-5.6-sol","temperature":0.5,"metadata":{"k":1,"k":2}}`,
			want: `{"temperature":1,"model":"gpt-5.6-sol-fast","temperature":0.5,"metadata":{"k":1,"k":2}}`,
		},
		{
			name: "large and unusual numeric literals",
			body: `{"seed":123456789012345678901234567890,"budget":1.0E+400,"tiny":-0.000000000000000000001,"scale":1.50,"model":"gpt-5.6-sol"}`,
			want: `{"seed":123456789012345678901234567890,"budget":1.0E+400,"tiny":-0.000000000000000000001,"scale":1.50,"model":"gpt-5.6-sol-fast"}`,
		},
		{
			name: "escaped and non-ASCII prompt text",
			body: `{"model":"gpt-5.6-sol","input":"\u00e9 \/ \ud83d\ude00 雪 \n"}`,
			want: `{"model":"gpt-5.6-sol-fast","input":"\u00e9 \/ \ud83d\ude00 雪 \n"}`,
		},
		{
			name: "lone surrogate escape in unrelated prompt text",
			body: `{"model":"gpt-5.6-sol","input":"truncated \ud83d"}`,
			want: `{"model":"gpt-5.6-sol-fast","input":"truncated \ud83d"}`,
		},
		{
			name: "HTTP ignores an unrelated type member",
			body: `{"type":"other","type":1,"model":"gpt-5.6-sol"}`,
			want: `{"type":"other","type":1,"model":"gpt-5.6-sol-fast"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) { assertOverride(t, rules, tc.body, tc.want) })
	}
}

func TestModelOverrideDeclinesUninterpretableRequestsByPassthrough(t *testing.T) {
	// The replacement-character spelling is mapped so lossy decoding would be
	// observable as a substitution.
	rules := map[string]string{"A": "B", "A\uFFFD": "B"}
	for _, tc := range []struct{ name, body string }{
		{name: "missing model", body: `{"input":"A"}`},
		{name: "model only nested", body: `{"input":{"model":"A"}}`},
		{name: "differently cased key", body: `{"Model":"A"}`},
		{name: "null model", body: `{"model":null}`},
		{name: "numeric model", body: `{"model":42}`},
		{name: "boolean model", body: `{"model":true}`},
		{name: "array model", body: `{"model":["A"]}`},
		{name: "object model", body: `{"model":{"id":"A"}}`},
		{name: "duplicate model", body: `{"model":"A","model":"A"}`},
		{name: "duplicate model via escaped key", body: `{"model":"A","mod\u0065l":"C"}`},
		{name: "duplicate model with wrong-typed twin", body: `{"model":null,"model":"A"}`},
		{name: "lone surrogate in model", body: `{"model":"A\ud800"}`},
		{name: "invalid UTF-8 in model", body: "{\"model\":\"A\xff\"}"},
		{name: "invalid UTF-8 elsewhere", body: "{\"model\":\"A\",\"input\":\"\xff\"}"},
		{name: "truncated", body: `{"model":"A"`},
		{name: "trailing comma", body: `{"model":"A",}`},
		{name: "single-quoted string", body: `{"model":'A'}`},
		{name: "unquoted key", body: `{model:"A"}`},
		{name: "empty body", body: ``},
		{name: "whitespace body", body: " \n"},
		{name: "array", body: `[{"model":"A"}]`},
		{name: "string", body: `"A"`},
		{name: "null", body: `null`},
		{name: "trailing text", body: `{"model":"A"} x`},
		{name: "trailing second object", body: `{"model":"A"}{"model":"A"}`},
		{name: "trailing close brace", body: `{"model":"A"}}`},
		// RFC 8259 section 9 lets a parser limit nesting depth; Go's JSON
		// decoders stop at 10,000 levels, so such a body is not interpretable.
		{name: "nesting beyond the JSON decoder's depth limit", body: `{"model":"A","x":` + nestedArrays(20000) + `}`},
	} {
		t.Run(tc.name, func(t *testing.T) { assertOverride(t, rules, tc.body, tc.body) })
	}
}

func overrideWSClient(t *testing.T, rules map[string]string, monitor *shim.Monitor) shim.MessageTransform {
	t.Helper()
	registry := enableOnly(t, shimregistry.Canonical(nil, rules), "model-override")
	chain := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(t.Context())
	transform := chain.WSClientAdapter(t.Context(), monitor)
	if transform == nil {
		t.Fatal("enabled Model override did not participate in client Messages")
	}
	return transform
}

func TestModelOverrideRewritesEachResponseCreateTextMessageIndependently(t *testing.T) {
	transform := overrideWSClient(t, map[string]string{"A": "B", "B": "C"}, nil)
	// One session's Messages in order: each is interpreted independently, so a
	// later Message without a model is never given one.
	for _, tc := range []struct {
		name       string
		kind       shim.MessageKind
		data, want string
	}{
		{name: "first response.create", kind: shim.MessageText, data: `{"type":"response.create","model":"A","input":"A"}`, want: `{"type":"response.create","model":"B","input":"A"}`},
		{name: "agent is unrelated", kind: shim.MessageText, data: `{"type":"response.create","agent":null,"model":"A"}`, want: `{"type":"response.create","agent":null,"model":"B"}`},
		{name: "later turn without model", kind: shim.MessageText, data: `{"type":"response.create","input":"next"}`, want: `{"type":"response.create","input":"next"}`},
		{name: "repeated turn uses one lookup", kind: shim.MessageText, data: `{"model":"B","type":"response.create"}`, want: `{"model":"C","type":"response.create"}`},
		{name: "escaped event type", kind: shim.MessageText, data: `{"type":"response\u002ecreate","model":"A"}`, want: `{"type":"response\u002ecreate","model":"B"}`},
		{name: "different event type", kind: shim.MessageText, data: `{"type":"response.cancel","model":"A"}`, want: `{"type":"response.cancel","model":"A"}`},
		{name: "event type is case-sensitive", kind: shim.MessageText, data: `{"type":"Response.Create","model":"A"}`, want: `{"type":"Response.Create","model":"A"}`},
		{name: "missing event type", kind: shim.MessageText, data: `{"model":"A"}`, want: `{"model":"A"}`},
		{name: "duplicate event type", kind: shim.MessageText, data: `{"type":"response.create","type":"response.create","model":"A"}`, want: `{"type":"response.create","type":"response.create","model":"A"}`},
		{name: "ambiguous escaped event type", kind: shim.MessageText, data: `{"type":"response.create","typ\u0065":"other","model":"A"}`, want: `{"type":"response.create","typ\u0065":"other","model":"A"}`},
		{name: "wrong-typed event type", kind: shim.MessageText, data: `{"type":1,"model":"A"}`, want: `{"type":1,"model":"A"}`},
		{name: "null event type", kind: shim.MessageText, data: `{"type":null,"model":"A"}`, want: `{"type":null,"model":"A"}`},
		{name: "lossy event type", kind: shim.MessageText, data: `{"type":"response.create\ud800","model":"A"}`, want: `{"type":"response.create\ud800","model":"A"}`},
		{name: "duplicate model", kind: shim.MessageText, data: `{"type":"response.create","model":"A","model":"A"}`, want: `{"type":"response.create","model":"A","model":"A"}`},
		{name: "malformed", kind: shim.MessageText, data: `{"type":"response.create","model":"A"`, want: `{"type":"response.create","model":"A"`},
		{name: "binary Message", kind: shim.MessageBinary, data: `{"type":"response.create","model":"A"}`, want: `{"type":"response.create","model":"A"}`},
		{name: "final response.create", kind: shim.MessageText, data: `{"type":"response.create","model":"A"}`, want: `{"type":"response.create","model":"B"}`},
	} {
		message := &shim.Message{Kind: tc.kind, Data: []byte(tc.data)}
		if emit := transform(context.Background(), message); !emit {
			t.Errorf("%s: emit = false, want every Message forwarded", tc.name)
		}
		if message.Kind != tc.kind || string(message.Data) != tc.want {
			t.Errorf("%s: Message = (%v, %q), want (%v, %q)", tc.name, message.Kind, message.Data, tc.kind, tc.want)
		}
	}
}

func TestModelOverrideRegistrationIsDisabledAndScopedToInferenceRequests(t *testing.T) {
	registry := shimregistry.Canonical(nil, map[string]string{"A": "B"})
	index := slices.IndexFunc(registry, func(r shim.Registration) bool { return r.Name == "model-override" })
	if index < 0 {
		t.Fatal("shimregistry.Canonical has no model-override registration")
	}
	override := registry[index]
	if override.Enabled {
		t.Error("model-override is enabled by default, want opt-in")
	}
	if override.Messages == nil || override.CountTokens == nil || override.ResponsesHTTP == nil ||
		override.ResponsesWS == nil || override.ChatCompletions == nil || override.Interactions == nil {
		t.Error("model-override must explicitly bind all six typed factories")
	}
	if meter := slices.IndexFunc(registry, func(r shim.Registration) bool { return r.Name == "usage-meter" }); meter <= index {
		t.Errorf("usage-meter at %d, want after model-override at %d so it observes the substituted model", meter, index)
	}
	registry[index].Enabled = true
	ctx := t.Context()
	for _, ep := range modelOverrideHTTPEndpoints {
		chain := registry.BindHTTP(ep).NewChain(ctx)
		if chain.WSClientAdapter(ctx, nil) != nil || chain.HasBufferedTransformer() || chain.StreamAdapter(ctx, nil) != nil || chain.WSServerAdapter(ctx, nil) != nil {
			t.Errorf("%s: Model override installed more than a request hook", ep.Upstream())
		}
	}
	ws := registry.BindWS(endpoint.OpenAIResponsesWS()).NewChain(ctx)
	if ws.WSClientAdapter(ctx, nil) == nil || ws.WSServerAdapter(ctx, nil) != nil || ws.HasBufferedTransformer() || ws.StreamAdapter(ctx, nil) != nil {
		t.Error("expected only a client Message hook")
	}
	if _, body, err := ws.RunRequest(ctx, "", nil, []byte(`{"model":"A"}`)); err != nil || string(body) != `{"model":"A"}` {
		t.Errorf("WebSocket installed request hook: %s, %v", body, err)
	}
}

func TestModelOverrideGoogleInteractionsPreservesSignedReplay(t *testing.T) {
	const replay = `{
  "input": [{"type":"thought","signature":"signed+\/=="},
            {"type":"function_call","arguments":{"model":"A","n":1.00e+02}},
            {"type":"function_result","result":{"agent":null}}],
  "model" : `
	const tail = `, "store":false, "unknown":-0 }`
	const body = replay + `"A"` + tail
	const want = replay + `"longer-target"` + tail
	ep := endpoint.GoogleInteractions()
	chain := enableOnly(t, shimregistry.Canonical(nil, map[string]string{"A": "longer-target"}), "model-override").BindHTTP(ep).NewChain(t.Context())
	input := []byte(body)
	_, got, err := chain.RunRequest(t.Context(), "", nil, input)
	if err != nil || string(got) != want || string(input) != body {
		t.Fatalf("RunRequest() = %q, %v; want %q and unmodified input, got input %q", got, err, want, input)
	}
	if cap(got) != len(want) {
		t.Errorf("rewritten capacity = %d, want exact replay size %d", cap(got), len(want))
	}
}

func TestModelOverrideGoogleInteractionsAgent(t *testing.T) {
	rules := map[string]string{"A": "B"}
	for _, body := range []string{
		`{"agent":"A"}`,
		`{"model":"A","agent":"other"}`,
		`{"agent":"other","model":"A"}`,
		`{"model":"A","agent":null}`,
		`{"model":"A","agent":{"id":"A"}}`,
		`{"agent":true,"model":"A","agent":"A"}`,
		`{"model":"A","ag\u0065nt":"A"}`,
	} {
		if got := overrideHTTPBody(t, rules, endpoint.GoogleInteractions(), body); got != body {
			t.Errorf("agent request = %q, want unchanged %q", got, body)
		}
	}
	const rest = `, "Agent":"A", "input":[{"agent":"A"}], "tools":[{"agent":true}], "metadata":{"agent":null}}`
	if got := overrideHTTPBody(t, rules, endpoint.GoogleInteractions(), `{"model":"A"`+rest); got != `{"model":"B"`+rest {
		t.Errorf("nested agent or differently cased Agent blocked substitution: %s", got)
	}
	for _, ep := range modelOverrideHTTPEndpoints {
		if ep == endpoint.GoogleInteractions() {
			continue
		}
		if got := overrideHTTPBody(t, rules, ep, `{"model":"A","agent":"A"}`); got != `{"model":"B","agent":"A"}` {
			t.Errorf("%s: Google agent rule affected another Endpoint: %s", ep.Upstream(), got)
		}
	}
}

func TestModelOverrideChangesNoTrafficWhenDisabledOrEmpty(t *testing.T) {
	body := `{"model":"A"}`
	disabled := shimregistry.Canonical(nil, map[string]string{"A": "B"}).BindHTTP(endpoint.AnthropicMessages()).NewChain(context.Background())
	if _, got, err := disabled.RunRequest(context.Background(), "", nil, []byte(body)); err != nil || string(got) != body {
		t.Errorf("disabled override request = %q, %v, want unchanged", got, err)
	}
	if transform := shimregistry.Canonical(nil, map[string]string{"A": "B"}).BindWS(endpoint.OpenAIResponsesWS()).NewChain(context.Background()).WSClientAdapter(context.Background(), nil); transform != nil {
		t.Error("disabled override installed a client Message transform")
	}
	for _, rules := range []map[string]string{nil, {}} {
		assertOverride(t, rules, body, body)
		message := &shim.Message{Kind: shim.MessageText, Data: []byte(`{"type":"response.create","model":"A"}`)}
		monitor, arms := shim.NewCountingMonitor()
		transform := overrideWSClient(t, rules, monitor)
		if emit := transform(context.Background(), message); !emit || message.Kind != shim.MessageText || string(message.Data) != `{"type":"response.create","model":"A"}` {
			t.Errorf("empty-map override Message = (%t, %v, %q), want emitted unchanged", emit, message.Kind, message.Data)
		}
		if got := arms(); got != 1 {
			t.Errorf("watchdog armed %d times, want one invocation even for empty rules", got)
		}
	}
}

func TestModelOverrideRunsBeforeUsageMeterSoRequestedModelIsSubstituted(t *testing.T) {
	ctx := context.Background()
	var turns []usage.Turn
	sink := recordFunc(func(turn usage.Turn) { turns = append(turns, turn) })
	registry := enableOnly(t, shimregistry.Canonical(sink, map[string]string{"gpt-5.6-sol": "gpt-5.6-sol-fast"}), "model-override", "usage-meter")
	chain := registry.BindHTTP(endpoint.OpenAIResponsesHTTP()).NewChain(ctx)
	if _, got, err := chain.RunRequest(ctx, "", nil, []byte(`{"model":"gpt-5.6-sol","service_tier":"priority"}`)); err != nil || string(got) != `{"model":"gpt-5.6-sol-fast","service_tier":"priority"}` {
		t.Fatalf("RunRequest() = %q, %v, want substituted model and preserved service_tier intent", got, err)
	}
	response := []byte(`{"id":"resp","model":"gpt-5.6-sol-reported","status":"completed","service_tier":"default","usage":{"input_tokens":3,"output_tokens":2}}`)
	if got, err := chain.RunBuffered(ctx, response); err != nil || string(got) != string(response) {
		t.Fatalf("RunBuffered() = %q, %v, want unchanged", got, err)
	}
	if len(turns) != 1 || turns[0].RequestedModel == nil || *turns[0].RequestedModel != "gpt-5.6-sol-fast" ||
		turns[0].Model != "gpt-5.6-sol-reported" || turns[0].OpenAIServiceTier == nil || *turns[0].OpenAIServiceTier != "default" {
		t.Fatalf("Turns = %+v, want post-override Requested model with completion-derived model and tier", turns)
	}
}

func TestModelOverrideCarriesNoStateAcrossConcurrentRequests(t *testing.T) {
	registry := enableOnly(t, shimregistry.Canonical(nil, map[string]string{"A": "B", "C": "D"}), "model-override")
	cases := []struct{ body, want string }{
		{`{"model":"A"}`, `{"model":"B"}`},
		{`{"model":"C"}`, `{"model":"D"}`},
		{`{"input":"no model"}`, `{"input":"no model"}`},
		{`{"model":"unmapped"}`, `{"model":"unmapped"}`},
	}
	ctx := t.Context()
	var wg sync.WaitGroup
	for _, ep := range modelOverrideHTTPEndpoints {
		for _, tc := range cases {
			wg.Go(func() {
				chain := registry.BindHTTP(ep).NewChain(ctx)
				if _, got, err := chain.RunRequest(ctx, "", nil, []byte(tc.body)); err != nil || string(got) != tc.want {
					t.Errorf("%s request %q = %q, %v, want %q", ep.Upstream(), tc.body, got, err, tc.want)
				}
			})
		}
	}
	wg.Wait()
}
