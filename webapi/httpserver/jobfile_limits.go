package httpserver

// Limits on downloads through job-file URLs.
//
// Each download holds a session on the owner's connection into the job,
// the same connection the job's terminal, proxy and desktop use, which
// takes at most jobssh.MaxSessionsPerTransport sessions. So the number
// of downloads at once is limited per URL and per job, well below that,
// and each download is bounded in time: overall, by an allowance that
// grows with the file's size, and while waiting on the job, by an idle
// limit.

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

const (
	// jobFileMaxPerURL is how many downloads of one URL may run at once.
	jobFileMaxPerURL = 2
	// jobFileMaxPerJob is how many job-file downloads may run at once
	// from one job, through any number of URLs.
	jobFileMaxPerJob = 4
	// jobFileStreamBase and jobFileStreamRate size a download's overall
	// time limit: the base, plus the file at the rate.
	jobFileStreamBase = 2 * time.Minute
	jobFileStreamRate = 256 << 10 // bytes per second
	// jobFileReadIdle is how long a download waits on the job for the
	// next bytes of the file before giving up on it.
	jobFileReadIdle = time.Minute
)

// jobFileTiming overrides the time limits above, for tests. The zero
// value means the defaults.
type jobFileTiming struct {
	base time.Duration
	rate int64
	idle time.Duration
}

// streamLimit is the overall time a download of size bytes may take.
func (t jobFileTiming) streamLimit(size int64) time.Duration {
	base, rate := jobFileStreamBase, int64(jobFileStreamRate)
	if t.base > 0 {
		base = t.base
	}
	if t.rate > 0 {
		rate = t.rate
	}
	return base + time.Duration(size/rate)*time.Second
}

// readIdle is how long a download waits on the job between reads.
func (t jobFileTiming) readIdle() time.Duration {
	if t.idle > 0 {
		return t.idle
	}
	return jobFileReadIdle
}

// jobFileGate counts the job-file downloads in flight, by URL and by
// job. The zero value is ready to use.
type jobFileGate struct {
	mu     sync.Mutex
	perURL map[string]int
	perJob map[string]int
}

// enter admits one download of url from job, returning the function
// that ends it, or the reason it is refused.
func (g *jobFileGate) enter(url, job string) (func(), string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.perURL == nil {
		g.perURL, g.perJob = map[string]int{}, map[string]int{}
	}
	if g.perURL[url] >= jobFileMaxPerURL {
		return nil, fmt.Sprintf("This URL is already being downloaded %d times at once; wait for one to finish", jobFileMaxPerURL)
	}
	if g.perJob[job] >= jobFileMaxPerJob {
		return nil, fmt.Sprintf("This job already has %d file downloads in progress; wait for one to finish", jobFileMaxPerJob)
	}
	g.perURL[url]++
	g.perJob[job]++
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.perURL[url]--; g.perURL[url] <= 0 {
				delete(g.perURL, url)
			}
			if g.perJob[job]--; g.perJob[job] <= 0 {
				delete(g.perJob, job)
			}
		})
	}, ""
}

// inFlight reports the downloads running for url and for job.
func (g *jobFileGate) inFlight(url, job string) (int, int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.perURL[url], g.perJob[job]
}

// errJobFileIdle and errJobFileTimeLimit end a download early.
var (
	errJobFileIdle      = errors.New("the job sent nothing for too long")
	errJobFileTimeLimit = errors.New("the download reached its time limit")
)

// idleReader reads from the job, calling stop if one read waits longer
// than idle; stop must make the blocked read return.
type idleReader struct {
	r     io.Reader
	idle  time.Duration
	timer *time.Timer
	once  sync.Once
	fired chan struct{}
}

func newIdleReader(r io.Reader, idle time.Duration, stop func()) *idleReader {
	ir := &idleReader{r: r, idle: idle, fired: make(chan struct{})}
	ir.timer = time.AfterFunc(idle, func() {
		ir.once.Do(func() { close(ir.fired) })
		stop()
	})
	ir.timer.Stop()
	return ir
}

func (ir *idleReader) Read(p []byte) (int, error) {
	select {
	case <-ir.fired:
		return 0, errJobFileIdle
	default:
	}
	ir.timer.Reset(ir.idle)
	n, err := ir.r.Read(p)
	if !ir.timer.Stop() {
		// It fired while this read waited: the job is cut off.
		ir.once.Do(func() { close(ir.fired) })
		if n == 0 {
			return 0, errJobFileIdle
		}
	}
	return n, err
}

// limitedWriter refuses writes once done is closed.
type limitedWriter struct {
	w    io.Writer
	done <-chan struct{}
}

func (lw limitedWriter) Write(p []byte) (int, error) {
	select {
	case <-lw.done:
		return 0, errJobFileTimeLimit
	default:
	}
	return lw.w.Write(p)
}
