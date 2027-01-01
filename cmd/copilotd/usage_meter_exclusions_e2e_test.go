package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/catalog"
	"github.com/ningw42/copilotd/internal/config"
)

// The synthetic Codex release the Codex models edge serves; its sole entry is
// the only OpenAI model Copilot lists, independent of the vendored floor.
const (
	usageMeterCodexTag    = "rust-v999.0.0"
	usageMeterCodexCommit = "0123456789abcdef0123456789abcdef01234567"
	usageMeterCodexModel  = "gpt-usage-meter-synthetic"
)

func TestServeLifecycleUsageMeterExcludesCountTokensAndCatalogs(t *testing.T) {
	// Valid catalog data plus fields that would qualify as either native
	// completion if the upstream body were mistakenly sent through a meter.
	const models = `{"id":"not-an-inference","type":"message","model":"not-an-inference-model","status":"completed","stop_reason":"end_turn","usage":{"input_tokens":91,"output_tokens":17},"data":[
		{"id":"` + usageMeterCodexModel + `","name":"GPT test","vendor":"OpenAI","model_picker_enabled":true,"supported_endpoints":["/responses"]},
		{"id":"claude-test","name":"Claude test","vendor":"Anthropic","model_picker_enabled":true,"supported_endpoints":["/v1/messages"]}
	]}`
	const countTokens = `{"input_tokens":91,"id":"not-a-message","type":"message","model":"count-model","stop_reason":"end_turn","usage":{"input_tokens":91,"output_tokens":17}}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /models":
			_, _ = io.WriteString(w, models)
		case "POST /v1/messages/count_tokens":
			_, _ = io.WriteString(w, countTokens)
		case "POST /responses":
			_, _ = io.WriteString(w, bufferedUsageSurfaceCases[0].completion)
		case "POST /v1/messages":
			_, _ = io.WriteString(w, bufferedUsageSurfaceCases[1].completion)
		default:
			t.Errorf("unexpected upstream route: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	codexEdge := newCodexReleaseEdge(t, usageMeterCodexTag, usageMeterCodexCommit, completeCodexModelsBytes(t, usageMeterCodexModel, "usage meter prompt"))
	logs := newUsageReportLogs()
	harness := startUsageMeterServeHarnessWithEdges(t, upstream.URL, newPhase4Logger(t, logs), func(cfg *config.ServeConfig) {
		cfg.CodexCatalogEnabled = true
		cfg.CodexCatalogRefreshInterval = time.Hour
	}, nil, func(edges *serveEdges) {
		edges.CodexModels = catalog.ModelsEdge{BaseURL: codexEdge.URL, Client: codexEdge.Client()}
	})
	awaitCachedValue(t, harness.baseURL, "codex_models", "fetched", usageMeterCodexTag)

	// Positive controls keep an accidentally disabled meter from satisfying
	// every exclusion. The only rows after all requests must be these two.
	for _, surface := range bufferedUsageSurfaceCases {
		resp, body := doUsagePOST(t, context.Background(), harness.baseURL, surface.path, "included-"+surface.protocol, `{}`)
		if resp.StatusCode != http.StatusOK || string(body) != surface.completion {
			t.Fatalf("inference control = %d %q, want unchanged completion", resp.StatusCode, body)
		}
	}
	resp, body := doUsagePOST(t, context.Background(), harness.baseURL, "/anthropic/v1/messages/count_tokens", "excluded-count-tokens", `{}`)
	if resp.StatusCode != http.StatusOK || string(body) != countTokens {
		t.Errorf("count_tokens = %d %q, want unchanged estimate payload", resp.StatusCode, body)
	}

	paths := []string{"/models", "/anthropic/v1/models", "/openai/v1/models", "/openai/v1/models?client_version=fixture"}
	for _, path := range paths {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, harness.baseURL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+testAPIKey)
		req.Header.Set("X-Request-Id", "excluded-catalog")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d %q, %v; want successful catalog", path, resp.StatusCode, body, err)
		}
		if path == "/models" {
			if string(body) != models {
				t.Errorf("raw models changed: %s", body)
			}
			continue
		}
		var catalog struct {
			Object string `json:"object"`
			Data   []struct {
				ID     string `json:"id"`
				Object string `json:"object"`
				Type   string `json:"type"`
			} `json:"data"`
			Models []struct {
				Slug string `json:"slug"`
			} `json:"models"`
			HasMore *bool  `json:"has_more"`
			FirstID string `json:"first_id"`
		}
		if err := json.Unmarshal(body, &catalog); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		switch path {
		case "/anthropic/v1/models":
			if len(catalog.Data) != 1 || catalog.Data[0].ID != "claude-test" || catalog.Data[0].Type != "model" || catalog.HasMore == nil || *catalog.HasMore || catalog.FirstID != "claude-test" {
				t.Errorf("Anthropic catalog shape/membership = %s", body)
			}
		case "/openai/v1/models":
			if catalog.Object != "list" || len(catalog.Data) != 1 || catalog.Data[0].ID != usageMeterCodexModel || catalog.Data[0].Object != "model" {
				t.Errorf("OpenAI catalog shape/membership = %s", body)
			}
		default:
			if len(catalog.Models) != 1 || catalog.Models[0].Slug != usageMeterCodexModel || len(catalog.Data) != 0 {
				t.Errorf("Codex catalog shape/membership = %s", body)
			}
		}
	}

	db, report := externalUsageDB(t, harness)
	assertCleanUsageReport(t, report)

	// Count Tokens is an unmetered inference Endpoint; raw passthrough and
	// Catalogs must not even construct a Chain.
	snapshot := logs.String()
	counts := phase4LogLinesContaining(snapshot, "msg=access", "request_id=excluded-count-tokens")
	if len(counts) != 1 || !strings.Contains(counts[0], "hook_overruns=0") {
		t.Errorf("want one Count Tokens access record with zero hook overruns, got %v", counts)
	}
	access := phase4LogLinesContaining(snapshot, "msg=access", "request_id=excluded-catalog")
	if len(access) != len(paths) {
		t.Fatalf("got %d catalog/raw access records, want %d", len(access), len(paths))
	}
	for _, line := range access {
		if strings.Contains(line, "hook_overruns=") {
			t.Errorf("unexpected Chain for non-inference request: %s", line)
		}
	}
	for _, protocol := range []string{"responses", "messages"} {
		if got := queryUsageCount(t, db, protocol, ""); got != 1 {
			t.Errorf("%s rows = %d, want only the inference control and no excluded-route rows", protocol, got)
		}
		if got := queryUsageCount(t, db, protocol, "request_id = ?", "included-"+protocol); got != 1 {
			t.Errorf("%s inference control rows = %d, want 1", protocol, got)
		}
	}
}
