package utilization

import (
	"cmp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// partial is the part of AnalyzeChunks one Decoder worker does while the
// stream is still arriving: which of its jobs count, and which workflow
// each belongs to.
//
// It holds positions in the worker's own slice of Jobs, not pointers: the
// slice is still growing, and appending moves it.
type partial struct {
	groups map[identity]*partGroup
}

// partGroup is one workflow's jobs within one worker's slice, in the
// order the worker decoded them.
type partGroup struct {
	key   string
	isDAG bool
	jobs  []int
}

func newPartial() *partial { return &partial{groups: map[identity]*partGroup{}} }

// add files jobs[i], the job just decoded, under its workflow -- or skips
// it, for the same reasons AnalyzeChunks does.
func (p *partial) add(jobs []Job, i int) {
	j := &jobs[i]
	if !j.finished() || j.reservesNothing() {
		return
	}
	id, isDAG := identify(j)
	g := p.groups[id]
	if g == nil {
		g = &partGroup{key: id.hash()}
		p.groups[id] = g
	}
	g.jobs = append(g.jobs, i)
	g.isDAG = g.isDAG || isDAG
}

// Grouped is a Decoder's Jobs together with the workflows its workers
// sorted them into while decoding.
type Grouped struct {
	chunks [][]Job
	// parts[k] files chunks[k].
	parts []*partial
}

// GroupChunks groups Jobs that did not come through a Decoder, one chunk
// at a time, the way a Decoder's workers would have.
func GroupChunks(chunks [][]Job) *Grouped {
	g := &Grouped{}
	for _, c := range chunks {
		if len(c) == 0 {
			continue
		}
		p := newPartial()
		for i := range c {
			p.add(c, i)
		}
		g.chunks = append(g.chunks, c)
		g.parts = append(g.parts, p)
	}
	return g
}

// Chunks is the Jobs, one slice per worker; see AnalyzeChunks.
func (g *Grouped) Chunks() [][]Job { return g.chunks }

// Count is how many Jobs there are.
func (g *Grouped) Count() int { return Count(g.chunks) }

// mergedGroup is one workflow's share of every worker, in worker order.
type mergedGroup struct {
	id    identity
	key   string
	isDAG bool
	n     int
	runs  []run
}

// run is one worker's jobs of a workflow: positions in chunks[chunk].
type run struct {
	chunk int
	jobs  []int
}

// Analyze is AnalyzeChunks(g.Chunks(), opts), with the grouping already
// done and each workflow analysed on its own core.
//
// The result is the same, field for field. Each workflow's jobs are
// joined in worker order, which is the order AnalyzeChunks meets them in,
// so the sort buildWorkflow starts with -- not a stable one -- sees the
// same input and leaves jobs that tie on submission time and id in the
// same order. The overall figures are summed over the jobs in that same
// order rather than added up from per-worker subtotals, which would
// round differently.
func (g *Grouped) Analyze(opts Options) *Response {
	resp := &Response{
		Since:     opts.Since,
		Until:     opts.Until,
		Days:      opts.Days,
		Truncated: opts.Truncated,
		Limit:     opts.Limit,
		MaxLimit:  opts.MaxLimit,
		Workflows: []Workflow{},
		Overall:   Overall{Resources: []ResourceSummary{}},
	}

	merged := map[identity]*mergedGroup{}
	for k, p := range g.parts {
		for id, pg := range p.groups {
			m := merged[id]
			if m == nil {
				m = &mergedGroup{id: id, key: pg.key}
				merged[id] = m
			}
			m.runs = append(m.runs, run{chunk: k, jobs: pg.jobs})
			m.n += len(pg.jobs)
			m.isDAG = m.isDAG || pg.isDAG
		}
	}
	// Largest first, so the biggest workflow does not start last and
	// leave every other core idle while it finishes. Ties by key, so the
	// order -- and the occupancy sum below -- does not depend on map
	// iteration.
	tasks := make([]*mergedGroup, 0, len(merged))
	for _, m := range merged {
		tasks = append(tasks, m)
	}
	slices.SortFunc(tasks, func(a, b *mergedGroup) int {
		if c := cmp.Compare(b.n, a.n); c != 0 {
			return c
		}
		return strings.Compare(a.key, b.key)
	})

	workflows := make([]Workflow, len(tasks))
	occs := make([]occupancyPair, len(tasks))
	var next atomic.Int64
	var wg sync.WaitGroup
	// The overall figures are one more task, taken before any workflow.
	work := func() {
		defer wg.Done()
		for {
			t := int(next.Add(1)) - 2
			if t >= len(tasks) {
				return
			}
			if t < 0 {
				g.overall(resp, opts)
				continue
			}
			m := tasks[t]
			grp := &group{id: m.id, key: m.key, isDAG: m.isDAG, jobs: make([]*Job, 0, m.n)}
			for _, r := range m.runs {
				chunk := g.chunks[r.chunk]
				for _, i := range r.jobs {
					grp.jobs = append(grp.jobs, &chunk[i])
				}
			}
			workflows[t], occs[t] = buildWorkflow(grp, opts)
		}
	}
	workers := min(runtime.GOMAXPROCS(0), len(tasks)+1)
	for range workers {
		wg.Add(1)
		go work()
	}
	wg.Wait()

	var occCurrent, occSuggested float64
	anyThroughput := false
	for t := range workflows {
		occCurrent += occs[t].current
		occSuggested += occs[t].suggested
		anyThroughput = anyThroughput || workflows[t].Throughput != nil
	}
	if anyThroughput && occSuggested > 0 {
		resp.Overall.ThroughputGain = ptr(occCurrent/occSuggested, 3)
	}
	resp.Workflows = append(resp.Workflows, workflows...)
	slices.SortFunc(resp.Workflows, func(a, b Workflow) int {
		if c := cmp.Compare(b.WallHours, a.WallHours); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Jobs, a.Jobs); c != 0 {
			return c
		}
		return strings.Compare(a.Key, b.Key)
	})
	return resp
}

// overall fills in the figures over every job: AnalyzeChunks's, over the
// jobs in its order.
func (g *Grouped) overall(resp *Response, opts Options) {
	var all []*Job
	for _, chunk := range g.chunks {
		for i := range chunk {
			j := &chunk[i]
			if !j.finished() || j.reservesNothing() {
				continue
			}
			all = append(all, j)
		}
	}
	resp.JobsConsidered = len(all)
	resp.Overall.Jobs = len(all)
	for _, j := range all {
		resp.Overall.WallHours += hours(j.Wall)
		resp.Overall.BadputHours += hours(badput(j))
	}
	resp.Overall.WallHours = round(resp.Overall.WallHours, 3)
	resp.Overall.BadputHours = round(resp.Overall.BadputHours, 3)
	resp.Overall.Resources = resourceSummaries(all)
	if opts.ShowOwner {
		resp.Owners = ownerSummaries(all)
	}
}
