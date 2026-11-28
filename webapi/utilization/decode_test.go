package utilization

import (
	"fmt"
	"slices"
	"testing"

	"github.com/PelicanPlatform/classad/collections/wire"
)

// A Decoder returns every record it was given, whether as text or as an
// ad, across however many batches and workers, and skips one it cannot
// parse.
func TestDecoder(t *testing.T) {
	const n = 3*decodeBatch + 17
	d := NewDecoder(3)
	for i := range n {
		text := fmt.Sprintf("ClusterId = %d\nProcId = 0\nJobStatus = 4", i)
		if i%2 == 0 {
			d.Row(text)
		} else {
			d.Ad(parseAd(t, text), "ap1")
		}
		if i == 100 {
			d.Row("this is [ not an ad")
		}
	}
	chunks, _ := d.Finish()
	if got := Count(chunks); got != n {
		t.Fatalf("decoded %d jobs, want %d", got, n)
	}
	var clusters []int
	for _, c := range chunks {
		if len(c) == 0 {
			t.Error("an empty chunk")
		}
		for _, j := range c {
			clusters = append(clusters, int(j.Cluster))
			if want := map[bool]string{true: "", false: "ap1"}[j.Cluster%2 == 0]; j.Schedd != want {
				t.Errorf("job %d: schedd %q, want %q", j.Cluster, j.Schedd, want)
			}
		}
	}
	slices.Sort(clusters)
	for i, c := range clusters {
		if c != i {
			t.Fatalf("job %d decoded as cluster %d", i, c)
		}
	}
}

// A wire row is decoded like the text it encodes, and is copied when it
// is queued: the row a stream hands over aliases a buffer it goes on to
// reuse, and the workers decode it later. One buffer is overwritten for
// every record here, so a Decoder that kept the slice would decode the
// last record many times over.
func TestDecoderWire(t *testing.T) {
	const n = decodeBatch + 9
	d := NewDecoder(2)
	var buf []byte
	for i := range n {
		ad := parseAd(t, fmt.Sprintf("ClusterId = %d\nProcId = 0\nJobStatus = 4\n"+
			"ResidentSetSize = %d\nMemoryUsage = ((ResidentSetSize + 1023) / 1024)", i, 2048*(i+1)))
		buf = wire.EncodeInline(buf[:0], ad.AST())
		d.Wire(buf)
	}
	d.Wire([]byte("not a wire row"))
	chunks, _ := d.Finish()
	var jobs []Job
	for _, c := range chunks {
		jobs = append(jobs, c...)
	}
	if len(jobs) != n {
		t.Fatalf("decoded %d jobs, want %d", len(jobs), n)
	}
	slices.SortFunc(jobs, func(a, b Job) int { return int(a.Cluster - b.Cluster) })
	for i, j := range jobs {
		if j.Cluster != int64(i) {
			t.Fatalf("job %d decoded as cluster %d", i, j.Cluster)
		}
		if v, ok := j.MemoryUsage.V(), j.MemoryUsage.OK(); !ok || v != float64(2*(i+1)) {
			t.Errorf("job %d: MemoryUsage %v %v, want %d", i, v, ok, 2*(i+1))
		}
	}
}

// Finish on a Decoder given nothing returns nothing and stops its
// workers.
func TestDecoderEmpty(t *testing.T) {
	if chunks, _ := NewDecoder(0).Finish(); len(chunks) != 0 {
		t.Errorf("chunks = %v", chunks)
	}
}
