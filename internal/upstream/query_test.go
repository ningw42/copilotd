package upstream

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/ningw42/copilotd/internal/apierror"
	"github.com/ningw42/copilotd/internal/endpoint"
)

func TestCheckQueryOnlyRestrictsGoogleParameterNames(t *testing.T) {
	for _, raw := range []string{"", "alt=sse"} {
		if allocs := testing.AllocsPerRun(100, func() {
			if failure := CheckQuery(endpoint.RouteGoogleInteractions, raw); failure != nil {
				t.Fatal(failure)
			}
		}); allocs != 0 {
			t.Errorf("query %q: %v allocations, want zero", raw, allocs)
		}
	}
	if failure := CheckQuery(endpoint.RouteGoogleInteractions, "monkey=key;keys=%zz&%61lt=sse&k+y=1"); failure != nil {
		t.Errorf("unrelated names or malformed value rejected: %+v", failure)
	}
	if failure := CheckQuery(endpoint.RouteOpenAIResponses, "key=value&%zz"); failure != nil {
		t.Errorf("non-Google query rejected: %+v", failure)
	}
}

func TestCheckQueryReturnsSanitizedFailure(t *testing.T) {
	failure := CheckQuery(endpoint.RouteGoogleInteractions, "alt=sse&%6bey=secret")
	const want = "invalid query parameters for /interactions"
	if failure == nil || failure.Kind != apierror.InvalidRequest || failure.ClientGone ||
		failure.Message != want || failure.Err == nil || failure.Err.Error() != want {
		t.Fatalf("CheckQuery failure = %+v, want a sanitized InvalidRequest", failure)
	}
}

func TestPrepareKeepsCancelledQueryRejectionSilent(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	provider := &executionCountingProvider{}
	caller := New(provider, 0, 0, 0, slog.New(slog.DiscardHandler))
	_, failure := caller.Prepare(ctx, Call{Method: http.MethodPost, Route: endpoint.RouteGoogleInteractions, Query: "key=secret"})
	if provider.calls != 0 || failure == nil || !failure.ClientGone {
		t.Fatalf("Current calls = %d, failure = %+v; want silent client departure", provider.calls, failure)
	}
}

func TestPrepareRejectsGoogleQueryBeforeCredentialAcquisition(t *testing.T) {
	for _, raw := range []string{
		"key", "KEY=", "key=secret", "alt=sse&Key=secret&key=other", "a=b;kEy=secret",
		"%6bey=secret", "x=1&&%4B%45%59=secret", "key%zz=secret", "a=b;%1=secret", "%=secret",
	} {
		t.Run(raw, func(t *testing.T) {
			var logs bytes.Buffer
			provider := &executionCountingProvider{}
			caller := New(provider, 0, 0, 0, slog.New(slog.NewTextHandler(&logs, nil)))
			req, failure := caller.Prepare(t.Context(), Call{Method: http.MethodPost, Route: endpoint.RouteGoogleInteractions, Query: raw})
			if provider.calls != 0 || req != nil || failure == nil || failure.Kind != apierror.InvalidRequest || failure.ClientGone {
				t.Fatalf("Current calls = %d, request = %v, failure = %+v; want only InvalidRequest", provider.calls, req, failure)
			}
			const want = "invalid query parameters for /interactions"
			if failure.Message != want || failure.Err == nil || failure.Err.Error() != want || strings.Contains(logs.String(), "secret") || strings.Contains(logs.String(), raw) {
				t.Errorf("unsanitized failure: %+v, logs: %s", failure, logs.String())
			}
		})
	}
}
