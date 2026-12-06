package audit

import (
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// A request's limits default when unset and are capped when too large.
func TestReadRequestLimits(t *testing.T) {
	for _, tc := range []struct {
		records, bytes         int64
		wantRecords, wantBytes int
	}{
		{0, 0, DefaultReadMaxRecords, DefaultReadMaxBytes},
		{-5, -5, DefaultReadMaxRecords, DefaultReadMaxBytes},
		{7, 4096, 7, 4096},
		{1 << 40, 1 << 40, MaxReadMaxRecords, MaxReadMaxBytes},
	} {
		ad := classad.New()
		ad.InsertAttr(ReadFromSeq, 5)
		ad.InsertAttr(ReadMaxRecords, tc.records)
		ad.InsertAttr(ReadMaxBytes, tc.bytes)
		r := readRequest(ad)
		if r.MaxRecords != tc.wantRecords || r.MaxBytes != tc.wantBytes || r.FromSeq != 5 || r.Follow {
			t.Errorf("limits %d, %d read as %+v", tc.records, tc.bytes, r)
		}
	}
	h := Header{StreamID: "s", OldestSeq: 3, HeadSeq: 9, RotationSeq: 2, Gap: true, GapFirstSeq: 1, GapLastSeq: 2}
	if got := headerFromAd(h.ad()); got != h {
		t.Errorf("header round trip %+v, want %+v", got, h)
	}
	refused := Header{Error: "too many"}
	if got := headerFromAd(refused.ad()); got != refused {
		t.Errorf("refusal round trip %+v", got)
	}
}
