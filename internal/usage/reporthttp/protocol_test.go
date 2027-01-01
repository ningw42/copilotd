package reporthttp_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/reporthttp"
)

func completePricingReportJSON(t *testing.T) (string, report.Query) {
	t.Helper()
	return v2Body(t, "&model=m"), report.Query{Timezone: "UTC", Since: "2026-09-01", Until: "2026-09-03", Model: new("m")}
}

func TestClientRequiresAtomicPricingExtensionPresenceAndShapes(t *testing.T) {
	complete, query := completePricingReportJSON(t)
	type example struct {
		name, body string
		valid      bool
	}
	cases := []example{{"complete", complete, true}}
	mutate := func(name string, valid bool, change func(map[string]any)) {
		var root map[string]any
		if err := json.Unmarshal([]byte(complete), &root); err != nil {
			t.Fatal(err)
		}
		change(root)
		body, err := json.Marshal(root)
		if err != nil {
			t.Fatal(err)
		}
		cases = append(cases, example{name, string(body), valid})
	}
	for _, level := range []string{"rows", "models", "total", "buckets"} {
		mutate("missing "+level+" cost", false, func(root map[string]any) { delete(wireLevel(root, level), "cost") })
	}
	for _, level := range []string{"rows", "models"} {
		mutate("missing "+level+" pricing match", false, func(root map[string]any) { delete(wireLevel(root, level), "pricing_match") })
	}
	mutate("NULL top pricing", false, func(root map[string]any) { root["pricing"] = nil })
	mutate("NULL cost", false, func(root map[string]any) { root["total"].(map[string]any)["cost"] = nil })
	mutate("NULL pricing match", false, func(root map[string]any) {
		wireLevel(root, "models")["pricing_match"] = nil
	})
	mutate("unresolved shape has known matched field", false, func(root map[string]any) {
		wireLevel(root, "models")["pricing_match"] = map[string]any{"status": "unknown", "provider": nil}
	})
	mutate("matched shape missing method", false, func(root map[string]any) {
		delete(wireLevel(root, "rows")["pricing_match"].(map[string]any), "method")
	})
	mutate("grand total has pricing match", false, func(root map[string]any) {
		root["total"].(map[string]any)["pricing_match"] = map[string]any{"status": "unknown"}
	})
	mutate("unknown additive extension members", true, func(root map[string]any) {
		root["pricing"].(map[string]any)["future"] = map[string]any{"nested": true}
		wireLevel(root, "rows")["cost"].(map[string]any)["future"] = "retained"
		wireLevel(root, "models")["pricing_match"].(map[string]any)["future"] = []any{1.0}
	})
	mutate("dangling cost without top", false, func(root map[string]any) { delete(root, "pricing") })

	var body atomic.Value
	body.Store(complete)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body.Load().(string))
	}))
	t.Cleanup(server.Close)
	client, err := reporthttp.NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body.Store(tc.body)
			got, original, err := client.FetchReport(context.Background(), query)
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%t error=%v", tc.valid, err)
			}
			if tc.valid && string(original) != tc.body {
				t.Fatal("validated original bytes changed")
			}
			if tc.name == "complete" && (got.Pricing == nil || got.Rows[0].Cost.Amount == nil || got.Rows[0].PricingMatch.Status != report.PricingMatchMatched) {
				t.Fatalf("complete extension not retained: %+v", got)
			}
		})
	}
}

func TestClientValidatesPricingProvenanceAndMatchedIdentity(t *testing.T) {
	complete, query := completePricingReportJSON(t)
	type example struct {
		name  string
		valid bool
		edit  func(map[string]any)
	}
	cases := []example{
		{"fallback successful fetch time", true, func(root map[string]any) { root["pricing"].(map[string]any)["last_success"] = "2026-09-01T01:00:00Z" }},
		{"nullable last success", true, func(root map[string]any) { root["pricing"].(map[string]any)["last_success"] = nil }},
		{"1024-byte escaped control identity", true, func(root map[string]any) {
			wireLevel(root, "rows")["pricing_match"].(map[string]any)["model"] = strings.Repeat("\x01", 1024)
			wireLevel(root, "models")["pricing_match"].(map[string]any)["model"] = strings.Repeat("\x01", 1024)
		}},
		{"1025-byte identity", false, func(root map[string]any) {
			wireLevel(root, "rows")["pricing_match"].(map[string]any)["provider"] = strings.Repeat("p", 1025)
		}},
		{"empty identity", false, func(root map[string]any) {
			wireLevel(root, "models")["pricing_match"].(map[string]any)["model"] = ""
		}},
		{"unknown match status", false, func(root map[string]any) {
			wireLevel(root, "rows")["pricing_match"].(map[string]any)["status"] = "future"
		}},
		{"unknown match method", false, func(root map[string]any) {
			wireLevel(root, "models")["pricing_match"].(map[string]any)["method"] = "prefix"
		}},
		{"short content digest", false, func(root map[string]any) { root["pricing"].(map[string]any)["version"] = "sha256:test" }},
		{"uppercase content digest", false, func(root map[string]any) {
			root["pricing"].(map[string]any)["version"] = "sha256:" + strings.Repeat("A", 64)
		}},
		{"unknown source", false, func(root map[string]any) { root["pricing"].(map[string]any)["source"] = "embedded" }},
		{"effective date is not timestamp", false, func(root map[string]any) { root["pricing"].(map[string]any)["last_success"] = "2026-09-01" }},
		{"absent presentation-only context policy", true, func(root map[string]any) { delete(root["pricing"].(map[string]any), "context_policy") }},
		{"legacy context policy is additive", true, func(root map[string]any) { root["pricing"].(map[string]any)["context_policy"] = "highest_tier" }},
	}
	for _, field := range []string{"dataset", "currency", "basis", "cache_write_policy", "version", "source", "last_success"} {
		field := field
		cases = append(cases, example{"missing " + field, false, func(root map[string]any) { delete(root["pricing"].(map[string]any), field) }})
	}
	var body atomic.Value
	body.Store(complete)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body.Load().(string))
	}))
	t.Cleanup(server.Close)
	client, err := reporthttp.NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var root map[string]any
			if err := json.Unmarshal([]byte(complete), &root); err != nil {
				t.Fatal(err)
			}
			tc.edit(root)
			raw, err := json.Marshal(root)
			if err != nil {
				t.Fatal(err)
			}
			body.Store(string(raw))
			_, original, err := client.FetchReport(context.Background(), query)
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%t error=%v", tc.valid, err)
			}
			if tc.valid && string(original) != string(raw) {
				t.Fatal("provenance/identity bytes changed")
			}
		})
	}
}

func TestClientValidatesPricingDecimalAndCoverageBounds(t *testing.T) {
	complete, query := completePricingReportJSON(t)
	type example struct {
		name   string
		valid  bool
		level  string
		mutate func(map[string]any)
	}
	cases := []example{
		{"128-byte amount", true, "rows", func(cost map[string]any) { cost["amount"] = strings.Repeat("9", 128) }},
		{"24-place amount", true, "models", func(cost map[string]any) { cost["amount"] = "0." + strings.Repeat("0", 23) + "1" }},
		{"priceable free", true, "total", func(cost map[string]any) {
			cost["amount"] = "0"
		}},
		{"all unpriced nonempty", true, "rows", func(cost map[string]any) {
			cost["amount"], cost["priced_turns"] = nil, "0"
			cost["unpriced"].(map[string]any)["missing_usage"] = "2"
		}},
		{"129-byte amount", false, "rows", func(cost map[string]any) { cost["amount"] = strings.Repeat("9", 129) }},
		{"25-place amount", false, "models", func(cost map[string]any) { cost["amount"] = "0." + strings.Repeat("0", 24) + "1" }},
		{"leading-zero amount", false, "total", func(cost map[string]any) { cost["amount"] = "01" }},
		{"trailing fractional zero", false, "rows", func(cost map[string]any) { cost["amount"] = "1.0" }},
		{"exponent amount", false, "models", func(cost map[string]any) { cost["amount"] = "1e0" }},
		{"negative amount", false, "total", func(cost map[string]any) { cost["amount"] = "-1" }},
		{"numeric amount", false, "rows", func(cost map[string]any) { cost["amount"] = 1.0 }},
		{"NULL priced amount", false, "rows", func(cost map[string]any) { cost["amount"] = nil }},
		{"nonnull all-unpriced amount", false, "models", func(cost map[string]any) {
			cost["amount"], cost["priced_turns"] = "0", "0"
			cost["unpriced"].(map[string]any)["missing_usage"] = "2"
		}},
		{"missing reason", false, "total", func(cost map[string]any) { delete(cost["unpriced"].(map[string]any), "unknown_model") }},
		{"int64 overflow", false, "rows", func(cost map[string]any) { cost["priced_turns"] = "9223372036854775808" }},
		{"reason sum overflow", false, "models", func(cost map[string]any) {
			cost["priced_turns"] = "1"
			unpriced := cost["unpriced"].(map[string]any)
			unpriced["unknown_model"] = "9223372036854775807"
			unpriced["ambiguous_model"] = "9223372036854775807"
			unpriced["missing_rate"] = "3"
			unpriced["missing_usage"] = "0"
			unpriced["inconsistent_usage"] = "0"
		}},
		{"reason sum mismatch", false, "total", func(cost map[string]any) { cost["unpriced"].(map[string]any)["missing_usage"] = "2" }},
		{"negative count", false, "rows", func(cost map[string]any) { cost["priced_turns"] = "-1" }},
		{"plus count", false, "models", func(cost map[string]any) { cost["priced_turns"] = "+1" }},
		{"leading-zero count", false, "total", func(cost map[string]any) { cost["priced_turns"] = "01" }},
		{"numeric count", false, "rows", func(cost map[string]any) { cost["priced_turns"] = 1.0 }},
		{"NULL count", false, "models", func(cost map[string]any) { cost["priced_turns"] = nil }},
	}
	var body atomic.Value
	body.Store(complete)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body.Load().(string))
	}))
	t.Cleanup(server.Close)
	client, err := reporthttp.NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.name+"/"+tc.level, func(t *testing.T) {
			var root map[string]any
			if err := json.Unmarshal([]byte(complete), &root); err != nil {
				t.Fatal(err)
			}
			aggregate := wireLevel(root, tc.level)
			tc.mutate(aggregate["cost"].(map[string]any))
			raw, err := json.Marshal(root)
			if err != nil {
				t.Fatal(err)
			}
			body.Store(string(raw))
			_, original, err := client.FetchReport(context.Background(), query)
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%t error=%v body=%s", tc.valid, err, raw)
			}
			if tc.valid && string(original) != string(raw) {
				t.Fatal("validated decimal bytes changed")
			}
		})
	}
}

func TestClientRejectsDuplicateAndMalformedUnicodeInsidePricingExtension(t *testing.T) {
	complete, query := completePricingReportJSON(t)
	cases := []struct{ name, old, replacement string }{
		{"duplicate provenance", `"source":"fallback"`, `"source":"fallback","source":"fetched"`},
		{"escaped duplicate provenance", `"source":"fallback"`, `"source":"fallback","sourc\u0065":"fetched"`},
		{"duplicate cost", `"amount":"9007199254.7410025"`, `"amount":"9007199254.7410025","amount":"0.5"`},
		{"duplicate reason", `"unknown_model":"0"`, `"unknown_model":"0","unknown_\u006dodel":"1"`},
		{"duplicate match", `"status":"matched"`, `"status":"matched","statu\u0073":"unknown"`},
		{"unpaired matched identity", `"provider":"openai","model":"m"`, `"provider":"openai","model":"\ud800"`},
	}
	var body atomic.Value
	body.Store(complete)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body.Load().(string))
	}))
	t.Cleanup(server.Close)
	client, err := reporthttp.NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(complete, tc.old) {
				t.Fatal("fixture replacement target absent")
			}
			body.Store(strings.Replace(complete, tc.old, tc.replacement, 1))
			if _, _, err := client.FetchReport(context.Background(), query); err == nil {
				t.Fatal("malformed pricing extension accepted")
			}
		})
	}
	parts := strings.SplitN(complete, `"provider":"openai"`, 2)
	invalidUTF8 := append([]byte(parts[0]+`"provider":"`), 0xff)
	invalidUTF8 = append(invalidUTF8, []byte(`"`+parts[1])...)
	body.Store(string(invalidUTF8))
	if _, _, err := client.FetchReport(context.Background(), query); err == nil {
		t.Fatal("invalid UTF-8 pricing identity accepted")
	}
}

func TestClientValidatesCompleteWireContract(t *testing.T) {
	base, query := completePricingReportJSON(t)
	queryWithoutModel := query
	queryWithoutModel.Model = nil
	type example struct {
		name, body string
		query      report.Query
		valid      bool
	}
	cases := []example{
		{name: "complete native report", body: base, query: query, valid: true},
		{name: "unsolicited effective model filter", body: base, query: queryWithoutModel},
		{name: "malformed", body: `{`, query: query},
		{name: "truncated nesting", body: strings.TrimSuffix(base, "}"), query: query},
		{name: "trailing document", body: base + ` {}`, query: query},
		{name: "trailing scalar", body: base + ` true`, query: query},
	}
	mutate := func(name string, q report.Query, valid bool, change func(map[string]any)) {
		var root map[string]any
		if err := json.Unmarshal([]byte(base), &root); err != nil {
			t.Fatal(err)
		}
		change(root)
		body, err := json.Marshal(root)
		if err != nil {
			t.Fatal(err)
		}
		cases = append(cases, example{name: name, body: string(body), query: q, valid: valid})
	}
	invalidMutation := func(name string, change func(map[string]any)) {
		mutate(name, query, false, change)
	}

	for _, key := range []string{"schema_version", "generated_at", "timezone", "period", "since", "until", "window_start", "window_end", "scope", "collection", "protocol", "model", "buckets", "rows", "models", "total"} {
		invalidMutation("missing "+key, func(root map[string]any) { delete(root, key) })
		invalidMutation("case is not "+key, func(root map[string]any) {
			root[strings.ToUpper(key)] = root[key]
			delete(root, key)
		})
	}
	for _, tc := range []struct {
		key   string
		value any
	}{
		{"schema_version", 1}, {"schema_version", nil},
		{"timezone", "Etc/UTC"}, {"period", "week"}, {"since", "2026-08-01"}, {"until", "2026-09-04"},
		{"model", nil}, {"model", "模型 "}, {"protocol", "responses"},
		{"buckets", nil}, {"rows", nil}, {"models", nil},
	} {
		invalidMutation("contradictory "+tc.key, func(root map[string]any) { root[tc.key] = tc.value })
	}

	for _, native := range []string{"messages", "responses"} {
		for _, level := range []string{"rows", "models", "total", "buckets"} {
			getTotal := func(root map[string]any) map[string]any {
				return wireLevel(root, level)["by_protocol"].(map[string]any)[native].(map[string]any)
			}
			for name := range nativeUsage(t, base, level, native) {
				for _, kind := range []string{"missing", "case variant", "NULL", "missing sum", "missing coverage", "coverage too high", "sum overflow"} {
					invalidMutation(native+"/"+level+"/"+name+"/"+kind, func(root map[string]any) {
						metrics := getTotal(root)["usage"].(map[string]any)
						metric := metrics[name].(map[string]any)
						switch kind {
						case "missing":
							delete(metrics, name)
						case "case variant":
							metrics[strings.ToUpper(name)] = metric
							delete(metrics, name)
						case "NULL":
							metrics[name] = nil
						case "missing sum":
							delete(metric, "sum")
						case "missing coverage":
							delete(metric, "covered_turns")
						case "coverage too high":
							metric["covered_turns"] = "3"
						case "sum overflow":
							metric["sum"] = "9223372036854775808"
						}
					})
				}
			}
			for _, bad := range []any{"-1", "+1", "01", "1.0", "1e0", "9223372036854775808", float64(2), nil} {
				invalidMutation(native+"/"+level+" invalid turns", func(root map[string]any) { getTotal(root)["turns"] = bad })
			}
			for _, tc := range []struct {
				name     string
				sum      any
				coverage string
			}{
				{"input_tokens", nil, "2"},
				{"output_tokens", "9", "0"},
				{"input_tokens", nil, "1"},
				{"output_tokens", "0", "0"},
			} {
				invalidMutation(native+"/"+level+" sum coverage contradiction", func(root map[string]any) {
					getTotal(root)["usage"].(map[string]any)[tc.name] = map[string]any{"sum": tc.sum, "covered_turns": tc.coverage}
				})
			}
		}
	}

	for _, tc := range []struct {
		name, old, replacement string
		valid                  bool
	}{
		{"duplicate root", `"schema_version":2`, `"schema_version":2,"schema_version":2`, false},
		{"escaped duplicate root", `"schema_version":2`, `"schema_version":2,"schema_versi\u006fn":1`, false},
		{"duplicate rows", `"rows":`, `"rows":[],"rows":`, false},
		{"escaped duplicate row", `"bucket_start":`, `"bucket_start":"2026-09-01","bucket_\u0073tart":`, false},
		{"escaped duplicate metric member", `"sum":`, `"sum":null,"\u0073um":`, false},
		{"escaped duplicate native metric", `"thinking_tokens":`, `"thinking_tokens":{},"thinking_\u0074okens":`, false},
		{"duplicate additive nested", `"schema_version":2`, `"schema_version":2,"future":[{"x":1,"\u0078":2}]`, false},
		{"invalid UTF8", `"schema_version":2`, "\"schema_version\":2,\"future\":\"\xff\"", false},
		{"unpaired high", `"schema_version":2`, `"schema_version":2,"future":"\ud800"`, false},
		{"unpaired low", `"schema_version":2`, `"schema_version":2,"future":"\udc00"`, false},
		{"high non-low pair", `"schema_version":2`, `"schema_version":2,"future":"\ud800\u0061"`, false},
		{"surrogate key", `"schema_version":2`, `"schema_version":2,"\ud800":1`, false},
		{"valid pair and additive case", `"schema_version":2`, `"schema_version":2,"SCHEMA_VERSION":999,"future":{"pair":"\ud83d\ude00","x":1,"X":2}`, true},
	} {
		if !strings.Contains(base, tc.old) {
			t.Fatal("invalid mutation fixture")
		}
		cases = append(cases, example{name: tc.name, body: strings.Replace(base, tc.old, tc.replacement, 1), query: query, valid: tc.valid})
	}

	mutate("unknown native metric remains additive", query, true, func(root map[string]any) {
		metrics := wireLevel(root, "total")["by_protocol"].(map[string]any)["messages"].(map[string]any)["usage"].(map[string]any)
		metrics["future_native_tokens"] = map[string]any{"sum": "999"}
	})
	var body atomic.Value
	body.Store(base)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body.Load().(string))
	}))
	defer server.Close()
	client, err := reporthttp.NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body.Store(tc.body)
			_, original, err := client.FetchReport(context.Background(), tc.query)
			if (err == nil) != tc.valid {
				t.Fatalf("protocol valid=%t: %v", tc.valid, err)
			}
			if tc.valid && string(original) != tc.body {
				t.Fatal("original additive bytes lost")
			}
		})
	}
	if calls.Load() != int32(len(cases)) {
		t.Fatalf("protocol matrix made %d calls for %d cases", calls.Load(), len(cases))
	}
}

func wireLevel(root map[string]any, level string) map[string]any {
	if level == "total" {
		return root[level].(map[string]any)
	}
	a := root[level].([]any)[0].(map[string]any)
	if level == "buckets" {
		return a["total"].(map[string]any)
	}
	return a
}

func nativeUsage(t *testing.T, base, level, native string) map[string]any {
	t.Helper()
	var root map[string]any
	if err := json.Unmarshal([]byte(base), &root); err != nil {
		t.Fatal(err)
	}
	return wireLevel(root, level)["by_protocol"].(map[string]any)[native].(map[string]any)["usage"].(map[string]any)
}
