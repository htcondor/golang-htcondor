package httpserver

import (
	"context"
	"testing"

	"github.com/htcondor/golang-htcondor/webapi/dbmirror"
	"github.com/htcondor/golang-htcondor/webapi/runtimeest"
)

// A dbrpc read's span reports the bytes that crossed the connection as
// dbrpc.response.bytes, and the rows the caller was handed as
// dbrpc.response.row_bytes. On the wire-row stream the two differ: the
// mirror sends attribute names once per stream and the client re-inlines
// them into every row, so the rows are larger than the response. A span
// that summed the rows would report the name table's saving as traffic.
func TestWireReadSpanCountsConnectionBytes(t *testing.T) {
	wireClient, _ := wireDiffMirror(t)
	rec := installSpanRecorder(t, true)

	served := 0
	if err := dbmirror.StreamEvaluatedWire(context.Background(), wireClient(), "history", "true",
		runtimeest.HistoryAttrs, 0, func([]byte) bool { served++; return true }); err != nil || served != wireDiffRecords {
		t.Fatalf("wire rows: %d served, err %v; want all %d", served, err, wireDiffRecords)
	}

	var found bool
	for _, s := range rec.Ended() {
		if s.Name() != "dbrpc.client QueryRawWireRefs" {
			continue
		}
		found = true
		bytes := attrOf(s, "dbrpc.response.bytes").AsInt64()
		rowBytes := attrOf(s, "dbrpc.response.row_bytes").AsInt64()
		frames := attrOf(s, "dbrpc.response.frames").AsInt64()
		if bytes <= 0 || frames <= 0 || rowBytes <= 0 {
			t.Fatalf("bytes %d, frames %d, row_bytes %d; want all positive", bytes, frames, rowBytes)
		}
		if bytes >= rowBytes {
			t.Errorf("dbrpc.response.bytes %d >= row_bytes %d: the response should be smaller than the "+
				"rows re-inlined from the stream's name table", bytes, rowBytes)
		}
	}
	if !found {
		t.Fatal("no dbrpc.client QueryRawWireRefs span")
	}
}

// A text read's span counts its response off the connection too: every
// row arrives in a frame, so the response is at least the rows' bytes.
func TestTextReadSpanCountsConnectionBytes(t *testing.T) {
	_, textClient := wireDiffMirror(t)
	rec := installSpanRecorder(t, true)

	rows := 0
	dbc := textClient()
	if err := tracedRead(context.Background(), "QueryRawProject", "history", runtimeest.HistoryAttrs,
		func(string) bool { rows++; return true },
		func(ctx context.Context, yield func(string) bool) error {
			return dbc.QueryRawProjectStream(ctx, "history", "true", runtimeest.HistoryAttrs, 0, yield)
		}); err != nil || rows != wireDiffRecords {
		t.Fatalf("text rows: %d, err %v; want %d", rows, err, wireDiffRecords)
	}

	spans := rec.Ended()
	if len(spans) != 1 {
		t.Fatalf("%d spans, want the one read", len(spans))
	}
	s := spans[0]
	bytes := attrOf(s, "dbrpc.response.bytes").AsInt64()
	rowBytes := attrOf(s, "dbrpc.response.row_bytes").AsInt64()
	if got := attrOf(s, "db.response.returned_rows").AsInt64(); got != wireDiffRecords {
		t.Errorf("returned_rows %d, want %d", got, wireDiffRecords)
	}
	if rowBytes <= 0 || bytes < rowBytes || attrOf(s, "dbrpc.response.frames").AsInt64() <= 0 {
		t.Errorf("bytes %d, row_bytes %d, frames %d: want frames counted and bytes >= row_bytes > 0",
			bytes, rowBytes, attrOf(s, "dbrpc.response.frames").AsInt64())
	}
}
