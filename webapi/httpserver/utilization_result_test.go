package httpserver

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"testing"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/htcondor/golang-htcondor/webapi/utilization"
)

// manyWorkflows is an analysis of jobs spread over n workflows, each a
// different executable with a few finished jobs.
func manyWorkflows(tb testing.TB, n int) *utilization.Response {
	tb.Helper()
	var jobs []utilization.Job
	for w := range n {
		for j := range 4 {
			ad, err := classad.ParseOld(fmt.Sprintf(`ClusterId = %d
ProcId = %d
Owner = "user%d"
Cmd = "/home/user%d/run%d.sh"
JobUniverse = 5
JobStatus = 4
ExitCode = 0
QDate = 1760000000
JobStartDate = 1760000100
CompletionDate = %d
EnteredHistoryTime = %d
RequestMemory = %d
RequestCpus = 1
RequestDisk = 1048576
MemoryUsage = %d
DiskUsage = 204800
RemoteWallClockTime = %d
CumulativeRemoteUserCpu = %d.0
CumulativeRemoteSysCpu = 0.0
NumJobStarts = 1`, 1000+w, j, w%40, w%40, w, 1760003600+j*60, 1760003600+j*60,
				1024*(1+w%8), 300+w%700, 3000+j*100, 2400+j*80))
			if err != nil {
				tb.Fatal(err)
			}
			jobs = append(jobs, utilization.FromAd(ad, ""))
		}
	}
	resp := utilization.Analyze(jobs, utilization.Options{Days: 30})
	if len(resp.Workflows) < n/2 {
		tb.Fatalf("%d workflows from %d executables", len(resp.Workflows), n)
	}
	return resp
}

// serialCompress is the loop compressWorkflows replaced.
func serialCompress(tb testing.TB, ws []utilization.Workflow) [][]byte {
	tb.Helper()
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	out := make([][]byte, len(ws))
	for i := range ws {
		raw, err := json.Marshal(&ws[i])
		if err != nil {
			tb.Fatal(err)
		}
		buf.Reset()
		zw.Reset(&buf)
		_, _ = zw.Write(raw)
		_ = zw.Close()
		out[i] = bytes.Clone(buf.Bytes())
	}
	return out
}

// The details compressed on every core are the same bytes, in the same
// order, as the serial loop's, and each decompresses to its workflow.
func TestCompressWorkflowsMatchesSerial(t *testing.T) {
	t.Parallel()
	for _, n := range []int{3, compressWorkflowsSerialBelow + 1, 600} {
		resp := manyWorkflows(t, n)
		got, err := compressWorkflows(resp.Workflows)
		if err != nil {
			t.Fatal(err)
		}
		want := serialCompress(t, resp.Workflows)
		if len(got) != len(want) {
			t.Fatalf("n=%d: %d details, want %d", n, len(got), len(want))
		}
		for i := range want {
			if !bytes.Equal(got[i], want[i]) {
				t.Fatalf("n=%d: workflow %d differs from the serial loop's", n, i)
			}
		}
		zr, err := gzip.NewReader(bytes.NewReader(got[len(got)-1]))
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(zr)
		exp, _ := json.Marshal(&resp.Workflows[len(got)-1])
		if !bytes.Equal(raw, exp) {
			t.Fatalf("n=%d: the last detail does not decompress to its workflow", n)
		}
	}
}

func BenchmarkCompressWorkflows(b *testing.B) {
	resp := manyWorkflows(b, 5600)
	b.Logf("%d workflows", len(resp.Workflows))
	b.Run("serial", func(b *testing.B) {
		for b.Loop() {
			_ = serialCompress(b, resp.Workflows)
		}
	})
	b.Run("parallel", func(b *testing.B) {
		for b.Loop() {
			if _, err := compressWorkflows(resp.Workflows); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("summary", func(b *testing.B) {
		for b.Loop() {
			if _, err := json.Marshal(utilization.Summarize(resp)); err != nil {
				b.Fatal(err)
			}
		}
	})
}
