package sqlitestore_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/reporttest"
	"github.com/ningw42/copilotd/internal/usage/sqlitestore"
)

type openHistory func(*testing.T, ...usage.Turn) report.HistoryReader

func TestHistoryReaderContract(t *testing.T) {
	t.Run("oversized model and transport", func(t *testing.T) {
		row := usage.Turn{At: time.UnixMilli(10), Model: strings.Repeat("m", report.MaxModelBytes+1), Transport: usage.TransportSSE, Usage: usage.MessagesUsage{}}
		path := stored(t, row)
		// v4 rejects this Transport at write time; simulate damaged history.
		row.Transport = usage.Transport(strings.Repeat("t", report.MaxTransportBytes+1))
		mutateHistory(t, path, "PRAGMA ignore_check_constraints=ON; UPDATE turn SET transport=?", row.Transport)
		for name, reader := range map[string]report.HistoryReader{"sqlite": sqlitestore.NewReader(path), "memory": reporttest.History(row)} {
			err := reader.Scan(t.Context(), report.HistoryScan{EndMS: 11}, func(report.StoredTurn) error { t.Fatal("visited invalid row"); return nil })
			if !errors.Is(err, report.ErrRowTooLarge) || errors.Is(err, report.ErrHistoryUnavailable) {
				t.Errorf("%s: got %v, want only ErrRowTooLarge", name, err)
			}
		}
	})
	for name, open := range map[string]openHistory{
		"sqlite": func(t *testing.T, turns ...usage.Turn) report.HistoryReader {
			return sqlitestore.NewReader(stored(t, turns...))
		},
		"memory": func(_ *testing.T, turns ...usage.Turn) report.HistoryReader { return reporttest.History(turns...) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Run("stream", func(t *testing.T) { checkHistoryStream(t, open) })
			reader := open(t)
			huge := strings.Repeat("m", report.MaxModelBytes+1)
			rejectScan(t, reader, report.HistoryScan{StartMS: 10, EndMS: 13, Protocol: "unknown"}, report.ErrHistoryUnavailable)
			rejectScan(t, reader, report.HistoryScan{StartMS: 10, EndMS: 13, Model: &huge}, report.ErrRowTooLarge)
		})
	}
	t.Run("filter before decoding", func(t *testing.T) {
		row := usage.Turn{At: time.UnixMilli(10), Transport: usage.TransportSSE, Usage: usage.ResponsesUsage{}}
		path := stored(t, row)
		// Neither adapter can decode this row. A disjoint Protocol filter
		// must still allow a scan over the same time range.
		mutateHistory(t, path, "UPDATE turn SET format_version=99")
		type unsupported struct{ usage.ResponsesUsage }
		row.Usage = unsupported{}
		for _, reader := range []report.HistoryReader{sqlitestore.NewReader(path), reporttest.History(row)} {
			rejectScan(t, reader, report.HistoryScan{EndMS: 11}, report.ErrHistoryUnavailable)
			err := reader.Scan(t.Context(), report.HistoryScan{EndMS: 11, Protocol: usage.ProtocolMessages}, func(report.StoredTurn) error {
				t.Fatal("visited filtered row")
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}
	})
	t.Run("unsupported transport", func(t *testing.T) {
		row := usage.Turn{At: time.UnixMilli(10), Model: "m", Transport: usage.TransportSSE, Usage: usage.MessagesUsage{}}
		path := stored(t, row)
		row.Transport = usage.TransportWebSocket
		mutateHistory(t, path, "UPDATE turn SET transport=?", row.Transport)
		for _, reader := range []report.HistoryReader{sqlitestore.NewReader(path), reporttest.History(row)} {
			rejectScan(t, reader, report.HistoryScan{EndMS: 11}, report.ErrHistoryUnavailable)
		}
	})
	t.Run("damaged rows", checkHistoryErrors)
}

func checkHistoryStream(t *testing.T, open openHistory) {
	tier := "priority"
	first := usage.Turn{At: time.UnixMilli(10), Transport: usage.TransportWebSocket, Model: "m\x00a", Usage: usage.ResponsesUsage{InputTokens: 2, CachedTokens: ptr(0)}, Evidence: usage.Evidence{ServiceTier: &tier}}
	middle := usage.Turn{At: time.UnixMilli(11), Transport: usage.TransportSSE, Evidence: usage.Evidence{ServiceTier: &tier}, Model: "m\x00a", Usage: usage.MessagesUsage{OutputTokens: 3}}
	last := usage.Turn{At: time.UnixMilli(12), Transport: usage.TransportBuffered, Model: "m\x00A", Usage: usage.ResponsesUsage{InputTokens: 4, CachedTokens: ptr(1)}}
	overlong := "fast\x00" + strings.Repeat("x", 64)
	last.Evidence.ServiceTier = &overlong
	before, after := first, middle
	before.At, after.At = time.UnixMilli(9), time.UnixMilli(13)
	reader := open(t, last, before, middle, after, first)
	scan := report.HistoryScan{StartMS: 10, EndMS: 13}
	want := []report.StoredTurn{
		{AtMS: 10, Transport: first.Transport, Model: "m\x00a", Usage: first.Usage, Evidence: first.Evidence},
		{AtMS: 11, Transport: middle.Transport, Model: "m\x00a", Usage: middle.Usage},
		{AtMS: 12, Transport: last.Transport, Model: "m\x00A", Usage: last.Usage},
	}
	check := func(s report.HistoryScan, want []report.StoredTurn) {
		t.Helper()
		var got []report.StoredTurn
		err := reader.Scan(t.Context(), s, func(turn report.StoredTurn) error {
			got = append(got, turn)
			return nil
		})
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("scan %+v = %#v, %v; want %#v", s, got, err, want)
		}
	}
	check(scan, want)
	scan.Model = &first.Model
	check(scan, want[:2])
	scan.Protocol = usage.ProtocolResponses
	check(scan, want[:1])
	scan.Protocol = usage.ProtocolMessages
	check(scan, want[1:2])

	scan = report.HistoryScan{StartMS: 10, EndMS: 13}
	expired, release := context.WithDeadline(t.Context(), time.Unix(0, 0))
	defer release()
	err := reader.Scan(expired, scan, func(report.StoredTurn) error { t.Fatal("visited after deadline"); return nil })
	if err != context.DeadlineExceeded || errors.Is(err, report.ErrHistoryUnavailable) {
		t.Fatalf("expired deadline: %v", err)
	}
	stop := errors.New("stop aggregating")
	visits := 0
	err = reader.Scan(t.Context(), scan, func(report.StoredTurn) error { visits++; return stop })
	if !errors.Is(err, stop) || visits != 1 {
		t.Fatalf("visitor failure: %d visits, %v", visits, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	visits = 0
	for range 2 { // Mid-scan, then already canceled.
		err := reader.Scan(ctx, scan, func(report.StoredTurn) error { visits++; cancel(); return nil })
		if err != context.Canceled || errors.Is(err, report.ErrHistoryUnavailable) || visits != 1 {
			t.Fatalf("canceled: %d total visits, %v", visits, err)
		}
	}
	check(scan, want)

	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	err = reader.Scan(ctx, scan, func(report.StoredTurn) error { cancel(); return stop })
	if !errors.Is(err, context.Canceled) || !errors.Is(err, stop) || errors.Is(err, report.ErrHistoryUnavailable) {
		t.Fatalf("simultaneous cancellation and visitor failure: %v", err)
	}
}

func rejectScan(t *testing.T, reader report.HistoryReader, scan report.HistoryScan, want error) {
	t.Helper()
	err := reader.Scan(t.Context(), scan, func(report.StoredTurn) error { t.Fatal("visited invalid row"); return nil })
	if !errors.Is(err, want) {
		t.Fatalf("scan error = %v, want %v", err, want)
	}
}

func checkHistoryErrors(t *testing.T) {
	for _, tc := range []struct {
		name, model string
		count       int64
		want        error
		code        report.Code
	}{
		{"oversized", strings.Repeat("m", report.MaxModelBytes+1), 0, report.ErrRowTooLarge, report.TooLarge},
		{"invalid UTF-8", "\xff", 0, report.ErrHistoryUnavailable, report.Unavailable},
		{"negative count", "m", -1, report.ErrHistoryUnavailable, report.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := usage.Turn{At: time.UnixMilli(10), Transport: usage.TransportBuffered, Model: "valid", Usage: usage.ResponsesUsage{}}
			bad := usage.Turn{At: time.UnixMilli(11), Transport: usage.TransportSSE, Usage: usage.MessagesUsage{}}
			path := stored(t, first, bad)
			mutateHistory(t, path, "UPDATE turn SET model=?,native_usage=json_set(native_usage,'$.thinking_tokens',?) WHERE at_ms=11", tc.model, tc.count)
			bad.Model = tc.model
			bad.Usage = usage.MessagesUsage{ThinkingTokens: ptr(tc.count)}
			for name, reader := range map[string]report.HistoryReader{"sqlite": sqlitestore.NewReader(path), "memory": reporttest.History(first, bad)} {
				t.Run(name, func(t *testing.T) {
					scan := report.HistoryScan{StartMS: 10, EndMS: 13}
					limited := scan
					limited.MaxRows = 1
					var failure *report.Error
					err := reader.Scan(t.Context(), limited, func(report.StoredTurn) error { return nil })
					if !errors.As(err, &failure) || failure.Code != report.TooLarge {
						t.Fatalf("over-budget row: %v", err)
					}
					scan.StartMS = 11
					rejectScan(t, reader, scan, tc.want)
					other := "unrelated"
					filtered := scan
					filtered.Model = &other
					if err := reader.Scan(t.Context(), filtered, func(report.StoredTurn) error { t.Fatal("visited unrelated row"); return nil }); err != nil {
						t.Fatalf("unselected bad row invalidated scan: %v", err)
					}
					q := report.Query{Since: "1970-01-01", Until: "1970-01-02", Timezone: "UTC"}
					got, err := report.New(reader, reporttest.EmptyPrices(t)).Query(t.Context(), q)
					if !errors.As(err, &failure) || failure.Code != tc.code || !reflect.DeepEqual(got, report.Report{}) {
						t.Fatalf("Query = %+v, %v; want no report and %s", got, err, tc.code)
					}
				})
			}
		})
	}
}

func TestHistoryReaderEvidenceBoundary(t *testing.T) {
	// Responses v1 has 19 bytes of envelope including quotes. A NUL takes
	// six bytes when escaped, so raw tier length alone cannot model the guard.
	for _, tc := range []struct {
		name, tier string
		keep       bool
	}{
		{"at limit", strings.Repeat("x", 45), true},
		{"past limit", strings.Repeat("x", 46), false},
		{"escaped at limit", strings.Repeat("x", 39) + "\x00", true},
		{"escaped past limit", strings.Repeat("x", 40) + "\x00", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := usage.Turn{At: time.UnixMilli(1), Transport: usage.TransportSSE, Usage: usage.ResponsesUsage{}, Evidence: usage.Evidence{ServiceTier: &tc.tier}}
			for name, reader := range map[string]report.HistoryReader{"sqlite": sqlitestore.NewReader(stored(t, row)), "memory": reporttest.History(row)} {
				var got []usage.Evidence
				err := reader.Scan(t.Context(), report.HistoryScan{EndMS: 2}, func(turn report.StoredTurn) error { got = append(got, turn.Evidence); return nil })
				var want usage.Evidence
				if tc.keep {
					want = row.Evidence
				}
				if err != nil || !reflect.DeepEqual(got, []usage.Evidence{want}) {
					t.Errorf("%s evidence=%v err=%v, want %v", name, got, err, want)
				}
			}
		})
	}
	row := usage.Turn{At: time.UnixMilli(1), Transport: usage.TransportSSE, Usage: usage.ResponsesUsage{}}
	path := stored(t, row)
	row.Evidence.ServiceTier = textPtr("\xff")
	mutateHistory(t, path, "PRAGMA ignore_check_constraints=ON; UPDATE turn SET evidence=?", `{"service_tier":"`+*row.Evidence.ServiceTier+`"}`)
	for _, reader := range []report.HistoryReader{sqlitestore.NewReader(path), reporttest.History(row)} {
		rejectScan(t, reader, report.HistoryScan{EndMS: 2}, report.ErrHistoryUnavailable)
	}
}

func TestHistoryReaderRejectsIndexOnAnotherTable(t *testing.T) {
	path := stored(t, usage.Turn{At: time.UnixMilli(1), Transport: usage.TransportSSE, Usage: usage.MessagesUsage{}})
	mutateHistory(t, path, `DROP INDEX turn_at; CREATE TABLE other(at_ms INTEGER); CREATE INDEX turn_at ON other(at_ms)`)
	err := sqlitestore.NewReader(path).Scan(t.Context(), report.HistoryScan{EndMS: 2}, func(report.StoredTurn) error { t.Fatal("visited unindexed history"); return nil })
	if !errors.Is(err, report.ErrHistoryUnavailable) {
		t.Fatalf("Scan=%v, want unavailable", err)
	}
}

func TestHistoryReaderRejectsInvalidV4Rows(t *testing.T) {
	path := stored(t, usage.Turn{At: time.UnixMilli(1), Transport: usage.TransportSSE, Usage: usage.ResponsesUsage{}})
	reader := sqlitestore.NewReader(path)
	scan := report.HistoryScan{EndMS: 2}
	check := func(want error) {
		t.Helper()
		err := reader.Scan(t.Context(), scan, func(report.StoredTurn) error { t.Fatal("visited invalid Turn"); return nil })
		if !errors.Is(err, want) {
			t.Fatalf("Scan=%v, want %v", err, want)
		}
	}
	for _, raw := range []string{
		`{}`, `{"input_tokens":0}`, `{"output_tokens":0}`,
		`{"input_tokens":0,"output_tokens":0,"unknown":0}`,
		`{"input_tokens":0,"output_tokens":1,"output_\u0074okens":2}`,
		`{"input_tokens":0,"output_tokens":1,"cached_tokens":null}`,
		`{"input_tokens":0,"output_tokens":1}{}`, "{\"\xff\":0}",
	} {
		t.Run(raw, func(t *testing.T) {
			mutateHistory(t, path, "PRAGMA ignore_check_constraints=ON; UPDATE turn SET native_usage=?", raw)
			check(report.ErrHistoryUnavailable)
		})
	}
	for _, number := range []string{"-1", "-0", "1.0", "1e0", `"0"`, "9223372036854775808", "true", "[]"} {
		t.Run(number, func(t *testing.T) {
			mutateHistory(t, path, "UPDATE turn SET native_usage=?", `{"input_tokens":`+number+`,"output_tokens":1}`)
			check(report.ErrHistoryUnavailable)
		})
	}
	for _, change := range []string{"protocol='future'", "format_version=2", "transport='websocket',protocol='messages'", "evidence='{}'", `evidence='{"service_tier":5}'`, `evidence='{"service_tier":"fast","service_tier":""}'`} {
		t.Run(change, func(t *testing.T) {
			mutateHistory(t, path, `UPDATE turn SET protocol='responses',format_version=1,transport='sse',native_usage='{"input_tokens":0,"output_tokens":1}',evidence=NULL; UPDATE turn SET `+change)
			check(report.ErrHistoryUnavailable)
		})
	}
}

func TestHistoryReaderBoundsNativeTransfer(t *testing.T) {
	path := stored(t, usage.Turn{At: time.UnixMilli(1), Transport: usage.TransportSSE, Usage: usage.MessagesUsage{}})
	reader := sqlitestore.NewReader(path)
	measure := func(want error) uint64 {
		return allocatedBytes(t, func(t *testing.T) {
			err := reader.Scan(t.Context(), report.HistoryScan{EndMS: 2}, func(report.StoredTurn) error { return nil })
			if !errors.Is(err, want) {
				t.Fatalf("Scan=%v, want %v", err, want)
			}
		})
	}
	short := measure(nil)
	mutateHistory(t, path, "PRAGMA ignore_check_constraints=ON; UPDATE turn SET native_usage=?", "{}\x00"+strings.Repeat("x", 1<<20))
	if got := measure(report.ErrRowTooLarge); got > short+256<<10 {
		t.Fatalf("oversized native_usage crossed into Go: %d vs %d", got, short)
	}
}
