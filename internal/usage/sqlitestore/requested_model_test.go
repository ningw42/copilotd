package sqlitestore_test

import (
	"database/sql"
	"io"
	"testing"
	"time"

	"github.com/ningw42/copilotd/internal/usage"
)

func TestStoreRoundTripsNullableRequestedModelInBothProtocols(t *testing.T) {
	path, store := openStore(t, io.Discard)
	empty, exact := "", "  GPT.Alias\t雪\n  "
	for _, requested := range []*string{nil, &empty, &exact} {
		for spec := range usage.Protocols() {
			values := make([]*int64, spec.CountLen())
			for i, c := range spec.Counts() {
				if c.Required {
					values[i] = ptr(0)
				}
			}
			native, err := spec.Decode(values)
			if err != nil {
				t.Fatal(err)
			}
			store.Record(usage.Turn{
				At: time.UnixMilli(1), RequestID: "reused", CompletionID: "reused",
				Model: "reported", RequestedModel: requested, Transport: usage.TransportBuffered, Usage: native,
			})
		}
	}
	if report := closeStore(t, store); report.FinalFlushLosses != 0 || !report.DriverCleanupCompleted {
		t.Fatal(report)
	}
	db := openExternal(t, path)
	for spec := range usage.Protocols() {
		protocol := spec.Protocol()
		rows, err := db.Query("SELECT model, requested_model FROM turn WHERE protocol=? ORDER BY id", protocol)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for _, want := range []sql.NullString{{}, {String: "", Valid: true}, {String: "  GPT.Alias\t雪\n  ", Valid: true}} {
			if !rows.Next() {
				t.Fatalf("%s: missing row: %v", protocol, rows.Err())
			}
			var model string
			var requested sql.NullString
			if err := rows.Scan(&model, &requested); err != nil {
				t.Fatal(err)
			}
			if model != "reported" || requested != want {
				t.Errorf("%s model/requested = %q/%+v, want reported/%+v", protocol, model, requested, want)
			}
		}
		if rows.Next() || rows.Err() != nil {
			t.Fatalf("%s: unexpected extra row or error: %v", protocol, rows.Err())
		}
	}
}
