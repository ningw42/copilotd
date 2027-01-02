package usage_test

import (
	"math"
	"reflect"
	"testing"

	"github.com/ningw42/copilotd/internal/usage"
)

func TestAccountMessagesKeepsOrdinaryInputWithoutCompleteEvidence(t *testing.T) {
	native := usage.MessagesUsage{
		InputTokens: 7, OutputTokens: 5, CacheReadInputTokens: pointer(4),
		Ephemeral5mInputTokens: pointer(3), Ephemeral1hInputTokens: pointer(2), ThinkingTokens: pointer(1),
	}
	want := usage.Accounting{InputBasis: usage.InputExclusive, OrdinaryInput: pointer(7), Output: 5, CacheRead: pointer(4)}
	if got := usage.Account(native, usage.Evidence{}); !reflect.DeepEqual(got, want) {
		t.Fatalf("missing creation count: %+v, want %+v", got, want)
	}
	native.CacheCreationInputTokens = pointer(0)
	want.CacheWrite = pointer(0)
	want.CompleteInput, want.CompleteInputInt64 = new(uint64(11)), pointer(11)
	if got := usage.Account(native, usage.Evidence{}); !reflect.DeepEqual(got, want) {
		t.Fatalf("explicit zero creation: %+v, want %+v", got, want)
	}
}

func TestAccountMessagesIgnoresCacheTTLSubdivisions(t *testing.T) {
	for _, tc := range []struct {
		name         string
		creation     *int64
		complete     *int64
		inconsistent bool
	}{
		{"positive", pointer(2000), pointer(8012), false},
		{"zero", pointer(0), pointer(6012), false},
		{"missing", nil, nil, false},
		{"negative", pointer(-1), nil, true},
	} {
		want := usage.Accounting{
			OrdinaryInput: pointer(12), Output: 9, CacheRead: pointer(6000), CacheWrite: tc.creation,
			InputBasis: usage.InputExclusive, CompleteInputInt64: tc.complete, InconsistentUsage: tc.inconsistent,
		}
		if tc.complete != nil {
			want.CompleteInput = new(uint64(*tc.complete))
		}
		for _, ttl := range []struct {
			name                 string
			fiveMinutes, oneHour *int64
		}{
			{"absent", nil, nil},
			{"matching positive aggregate", pointer(750), pointer(1250)},
			{"partial", pointer(750), nil},
			{"excessive", pointer(3000), pointer(4000)},
			{"negative", pointer(-1), pointer(-1)},
		} {
			t.Run(tc.name+"/"+ttl.name, func(t *testing.T) {
				native := usage.MessagesUsage{
					InputTokens: 12, OutputTokens: 9, CacheReadInputTokens: pointer(6000), CacheCreationInputTokens: tc.creation,
					Ephemeral5mInputTokens: ttl.fiveMinutes, Ephemeral1hInputTokens: ttl.oneHour,
				}
				if got := usage.Account(native, usage.Evidence{}); !reflect.DeepEqual(got, want) {
					t.Fatalf("accounting = %+v, want %+v", got, want)
				}
			})
		}
	}
}

func TestAccountMessagesDistinguishesReportAndContextOverflow(t *testing.T) {
	native := usage.MessagesUsage{InputTokens: math.MaxInt64, CacheReadInputTokens: pointer(math.MaxInt64), CacheCreationInputTokens: pointer(1)}
	got := usage.Account(native, usage.Evidence{})
	if !got.CompleteInputOverflow || got.InconsistentUsage || got.CompleteInput == nil || *got.CompleteInput != math.MaxUint64 || got.CompleteInputInt64 != nil {
		t.Fatalf("valid unsigned context, not representable for reporting: %+v", got)
	}
	native.CacheCreationInputTokens = pointer(2)
	got = usage.Account(native, usage.Evidence{})
	if !got.CompleteInputOverflow || !got.InconsistentUsage || got.CompleteInput != nil || got.CompleteInputInt64 != nil {
		t.Fatalf("overflowing complete input: %+v", got)
	}
}

func TestAccountResponsesKeepsCompleteInputWithoutOrdinaryInput(t *testing.T) {
	native := usage.ResponsesUsage{
		InputTokens: 12, OutputTokens: 5, CachedTokens: pointer(4),
		ReasoningTokens: pointer(3), TotalTokens: pointer(30),
	}
	want := usage.Accounting{InputBasis: usage.InputInclusive, CompleteInput: new(uint64(12)), CompleteInputInt64: pointer(12), Output: 5, CacheRead: pointer(4)}
	if got := usage.Account(native, usage.Evidence{}); !reflect.DeepEqual(got, want) {
		t.Fatalf("missing write count: %+v, want %+v", got, want)
	}
	native.CacheWriteTokens = pointer(0)
	want.CacheWrite, want.OrdinaryInput = pointer(0), pointer(8)
	if got := usage.Account(native, usage.Evidence{}); !reflect.DeepEqual(got, want) {
		t.Fatalf("explicit zero write: %+v, want %+v", got, want)
	}
}

func TestAccountResponsesRejectsImpossibleCacheSubsets(t *testing.T) {
	for _, tc := range []struct{ input, read, write int64 }{
		{1, 2, 0}, {1, 0, 2}, {10, 6, 5},
		{math.MaxInt64, math.MaxInt64, math.MaxInt64},
	} {
		native := usage.ResponsesUsage{InputTokens: tc.input, CachedTokens: pointer(tc.read), CacheWriteTokens: pointer(tc.write)}
		got := usage.Account(native, usage.Evidence{})
		if !got.InconsistentUsage || got.OrdinaryInput != nil || got.CompleteInput == nil || *got.CompleteInput != uint64(tc.input) {
			t.Fatalf("invalid cache subsets %+v: %+v", tc, got)
		}
	}
}

func TestInclusiveAccountRejectsImpossiblePartialCounts(t *testing.T) {
	for _, native := range []usage.Usage{
		usage.ResponsesUsage{InputTokens: 1, CachedTokens: pointer(2)},
		usage.ResponsesUsage{InputTokens: 1, CacheWriteTokens: pointer(2)},
		usage.ResponsesUsage{InputTokens: 1, CachedTokens: pointer(-1)},
		usage.ResponsesUsage{InputTokens: 1, OutputTokens: -1, CachedTokens: pointer(0), CacheWriteTokens: pointer(0)},
	} {
		got := native.Account()
		if !got.InconsistentUsage || got.OrdinaryInput != nil || got.CompleteInput == nil || *got.CompleteInput != 1 {
			t.Fatalf("invalid counts %+v: %+v", native, got)
		}
	}
}

func TestProtocolFollowsNativeUsage(t *testing.T) {
	turn := usage.Turn{Usage: usage.MessagesUsage{}}
	if got := turn.Usage.Protocol(); got != "messages" {
		t.Errorf("Messages Protocol = %q", got)
	}
	turn.Usage = usage.ResponsesUsage{}
	if got := turn.Usage.Protocol(); got != "responses" {
		t.Errorf("Responses Protocol = %q", got)
	}
}
