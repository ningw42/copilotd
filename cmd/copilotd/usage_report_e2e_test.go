package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/config"
	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/reporthttp"
)

func assertTextExcludes(t *testing.T, text string, fragments ...string) {
	t.Helper()
	for _, fragment := range fragments {
		if strings.Contains(text, fragment) {
			t.Errorf("unexpected fragment %q in:\n%s", fragment, text)
		}
	}
}

func TestAnthropicAndCombinedUsageCommandThroughProductionListener(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "messages") {
			_, _ = io.WriteString(w, `{"id":"repeated","type":"message","stop_reason":"end_turn","model":"claude-reported","usage":{"input_tokens":12,"output_tokens":9,"cache_creation_input_tokens":2000,"cache_read_input_tokens":6000,"cache_creation":{"ephemeral_5m_input_tokens":750,"ephemeral_1h_input_tokens":1250},"output_tokens_details":{"thinking_tokens":4}}}`)
		} else {
			_, _ = io.WriteString(w, `{"id":"repeated","status":"completed","model":"openai-reported","usage":{"input_tokens":8012,"output_tokens":9,"input_tokens_details":{"cached_tokens":6000,"cache_write_tokens":2000},"output_tokens_details":{"reasoning_tokens":4},"total_tokens":8021}}`)
		}
	}))
	defer upstream.Close()
	h := startUsageMeterServeHarness(t, upstream.URL, discardLogger(t), nil, nil)
	now := time.Now().UTC()
	since, until := now.Format(time.DateOnly), now.AddDate(0, 0, 1).Format(time.DateOnly)
	base := []string{"usage", "--endpoint", h.baseURL, "--timezone", "UTC", "--since", since, "--until", until}
	invoke := func(protocol string) string {
		t.Helper()
		args := append([]string{}, base...)
		if protocol != "" {
			args = append(args, "--protocol", protocol)
		}
		var stdout, stderr bytes.Buffer
		if code := run(args, noEnv(), &stdout, &stderr); code != 0 || stderr.Len() != 0 {
			t.Fatalf("protocol=%q exit=%d stderr=%s", protocol, code, stderr.String())
		}
		return stdout.String()
	}
	empty := invoke("")
	if strings.Count(empty, "No stored Turns in the selected range.") != 1 || strings.Count(empty, "╭") != 1 {
		t.Fatalf("selected empty sections: %s", empty)
	}
	for _, path := range []string{"/anthropic/v1/messages", "/openai/v1/responses"} {
		request, _ := http.NewRequest("POST", h.baseURL+path, strings.NewReader(`{"model":"requested-alias"}`))
		request.Header.Set("Authorization", "Bearer "+testAPIKey)
		request.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if response.StatusCode != 200 {
			t.Fatalf("inference %s: %d", path, response.StatusCode)
		}
	}
	client, _ := reporthttp.NewClient(h.baseURL)
	deadline := time.Now().Add(4 * time.Second)
	for {
		// Normal asynchronous persistence, never a reporter-triggered flush.
		result, _, err := client.FetchReport(context.Background(), report.Query{Timezone: "UTC", Since: since, Until: until})
		if err != nil {
			t.Fatal(err)
		}
		if result.Total.Turns == 2 && len(result.Total.ByProtocol) == 2 {
			if *result.Total.ByProtocol["messages"].Usage["ephemeral_5m_input_tokens"].Sum != 750 || *result.Total.ByProtocol["messages"].Usage["ephemeral_1h_input_tokens"].Sum != 1250 || *result.Total.ByProtocol["messages"].Usage["thinking_tokens"].Sum != 4 {
				t.Fatal("secondary native metrics lost in HTTP")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("normal persistence not visible through production reports")
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, protocol := range []string{"messages", "responses", "all", ""} {
		text := invoke(protocol)
		if strings.Contains(text, "requested-alias") || strings.Contains(text, "No stored Turns") {
			t.Fatalf("invented identity/empty data: %s", text)
		}
		if strings.Count(text, "╭") != 1 || !strings.Contains(text, "Cache write") || !strings.Contains(text, "8,012") || strings.Contains(text, "claude-reported") != (protocol != "responses") || strings.Contains(text, "openai-reported") != (protocol != "messages") {
			t.Fatal(text)
		}
		if protocol == "" || protocol == "all" {
			for _, want := range []string{"16,024", "4,000", "12,000"} {
				if !strings.Contains(text, want) {
					t.Fatal(text)
				}
			}
		}
		assertTextExcludes(t, text, "Uncached input", "Reasoning", "Thinking")
	}
}

func TestDailyOpenAIUsageCommandThroughProductionListener(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"report-turn","status":"completed","model":"reported-not-requested","usage":{"input_tokens":8012,"output_tokens":9,"input_tokens_details":{"cached_tokens":6000,"cache_write_tokens":2000},"output_tokens_details":{"reasoning_tokens":4},"total_tokens":8021}}`)
	}))
	defer upstream.Close()
	var logs bytes.Buffer
	h := startUsageMeterServeHarness(t, upstream.URL, newPhase4Logger(t, &logs), nil, nil)
	// Own these probe/auth connections, including any unused speculative dial,
	// rather than leaving them in the process-global client's idle pool.
	client := &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()}
	t.Cleanup(client.CloseIdleConnections)
	now := time.Now().UTC()
	since := now.Format(time.DateOnly)
	until := now.AddDate(0, 0, 1).Format(time.DateOnly)
	query := "?protocol=responses&period=day&timezone=UTC&since=" + since + "&until=" + until
	for _, key := range []string{"", "wrong", testAPIKey} {
		request, _ := http.NewRequest("GET", h.baseURL+"/usage/v2/report"+query, nil)
		request.Header.Set("X-Request-Id", "report-access")
		if key != "" {
			request.Header.Set("Authorization", "Bearer "+key)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if response.StatusCode != 200 || response.Header.Get("X-Request-Id") != "report-access" {
			t.Fatalf("unauthenticated report key=%q: %d %s", key, response.StatusCode, body)
		}
	}
	unauth, err := client.Post(h.baseURL+"/openai/v1/responses", "application/json", strings.NewReader(`{"model":"requested"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = unauth.Body.Close()
	if unauth.StatusCode != 401 {
		t.Fatalf("inference auth bypassed: %d", unauth.StatusCode)
	}
	request, _ := http.NewRequest("POST", h.baseURL+"/openai/v1/responses", strings.NewReader(`{"model":"requested"}`))
	request.Header.Set("Authorization", "Bearer "+testAPIKey)
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("inference: %d", response.StatusCode)
	}
	args := []string{"usage", "--endpoint", h.baseURL, "--protocol", "responses", "--timezone", "UTC", "--since", since, "--until", until}
	deadline := time.Now().Add(4 * time.Second)
	for {
		var out, stderr bytes.Buffer
		if code := run(args, noEnv(), &out, &stderr); code != 0 {
			t.Fatalf("usage exit=%d stderr=%s", code, stderr.String())
		}
		if strings.Contains(out.String(), "8,012") && strings.Contains(out.String(), "reported-not-requested") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("persisted report not visible: %s", out.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	assertCleanUsageReport(t, h.stopAfterClient(t, client))
	access := phase4LogLinesContaining(logs.String(), "msg=access", "request_id=report-access")
	if len(access) != 3 {
		t.Fatalf("report access count=%d", len(access))
	}
	for _, line := range access {
		if !strings.Contains(line, "level=INFO") || !strings.Contains(line, "inbound=/usage/v2/report") ||
			strings.Contains(line, "protocol=") || strings.Contains(line, "timezone=") || strings.Contains(line, "hook_overruns=") {
			t.Fatalf("report access scope: %s", line)
		}
	}
}

func TestUsageRetiresV1AndRejectsSurfaceFlag(t *testing.T) {
	h := startUsageMeterServeHarness(t, "http://127.0.0.1:1", discardLogger(t), nil, nil)
	for _, method := range []string{"GET", "HEAD"} {
		request, _ := http.NewRequest(method, h.baseURL+"/usage/v1/report?surface=openai&timezone=UTC", nil)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || response.StatusCode != http.StatusGone || method == "HEAD" && len(body) != 0 {
			t.Fatalf("%s: %d %q %v", method, response.StatusCode, body, err)
		}
		if method == "GET" {
			var legacy struct {
				SchemaVersion int                            `json:"schema_version"`
				Error         struct{ Code, Message string } `json:"error"`
			}
			if err := json.Unmarshal(body, &legacy); err != nil || legacy.SchemaVersion != 1 || legacy.Error.Code != "report_version_retired" || !strings.Contains(legacy.Error.Message, "upgrade") || !strings.Contains(legacy.Error.Message, "/usage/v2/report") {
				t.Fatalf("legacy error: %s, %v", body, err)
			}
		}
	}
	var out, stderr bytes.Buffer
	args := []string{"usage", "--surface", "openai", "--endpoint", h.baseURL, "--timezone", "UTC"}
	if code := run(args, noEnv(), &out, &stderr); code != 1 || out.Len() != 0 || !strings.Contains(stderr.String(), "surface") || !strings.Contains(stderr.String(), "unknown") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, out.String(), stderr.String())
	}
}

func TestDisabledReportDoesNotOpenHistoryOrValidateTimezone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "absent", "usage.db")
	h := startUsageMeterServeHarness(t, "http://127.0.0.1:1", discardLogger(t), func(cfg *config.ServeConfig) { cfg.ShimUsageMeterEnabled = false; cfg.UsageDBPath = path }, nil)
	response, err := http.Get(h.baseURL + "/usage/v2/report?timezone=%xx")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode != 503 || !strings.Contains(string(body), "usage_meter_disabled") {
		t.Fatalf("disabled: %d %s", response.StatusCode, body)
	}
	requestReportStatus(t, h, "POST", "?timezone=%xx", 405, "method_not_allowed")
	requestReportStatus(t, h, "HEAD", "?timezone=%xx", 503, "usage_meter_disabled")
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("disabled report touched database path: %v", err)
	}
	var out, stderr bytes.Buffer
	args := []string{"usage", "--endpoint", h.baseURL, "--protocol", "responses", "--timezone", "UTC", "--since", "2026-09-01", "--until", "2026-09-02"}
	if code := run(args, noEnv(), &out, &stderr); code != 1 || out.Len() != 0 || !strings.Contains(stderr.String(), "usage_meter_disabled") {
		t.Fatalf("disabled command: %d stdout=%s stderr=%s", code, out.String(), stderr.String())
	}
}

func TestUsageReportGroupsByRequestedMidnight(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "usage.db")
	turn := func(at time.Time, input int64) usage.Turn {
		return usage.Turn{At: at, Model: "boundary", Transport: usage.TransportBuffered, Usage: usage.ResponsesUsage{InputTokens: input, OutputTokens: 1}}
	}
	midnight := time.Date(2026, 9, 1, 22, 0, 0, 0, time.UTC) // September 2 in Berlin
	seedUsageHistory(t, path, turn(midnight.Add(-time.Millisecond), 7), turn(midnight, 11))
	h := startUsageMeterServeHarness(t, "http://127.0.0.1:1", discardLogger(t), func(cfg *config.ServeConfig) { cfg.UsageDBPath = path }, nil)
	q := report.Query{Timezone: "Europe/Berlin", Since: "2026-09-01", Until: "2026-09-03"}
	r := waitForUsageReport(t, h.baseURL, q, func(r report.Report) bool { return r.Total.Turns == 2 })
	if len(r.Rows) != 2 || len(r.Buckets) != 2 || !r.Buckets[1].RangeStart.Equal(midnight) {
		t.Fatal(r.Buckets)
	}
	for i, want := range []int64{7, 11} {
		if r.Rows[i].BucketStart != r.Buckets[i].StartDate || *r.Rows[i].Usage.Input.Sum != want || *r.Buckets[i].Total.Usage.Input.Sum != want {
			t.Fatalf("bucket %d: %+v", i, r.Buckets[i])
		}
	}
	var out, stderr bytes.Buffer
	args := []string{"usage", "--endpoint", h.baseURL, "--timezone", q.Timezone, "--since", q.Since, "--until", q.Until}
	if code := run(args, noEnv(), &out, &stderr); code != 0 || !strings.Contains(out.String(), "│ 2026-09-01 ") || !strings.Contains(out.String(), "│ 2026-09-02 ") || strings.Count(out.String(), "│ boundary ") != 2 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, out.String(), stderr.String())
	}
}

func TestUsageCalendarConfigurationThroughProductionListener(t *testing.T) {
	// Every explicit source bypasses unsupported process-local discovery inputs.
	t.Setenv("TZ", "invalid/rules")
	t.Setenv("TZDIR", "/unsupported")
	t.Setenv("ZONEINFO", "/absent")
	h := startUsageMeterServeHarness(t, "http://127.0.0.1:1", discardLogger(t), nil, nil)
	path := filepath.Join(t.TempDir(), "usage.toml")
	if err := os.WriteFile(path, []byte("timezone = 'Europe/Berlin'\nperiod = 'week'\nsince = '2020-12-31'\nuntil = '2021-01-05'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		flags        []string
		env          map[string]string
		zone, period string
	}{
		{nil, nil, "Europe/Berlin", "week"},
		{nil, map[string]string{"COPILOTD_TIMEZONE": "US/Eastern", "COPILOTD_PERIOD": "month"}, "US/Eastern", "month"},
		{[]string{"--timezone", "Etc/UTC", "--period", "year"}, map[string]string{"COPILOTD_TIMEZONE": "US/Eastern", "COPILOTD_PERIOD": "month"}, "Etc/UTC", "year"},
		{[]string{"--timezone", "Asia/Tokyo", "--period", "day"}, nil, "Asia/Tokyo", "day"},
	} {
		args := append([]string{"usage", "--endpoint", h.baseURL, "--config", path}, tc.flags...)
		lookup := func(key string) (string, bool) { value, ok := tc.env[key]; return value, ok }
		var stdout, stderr bytes.Buffer
		code := run(args, lookup, &stdout, &stderr)
		if code != 0 || stderr.Len() != 0 || !strings.Contains(stdout.String(), "Timezone: "+tc.zone) || !strings.Contains(stdout.String(), "Period: "+tc.period) || !strings.Contains(stdout.String(), "Range: 2020-12-31 to 2021-01-05 (exclusive)") || strings.Count(stdout.String(), "No stored Turns in the selected range.") != 1 {
			t.Fatalf("calendar configuration %s/%s: exit=%d stdout=%s stderr=%s", tc.zone, tc.period, code, stdout.String(), stderr.String())
		}
	}
}

func TestUsageHelpDescribesNativeSelectionAndPresentation(t *testing.T) {
	help := runSuccessfully(t, "usage", "--help")
	for _, want := range []string{"Turns by period and Reported model", "Protocol selection: all, messages, responses", "day, week, month, year", "current month's first day", "next month's first day", "representative Windows CLDR mapping", "exact territory then 001", "dynamic-timezone API failure", "empty/custom/unmapped key", "disabled DST", "missing default", "unloadable mapping requires explicit", "exact non-empty UTF-8 Reported model", "Protocol and Transport mix, native counts and Pricing model resolutions", "original validated JSON plus newline"} {
		if !strings.Contains(help, want) {
			t.Errorf("missing %q in usage help: %s", want, help)
		}
	}
	if strings.Contains(help, "explicit openai required") || strings.Contains(help, "no local discovery") || strings.Contains(help, "explicit named timezone)") || strings.Contains(help, "not yet supported") {
		t.Fatal("obsolete rollout restriction")
	}
}

func TestUsageHelpAndOperandsRemainSideEffectFree(t *testing.T) {
	help := runSuccessfully(t, "serve", "--help")
	if !strings.Contains(help, "unauthenticated reports on --addr") {
		t.Error("meter help does not disclose unauthenticated report exposure")
	}
	for _, args := range [][]string{{"usage", "--help"}, {"help", "usage"}} {
		var out, stderr bytes.Buffer
		env := func(key string) (string, bool) {
			if key == "COPILOTD_CONFIG" {
				return "/missing/config/never-open", true
			}
			return "", false
		}
		if code := run(args, env, &out, &stderr); code != 0 {
			t.Fatalf("help exit=%d stderr=%s", code, stderr.String())
		}
		if !strings.Contains(out.String(), "--endpoint") || strings.Contains(out.String(), "--apikey") {
			t.Fatalf("usage help: %s", out.String())
		}
	}
	var out, stderr bytes.Buffer
	if code := run([]string{"usage", "operand"}, noEnv(), &out, &stderr); code != 1 || !strings.Contains(stderr.String(), "unexpected operand") {
		t.Fatalf("operand exit=%d stderr=%s", code, stderr.String())
	}
}
