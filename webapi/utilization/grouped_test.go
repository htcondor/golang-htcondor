package utilization

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/wire"
)

// Grouped.Analyze is checked against AnalyzeChunks, which stays the
// reference: the same chunks must give byte-for-byte the same JSON.

// responseJSON is r as JSON. AnalyzeChunks can produce a NaN, which JSON
// cannot carry (a removed job stopped for memory after climbing a retry
// ladder has no known start, and its peak comes out NaN); then both sides
// are compared through canonical, which spells every float out.
func responseJSON(t testing.TB, r *Response) string {
	t.Helper()
	if b, err := json.Marshal(r); err == nil {
		return string(b)
	}
	b, err := json.Marshal(canonical(reflect.ValueOf(r)))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return "canonical:" + string(b)
}

// canonical is v's exported fields as plain maps, slices and strings,
// with every float spelled out exactly.
func canonical(v reflect.Value) any {
	switch v.Kind() {
	case reflect.Float32, reflect.Float64:
		return strconv.FormatFloat(v.Float(), 'g', -1, 64)
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return nil
		}
		return canonical(v.Elem())
	case reflect.Struct:
		m := map[string]any{}
		for i := range v.NumField() {
			// What JSON would carry: unexported fields are not.
			if f := v.Type().Field(i); f.IsExported() {
				m[f.Name] = canonical(v.Field(i))
			}
		}
		return m
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.IsNil() {
			return nil
		}
		out := make([]any, v.Len())
		for i := range out {
			out[i] = canonical(v.Index(i))
		}
		return out
	default:
		return v.Interface()
	}
}

// sameAnalysis fails t unless Grouped.Analyze over chunks gives exactly
// what AnalyzeChunks does.
func sameAnalysis(t testing.TB, what string, g *Grouped, opts Options) {
	t.Helper()
	want := responseJSON(t, AnalyzeChunks(g.Chunks(), opts))
	got := responseJSON(t, g.Analyze(opts))
	if got != want {
		i := 0
		for i < len(got) && i < len(want) && got[i] == want[i] {
			i++
		}
		lo := max(i-200, 0)
		t.Fatalf("%s: Grouped.Analyze differs from AnalyzeChunks at byte %d:\n got  ...%s\n want ...%s",
			what, i, got[lo:min(i+200, len(got))], want[lo:min(i+200, len(want))])
	}
}

// splitChunks deals jobs out in batches of random size to k chunks, the
// way a Decoder's workers share a stream.
func splitChunks(jobs []Job, k int, rng *rand.Rand) [][]Job {
	chunks := make([][]Job, k)
	for i := 0; i < len(jobs); {
		n := 1 + rng.IntN(64)
		end := min(i+n, len(jobs))
		w := rng.IntN(k)
		chunks[w] = append(chunks[w], jobs[i:end]...)
		i = end
	}
	return chunks
}

// analyzeChecked is Analyze, failing t unless the grouped path agrees
// with it over the jobs as one chunk and dealt out to several.
func analyzeChecked(t testing.TB, jobs []Job, opts Options) *Response {
	t.Helper()
	want := Analyze(jobs, opts)
	sameAnalysis(t, "one chunk", GroupChunks([][]Job{jobs}), opts)
	rng := rand.New(rand.NewPCG(uint64(len(jobs)), 1)) //nolint:gosec // G404: seeded, reproducible test input
	for _, k := range []int{2, 5} {
		sameAnalysis(t, fmt.Sprintf("%d chunks", k), GroupChunks(splitChunks(jobs, k, rng)), opts)
	}
	return want
}

// randomCorpus is n history records, as old-ClassAd text, across many
// workflows of many owners: plain, wrapper-script and DAG submissions;
// fixed, formula and retry-ladder requests; holds, restarts, removals,
// GPUs; jobs that are not finished or reserve nothing; and attributes
// left out at random -- including the ids and submission time, so that
// jobs of one workflow tie in the order the analysis sorts them by.
func randomCorpus(n int, seed uint64) []string {
	rng := rand.New(rand.NewPCG(seed, 2)) //nolint:gosec // G404: seeded, reproducible test input
	wfs := randomWorkflows(rng, n)

	out := make([]string, 0, n)
	cluster := int64(5000)
	var last string
	for i := range n {
		// Exact repeats of a record now and then, as when one job is
		// read twice.
		if last != "" && rng.IntN(150) == 0 {
			out = append(out, last)
			continue
		}
		// A few workflows hold most of the jobs.
		u := rng.Float64()
		w := wfs[int(float64(len(wfs))*u*u)]
		if rng.IntN(20) == 0 {
			cluster++
		}
		proc := i % 37
		var b strings.Builder
		attr := func(name, format string, a ...any) {
			// Any attribute but the identity can be missing.
			if rng.IntN(25) == 0 {
				return
			}
			fmt.Fprintf(&b, "%s = "+format+"\n", append([]any{name}, a...)...)
		}
		qdate := int64(1760000000 + i*13 + rng.IntN(5))
		if rng.IntN(30) == 0 {
			// No ids and no submission time: these tie.
			qdate = 0
		} else {
			attr("ClusterId", "%d", cluster)
			attr("ProcId", "%d", proc)
		}
		if qdate > 0 {
			attr("QDate", "%d", qdate)
		}
		fmt.Fprintf(&b, "Owner = %q\n", w.owner)
		fmt.Fprintf(&b, "Cmd = %q\n", w.cmd)
		if w.args != "" {
			fmt.Fprintf(&b, "Args = %q\n", w.args)
		}
		if w.batch != "" {
			batch := w.batch
			if w.dag && strings.HasSuffix(batch, ".dag") {
				batch += fmt.Sprintf("+%d", 9000+i/400)
			}
			fmt.Fprintf(&b, "JobBatchName = %q\n", batch)
		}
		if w.dag {
			attr("DAGManJobId", "%d", 9000+i/300)
		}
		universe := 5
		switch rng.IntN(60) {
		case 0:
			universe = 7 // scheduler: reserves nothing
		case 1:
			universe = 12 // local
		}
		fmt.Fprintf(&b, "JobUniverse = %d\n", universe)
		status := 4
		switch r := rng.IntN(40); {
		case r < 4:
			status = 3
		case r == 4:
			status = 2
		case r == 5:
			status = 5
		}
		attr("JobStatus", "%d", status)
		exit := 0
		if rng.IntN(12) == 0 {
			exit = 1 + rng.IntN(3)
		}
		attr("ExitCode", "%d", exit)
		attr("ExitBySignal", "%v", rng.IntN(50) == 0)
		randomUsage(rng, attr, w, qdate, status)
		last = b.String()
		out = append(out, last)
	}
	return out
}

// corpusWorkflow is what the records of one randomCorpus workflow share.
type corpusWorkflow struct {
	owner, cmd, args, batch string
	dag                     bool
	memory                  string
	gpu, ladder             bool
}

// randomWorkflows is randomCorpus's workflows for n records.
func randomWorkflows(rng *rand.Rand, n int) []corpusWorkflow {
	const owners = 17
	formulas := []string{
		chtcFormula,
		`ifThenElse(MemoryUsage =?= undefined, 1024, max({1024, 2 * MemoryUsage}))`,
		`2048 * RequestCpus`,
		`ifThenElse(isUndefined(MemoryUsage), 4096, MemoryUsage * 5 / 4)`,
	}
	// At least the ratio seen on a real access point: n/91 workflows.
	wfs := make([]corpusWorkflow, max(160, n/91))
	for i := range wfs {
		w := corpusWorkflow{owner: fmt.Sprintf("user%02d", rng.IntN(owners))}
		switch rng.IntN(4) {
		case 0:
			w.cmd = fmt.Sprintf("/home/%s/bin/prog%d", w.owner, i%40)
		case 1:
			w.cmd = "/bin/sh"
			w.args = fmt.Sprintf("-c 'python3 step%d.py --seed 1'", i%23)
		case 2:
			w.cmd = fmt.Sprintf("run%d.sh", i%31)
			w.args = fmt.Sprintf("--in data_%d.csv", i)
		default:
			w.cmd = ""
			w.args = fmt.Sprintf("python3 sim%d.py --depth 4", i%17)
		}
		switch rng.IntN(5) {
		case 0, 1:
		case 2:
			w.batch = fmt.Sprintf("batch-%d", i%50)
		case 3:
			w.batch = fmt.Sprintf("pipeline%d.dag", i%20)
			w.dag = true
		default:
			w.batch = fmt.Sprintf("named-dag-%d", i%9)
			w.dag = true
		}
		switch rng.IntN(4) {
		case 0:
			w.memory = formulas[rng.IntN(len(formulas))]
		default:
			w.memory = fmt.Sprint(512 * (1 + rng.IntN(16)))
		}
		w.gpu = rng.IntN(8) == 0
		w.ladder = rng.IntN(7) == 0
		wfs[i] = w
	}
	return wfs
}

// randomUsage writes one record's requests, usage, run history, holds,
// ladder and GPUs through attr, which drops some at random.
func randomUsage(rng *rand.Rand, attr func(name, format string, a ...any), w corpusWorkflow, qdate int64, status int) {
	attr("RequestCpus", "%d", 1+rng.IntN(4))
	attr("RequestMemory", "%s", w.memory)
	if rng.IntN(10) == 0 {
		attr("RequestDisk", "%s", `ifThenElse(DiskUsage isnt undefined, 2 * DiskUsage, 1048576)`)
	} else {
		attr("RequestDisk", "%d", 1048576*(1+rng.IntN(4)))
	}
	rss := 100000 + rng.IntN(6000000)
	attr("ResidentSetSize", "%d", rss)
	if rng.IntN(2) == 0 {
		attr("ResidentSetSize_RAW", "%d", rss-rng.IntN(5000))
	}
	attr("MemoryUsage", "%s", "((ResidentSetSize + 1023) / 1024)")
	attr("DiskUsage", "%d", 10000+rng.IntN(3000000))
	wall := float64(30 + rng.IntN(20000))
	if rng.IntN(4) == 0 {
		wall = float64(5 + rng.IntN(590))
	}
	attr("RemoteWallClockTime", "%.1f", wall)
	starts := 1
	committed := wall
	if rng.IntN(9) == 0 {
		starts = 2 + rng.IntN(3)
		committed = wall * rng.Float64()
	}
	attr("NumJobStarts", "%d", starts)
	attr("CommittedTime", "%.0f", committed)
	attr("CumulativeRemoteUserCpu", "%.1f", wall*rng.Float64()*4)
	attr("CumulativeRemoteSysCpu", "%.1f", wall*0.01)
	attr("JobStartDate", "%d", qdate+100)
	attr("CompletionDate", "%d", qdate+100+int64(wall))
	attr("EnteredHistoryTime", "%d", qdate+200+int64(wall))
	if rng.IntN(15) == 0 {
		attr("NumHoldsByReason", "[ JobOutOfResources = %d ]", 1+rng.IntN(2))
		attr("LastHoldReasonCode", "34")
		attr("LastHoldReasonSubCode", "%d", []int{102, 104}[rng.IntN(2)])
	}
	if status == 3 && rng.IntN(3) == 0 {
		attr("VacateReasonCode", "34")
		attr("VacateReasonSubCode", "102")
	}
	if w.ladder {
		attr("TransformOnEvict", "%q", "RequestMemory")
		if rng.IntN(3) == 0 {
			attr("RetryRequestMemoryIndex", "%d", 1+rng.IntN(2))
		}
	}
	if w.gpu {
		gpus := 1 + rng.IntN(2)
		attr("RequestGPUs", "%d", gpus)
		attr("AssignedGPUs", "%q", strings.Repeat("GPU-a,", gpus-1)+"GPU-b")
		attr("GPUsAverageUsage", "%.3f", rng.Float64()*float64(gpus))
		attr("GPUsMemoryUsage", "%d", 1000+rng.IntN(30000))
		attr("MachineAttrGPUs_GlobalMemoryMb0", "%d", []int{16384, 40960, 81920}[rng.IntN(3)])
	}
	if rng.IntN(40) == 0 {
		attr("NumCkpts", "%d", 1)
	}
}

func corpusOptions() []Options {
	pool := make([]Machine, 40)
	for i := range pool {
		pool[i] = Machine{Cpus: 32, MemoryMiB: 128 * 1024, DiskKiB: 1 << 30, GPUs: float64(i % 3 * 2)}
	}
	return []Options{
		{Since: 1760000000, Until: 1770000000, Days: 7, Limit: 50000, MaxLimit: 1000000},
		{Days: 30, ShowOwner: true, Truncated: true, Machines: pool},
	}
}

// The randomized corpus, through each of the Decoder's inputs -- text
// rows, wire rows and parsed ads -- and with several worker counts.
func TestGroupedMatchesAnalyzeChunksRandom(t *testing.T) {
	seeds := []uint64{1, 2, 3}
	n := 4000
	if testing.Short() {
		seeds, n = seeds[:1], 1500
	}
	for _, seed := range seeds {
		rows := randomCorpus(n, seed)
		ads := make([]*classad.ClassAd, len(rows))
		wires := make([][]byte, len(rows))
		for i, r := range rows {
			ads[i] = parseAd(t, r)
			wires[i] = wire.EncodeInline(nil, ads[i].AST())
		}
		inputs := []struct {
			name string
			feed func(d *Decoder, i int)
		}{
			{"text", func(d *Decoder, i int) { d.Row(rows[i]) }},
			{"wire", func(d *Decoder, i int) { d.Wire(wires[i]) }},
			{"ad", func(d *Decoder, i int) { d.Ad(ads[i], fmt.Sprintf("ap%d", i%3)) }},
		}
		for _, in := range inputs {
			for _, workers := range []int{1, 3, 8} {
				d := NewDecoder(workers)
				for i := range rows {
					in.feed(d, i)
				}
				g, _ := d.FinishGrouped()
				if g.Count() != len(rows) {
					t.Fatalf("seed %d %s: decoded %d of %d", seed, in.name, g.Count(), len(rows))
				}
				for k, opts := range corpusOptions() {
					sameAnalysis(t, fmt.Sprintf("seed %d, %s rows, %d workers, options %d", seed, in.name, workers, k), g, opts)
				}
				if workers == 3 {
					// What the corpus is meant to exercise is really there.
					resp := g.Analyze(corpusOptions()[1])
					checkCorpusCoverage(t, resp)
					// Regrouped from scratch, the same chunks agree.
					sameAnalysis(t, fmt.Sprintf("seed %d, %s rows regrouped", seed, in.name), GroupChunks(g.Chunks()), corpusOptions()[1])
				}
			}
		}
	}
}

// checkCorpusCoverage fails unless the corpus reached the parts of the
// analysis it is meant to: many workflows, DAGs, formula and ladder
// requests, GPUs, throughput, owners, and jobs left out.
func checkCorpusCoverage(t *testing.T, resp *Response) {
	t.Helper()
	var dag, adaptive, retry, gpu, through, advice int
	for _, w := range resp.Workflows {
		if w.IsDAG {
			dag++
		}
		if r := w.Memory.Request; r != nil && r.Adaptive {
			adaptive++
		}
		if r := w.Memory.Request; r != nil && r.Retry {
			retry++
		}
		if w.GPU != nil {
			gpu++
		}
		if w.Throughput != nil {
			through++
		}
		advice += len(w.Advice)
	}
	if len(resp.Workflows) < 50 || dag == 0 || adaptive == 0 || retry == 0 || gpu == 0 || through == 0 || advice == 0 ||
		len(resp.Owners) < 5 || resp.Overall.ThroughputGain == nil {
		t.Errorf("corpus misses part of the analysis: %d workflows, %d DAG, %d adaptive, %d retry, %d GPU, "+
			"%d throughput, %d advice, %d owners, gain %v",
			len(resp.Workflows), dag, adaptive, retry, gpu, through, advice, len(resp.Owners), resp.Overall.ThroughputGain)
	}
}

// The benchmarks' synthetic sets agree too.
func TestGroupedMatchesAnalyzeChunksSynthetic(t *testing.T) {
	for _, jobs := range [][]Job{synthJobs(20000), synthPool(20000)} {
		for _, opts := range corpusOptions() {
			analyzeChecked(t, jobs, opts)
		}
	}
}

// Nothing in, nothing out -- with the arrays still arrays.
func TestGroupedEmpty(t *testing.T) {
	g, _ := NewDecoder(2).FinishGrouped()
	sameAnalysis(t, "empty decoder", g, Options{Days: 1})
	sameAnalysis(t, "nil chunks", GroupChunks(nil), Options{ShowOwner: true})
}
