package issues

import (
	"fmt"
	"reflect"
	"sync"
	"testing"
)

// mixedCorpus is corpus with every third record a run failure and some
// records with no owner or no message, so both kinds and the overflow
// path are exercised.
func mixedCorpus(n int) []Record {
	recs := corpus(n, 40, 90)
	for i := range recs {
		switch {
		case i%3 == 0:
			recs[i].Kind = KindRunFailure
		case i%101 == 0:
			recs[i].Message = ""
		case i%37 == 0:
			recs[i].Owner = ""
		}
	}
	return recs
}

func renderOpts(g float64) RenderOptions {
	return RenderOptions{Granularity: g, LabelCode: HoldReasonLabel, Start: 1790000000, End: 1790086400, Buckets: 24}
}

// A set's sections render exactly what filing each kind's records into
// its own Clusterer one at a time does, at every granularity, with the
// same totals -- including a corpus large enough to be masked on several
// goroutines.
func TestSectionMatchesSequentialFiling(t *testing.T) {
	for _, n := range []int{0, 7, maskChunk*3 + 17} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			recs := mixedCorpus(n)
			set := &Set{Records: recs}
			for _, kind := range []string{KindHold, KindRunFailure} {
				want := NewClusterer()
				total, users := 0, map[string]bool{}
				for _, r := range recs {
					if r.Kind == kind {
						want.Add(r)
						total++
						if r.Owner != "" {
							users[r.Owner] = true
						}
					}
				}
				sec := set.Section(kind)
				if total == 0 {
					if sec != nil {
						t.Fatalf("%s: a section for no records", kind)
					}
					continue
				}
				if sec == nil {
					t.Fatalf("%s: no section for %d records", kind, total)
				}
				if sec.Total != total || sec.Users != len(users) {
					t.Errorf("%s: total %d users %d, want %d and %d", kind, sec.Total, sec.Users, total, len(users))
				}
				for _, g := range []float64{0, 0.3, 0.5, 0.9, 1} {
					if got, w := sec.Clusters(renderOpts(g)), want.Clusters(renderOpts(g)); !reflect.DeepEqual(got, w) {
						t.Errorf("%s at granularity %v: %d clusters, want %d", kind, g, len(got), len(w))
					}
				}
			}
		})
	}
}

// Sections are filed once and then shared: concurrent callers, as the
// cached set's viewers are, get the same section and may render it at
// once. Run with -race.
func TestSectionSharedAcrossConcurrentRenders(t *testing.T) {
	set := &Set{Records: mixedCorpus(maskChunk * 2)}
	first := make([]*Section, 8)
	var wg sync.WaitGroup
	for i := range first {
		wg.Go(func() {
			sec := set.Section(KindHold)
			first[i] = sec
			_ = sec.Clusters(renderOpts(float64(i) / 8))
		})
	}
	wg.Wait()
	for i, sec := range first {
		if sec != first[0] {
			t.Fatalf("caller %d got a different section", i)
		}
	}
	// Rendering left nothing behind that changes a later render.
	again := NewClusterer()
	for _, r := range set.Records {
		if r.Kind == KindHold {
			again.Add(r)
		}
	}
	if !reflect.DeepEqual(first[0].Clusters(renderOpts(0.5)), again.Clusters(renderOpts(0.5))) {
		t.Error("a shared section renders differently after concurrent renders")
	}
}

// Filing a day of ap2001's run attempts: 20,000 records, the issues
// page's MaxRecords.
func BenchmarkFileSections(b *testing.B) {
	recs := mixedCorpus(20000)
	b.ReportAllocs()
	for b.Loop() {
		set := &Set{Records: recs}
		_ = set.Section(KindHold)
	}
}

// The same 20,000 records filed one at a time, as every request did.
func BenchmarkFileSequential(b *testing.B) {
	recs := mixedCorpus(20000)
	b.ReportAllocs()
	for b.Loop() {
		byKind := map[string]*Clusterer{}
		for _, r := range recs {
			c := byKind[r.Kind]
			if c == nil {
				c = NewClusterer()
				byKind[r.Kind] = c
			}
			c.Add(r)
		}
	}
}
