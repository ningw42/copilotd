package sqlitestore_test

import (
	"context"
	"database/sql"
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usage/pricing"
	"github.com/ningw42/copilotd/internal/usage/report"
	"github.com/ningw42/copilotd/internal/usage/reporttest"
	"github.com/ningw42/copilotd/internal/usage/sqlitestore"
)

func assertPricedTurn(t *testing.T, got report.Cost, want string) {
	t.Helper()
	if got.Amount == nil || got.Amount.String() != want || got.PricedTurns != 1 || got.Unpriced != (report.UnpricedCoverage{}) {
		t.Fatalf("cost = %+v, want one priced Turn at %s", got, want)
	}
}

func allocatedBytes(t *testing.T, query func(*testing.T)) uint64 {
	t.Helper()
	query(t) // Warm the driver and source before measuring the real read path.
	least := ^uint64(0)
	for range 3 {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		query(t)
		runtime.ReadMemStats(&after)
		least = min(least, after.TotalAlloc-before.TotalAlloc)
	}
	return least
}

func TestHistoryReaderBoundsModelTransfer(t *testing.T) {
	row := turn("2026-09-01T12:00:00Z", "kept", usage.ResponsesUsage{InputTokens: 1})
	reader := sqlitestore.NewReader(stored(t, row))
	scan := report.HistoryScan{StartMS: row.At.UnixMilli(), EndMS: row.At.UnixMilli() + 1}
	measure := func(want error) uint64 {
		return allocatedBytes(t, func(t *testing.T) {
			err := reader.Scan(t.Context(), scan, func(report.StoredTurn) error { return nil })
			if !errors.Is(err, want) {
				t.Fatalf("Scan error = %v, want %v", err, want)
			}
		})
	}
	baseline := measure(nil)
	oversized := row
	oversized.Model += "\x00" + strings.Repeat("x", report.MaxModelBytes)
	reader = sqlitestore.NewReader(stored(t, row, oversized))
	unfiltered := measure(report.ErrRowTooLarge)
	scan.Model = &row.Model
	filtered := measure(nil)
	if max(filtered, unfiltered) > baseline+(256<<10) {
		t.Fatalf("oversized model crossed into Go: baseline=%d filtered=%d unfiltered=%d", baseline, filtered, unfiltered)
	}
}

func TestHistoryReaderRejectsInvalidTransport(t *testing.T) {
	row := turn("2026-09-01T12:00:00Z", "kept", usage.ResponsesUsage{})
	path := stored(t, row)
	scan := report.HistoryScan{EndMS: row.At.UnixMilli() + 1}
	check := func(reader report.HistoryReader) {
		t.Helper()
		err := reader.Scan(t.Context(), scan, func(report.StoredTurn) error { t.Fatal("visited invalid transport"); return nil })
		if !errors.Is(err, report.ErrHistoryUnavailable) {
			t.Fatalf("invalid transport error = %v", err)
		}
	}
	// A view can present malformed values the v3 STRICT table won't accept.
	db := openExternal(t, sqlitestore.LiteralFileURL(path).String())
	if _, err := db.Exec(`ALTER TABLE openai_turn RENAME TO stored_openai_turn;
		CREATE VIEW openai_turn AS SELECT at_ms,model,requested_model,service_tier,
		input_tokens,output_tokens,cached_tokens,cache_write_tokens,reasoning_tokens,total_tokens,
		CAST(transport AS BLOB) AS transport FROM stored_openai_turn`); err != nil {
		t.Fatal(err)
	}
	check(sqlitestore.NewReader(path))
	if _, err := db.Exec(`DROP VIEW openai_turn; ALTER TABLE stored_openai_turn RENAME TO openai_turn;
		PRAGMA ignore_check_constraints=ON; UPDATE openai_turn SET transport=printf('%.*c',65,'t')`); err != nil {
		t.Fatal(err)
	}
	check(sqlitestore.NewReader(path))
	row.Transport = usage.Transport(strings.Repeat("t", 65))
	check(reporttest.History(row))
}

func TestQueryBoundsUnrecognizedOpenAIServiceTierBeforeLookup(t *testing.T) {
	source := reporttest.Prices(t, `{"gpt-long":{"id":"gpt-long","cost":{
		"input":1,"output":2,"tiers":[{"input":2,"output":3,"tier":{"type":"context","size":100}}]
	},"experimental":{"modes":{"fast":{"cost":{"input":2,"output":4}}}}}}`, pricing.SnapshotStatus{Source: "fetched", Version: "sha256:bounded-tier"})
	storedTurn := turn("2026-09-01T12:00:00Z", "gpt-long", usage.OpenAIUsage{
		InputTokens: 150, OutputTokens: 10, CachedTokens: ptr(0), CacheWriteTokens: ptr(0),
	})
	path := stored(t, storedTurn)
	writer, err := sql.Open("sqlite", sqlitestore.LiteralFileURL(path).String())
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	reader := report.New(sqlitestore.NewReader(path), source)
	query := func(t *testing.T) {
		t.Helper()
		got, err := reader.Query(context.Background(), selection())
		if err != nil {
			t.Fatal(err)
		}
		assertPricedTurn(t, got.OpenAI.Total.Cost, "0.00033")
	}
	allocationBytes := func(t *testing.T, tier string) uint64 {
		t.Helper()
		if _, err := writer.Exec("UPDATE openai_turn SET service_tier=?", tier); err != nil {
			t.Fatal(err)
		}
		least := allocatedBytes(t, query)
		var storedTier string
		if err := writer.QueryRow("SELECT service_tier FROM openai_turn").Scan(&storedTier); err != nil || storedTier != tier {
			t.Fatalf("report changed exact stored tier: bytes=%d, want=%d, error=%v", len(storedTier), len(tier), err)
		}
		return least
	}
	baseline := allocationBytes(t, "unknown")
	for _, tc := range []struct{ name, tier string }{
		{"overlong text", strings.Repeat("x", 1<<20)},
		{"embedded NUL before overlong tail", "fast\x00" + strings.Repeat("x", 1<<20)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			allocated := allocationBytes(t, tc.tier)
			t.Logf("actual Query allocated bytes: short=%d, %s=%d", baseline, tc.name, allocated)
			// This is Go allocation-volume evidence, not a peak-native-memory
			// bound. The pinned driver's raw TEXT transfer alone allocates at
			// least the 1 MiB string. A generous 256 KiB noise allowance still
			// detects moving the guard to Go or using NUL-sensitive length().
			if allocated > baseline+(256<<10) {
				t.Fatalf("actual Query materialized oversized tier: short=%d bytes, overlong=%d bytes", baseline, allocated)
			}
		})
	}
}

func TestQueryIgnoresNonTextOpenAIServiceTierCandidate(t *testing.T) {
	source := reporttest.Prices(t, `{"gpt-typed":{"id":"gpt-typed","cost":{"input":1,"output":2},"experimental":{"modes":{"fast":{"cost":{"input":2,"output":4}}}}}}`, pricing.SnapshotStatus{Source: "fetched", Version: "sha256:synthetic-nontext-tier"})
	tier := "priority"
	storedTurn := turn("2026-09-01T12:00:00Z", "gpt-typed", usage.OpenAIUsage{InputTokens: 50, OutputTokens: 10, CachedTokens: ptr(0), CacheWriteTokens: ptr(0)})
	storedTurn.Evidence.ServiceTier = &tier
	path := stored(t, storedTurn)
	db, err := sql.Open("sqlite", sqlitestore.LiteralFileURL(path).String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Synthetic unexpected metadata: the writer's STRICT table cannot store a
	// BLOB tier. A view over that real v3 history presents one without changing
	// native values or inventing a reader hook. sql.NullString would accept its
	// bytes as "priority", so losing the production typeof guard misprices it.
	if _, err := db.Exec(`ALTER TABLE openai_turn RENAME TO stored_openai_turn;
		CREATE VIEW openai_turn AS SELECT at_ms,model,requested_model,transport,
		input_tokens,output_tokens,cached_tokens,cache_write_tokens,reasoning_tokens,total_tokens,
		CAST(service_tier AS BLOB) AS service_tier FROM stored_openai_turn`); err != nil {
		t.Fatal(err)
	}
	reader := report.New(sqlitestore.NewReader(path), source)
	got, err := reader.Query(context.Background(), selection())
	if err != nil {
		t.Fatal(err)
	}
	assertPricedTurn(t, got.OpenAI.Total.Cost, "0.00007")
}
