package fakeschedd

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/message"
	cedarserver "github.com/htcondor/cedar/server"

	"github.com/htcondor/golang-htcondor/filetransfer"
	"github.com/htcondor/golang-htcondor/qmgmt"
)

// Submitted is a job a QMGMT transaction committed: its id and every
// attribute set on it (the cluster ad's for proc -1), by name, as the
// expression text the client sent.
type Submitted struct {
	Cluster, Proc int
	Attrs         map[string]string
	// User is the identity the submission authenticated as.
	User string
}

// Edit is a committed SetAttribute on a job that was already queued
// (not one the same connection created): the job, the attributes by
// name as the expression text the client sent, and who sent it.
type Edit struct {
	Cluster, Proc int
	Attrs         map[string]string
	User          string
}

// Edits is every edit committed so far.
func (f *Schedd) Edits() []Edit {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Edit(nil), f.edits...)
}

// applyEdits records committed edits and sets them on the queued jobs,
// as the schedd would. f.mu is held.
func (f *Schedd) applyEdits(edits map[[2]int]map[string]string, user string) {
	for k, attrs := range edits {
		f.edits = append(f.edits, Edit{Cluster: k[0], Proc: k[1], Attrs: attrs, User: user})
		for _, ad := range f.jobs {
			c, _ := ad.EvaluateAttrInt("ClusterId")
			p, _ := ad.EvaluateAttrInt("ProcId")
			if int(c) != k[0] || int(p) != k[1] {
				continue
			}
			for name, value := range attrs {
				// The schedd reads a SetAttribute value in old syntax.
				if expr, err := classad.ParseExprOld(value); err == nil {
					ad.InsertExpr(name, expr)
				}
			}
		}
	}
}

// Spool is one SPOOL_JOB_FILES_WITH_PERMS request: the jobs it named and
// the size of each file it sent.
type Spool struct {
	Jobs  int
	Files []int64
	// User is the identity the spool authenticated as; IDs the jobs it
	// named ("cluster.proc"); Names, Modes and Contents each file's, in
	// the order sent.
	User     string
	IDs      []string
	Names    []string
	Modes    []int64
	Contents [][]byte
}

// QueueSubmissions makes committed jobs part of the queue, so job
// queries, spools and actions find them: each proc's attributes over its
// cluster's, held for input (JobStatus 5, HoldReasonCode 16) until a
// spool names it. Off, as by default, a submission is only recorded.
func (f *Schedd) QueueSubmissions(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queueSubmitted = on
}

// SetJobAttr sets an attribute of a queued job, as the schedd would, to
// the expression text value.
func (f *Schedd) SetJobAttr(cluster, proc int, name, value string) error {
	expr, err := classad.ParseExpr(value)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	// A spool handler still running releases its jobs when it ends,
	// which would undo a JobStatus set here first.
	f.waitSpoolsLocked()
	for _, ad := range f.jobs {
		c, _ := ad.EvaluateAttrInt("ClusterId")
		p, _ := ad.EvaluateAttrInt("ProcId")
		if int(c) == cluster && int(p) == proc {
			ad.InsertExpr(name, expr)
			return nil
		}
	}
	return fmt.Errorf("fakeschedd: no job %d.%d", cluster, proc)
}

// queueCommitted adds committed procs to the queue, owned by who
// submitted them as the schedd records it (Owner, the identity's local
// part). f.mu is held.
func (f *Schedd) queueCommitted(batch []Submitted) {
	clusterAttrs := map[int]map[string]string{}
	for _, s := range f.submitted {
		if s.Proc == -1 {
			clusterAttrs[s.Cluster] = s.Attrs
		}
	}
	for _, s := range batch {
		if s.Proc < 0 {
			continue
		}
		// Each value is SetAttribute text, which the schedd reads in old
		// syntax; a value it cannot parse leaves the job out.
		ad := classad.New()
		ok := true
		for _, attrs := range []map[string]string{clusterAttrs[s.Cluster], s.Attrs} {
			for k, v := range attrs {
				expr, err := classad.ParseExprOld(v)
				if err != nil {
					ok = false
					break
				}
				ad.InsertExpr(k, expr)
			}
		}
		if !ok {
			continue
		}
		owner, _, _ := strings.Cut(s.User, "@")
		ad.InsertAttrString("Owner", owner)
		ad.InsertAttr("ClusterId", int64(s.Cluster))
		ad.InsertAttr("ProcId", int64(s.Proc))
		ad.InsertAttr("JobStatus", 5)
		ad.InsertAttr("HoldReasonCode", 16)
		f.jobs = append(f.jobs, ad)
	}
}

// releaseSpooled marks spooled jobs idle, as the schedd does. f.mu is
// held.
func (f *Schedd) releaseSpooled(ids []string) {
	for _, ad := range f.jobs {
		c, _ := ad.EvaluateAttrInt("ClusterId")
		p, _ := ad.EvaluateAttrInt("ProcId")
		if slices.Contains(ids, fmt.Sprintf("%d.%d", c, p)) {
			if st, _ := ad.EvaluateAttrInt("JobStatus"); st == 5 {
				ad.InsertAttr("JobStatus", int64(1))
				ad.Delete("HoldReasonCode")
			}
		}
	}
}

// SubmittedJobs is every ad committed so far, cluster ads included.
func (f *Schedd) SubmittedJobs() []Submitted {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Submitted(nil), f.submitted...)
}

// Spools is every input spool so far. The client's spool returns at the
// last TransferAck, before the handler records the spool, so this first
// waits for every spool handler that has started to finish.
func (f *Schedd) Spools() []Spool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.waitSpoolsLocked()
	return append([]Spool(nil), f.spools...)
}

// waitSpoolsLocked waits, f.mu held, until no spool handler is running.
func (f *Schedd) waitSpoolsLocked() {
	for f.spooling > 0 {
		f.spoolIdleCond().Wait()
	}
}

// spoolIdleCond returns the condition Spools waits on. f.mu is held.
func (f *Schedd) spoolIdleCond() *sync.Cond {
	if f.spoolIdle == nil {
		f.spoolIdle = sync.NewCond(&f.mu)
	}
	return f.spoolIdle
}

func reply(ctx context.Context, c *cedarserver.Conn, rval int) error {
	m := message.NewMessageForStream(c.Stream)
	if err := qmgmt.WriteReply(ctx, m, rval, 0); err != nil {
		return err
	}
	return m.FinishMessage(ctx)
}

// qmgmtWrite serves a QMGMT_WRITE_CMD connection: the RPC loop of queue
// operations a submission sends, up to CloseSocket. It answers the
// operations golang-htcondor's submit path uses and records what a commit
// committed. A SetAttribute on a cluster this connection did not create
// is an edit of a queued job (see Edits). It accepts every write; it is
// not a policy test.
//
//nolint:gocyclo // one case per operation, as the schedd's do_Q_request
func (f *Schedd) qmgmtWrite(ctx context.Context, c *cedarserver.Conn) error {
	pending := map[[2]int]map[string]string{}
	edits := map[[2]int]map[string]string{}
	created := map[int]bool{}
	for {
		in := message.NewMessageFromStream(c.Stream)
		op, err := in.GetInt(ctx)
		if err != nil {
			if err == io.EOF { //nolint:errorlint // the stream's own sentinel
				return nil
			}
			return err
		}
		switch op {
		case qmgmt.OpGetCapabilities:
			if _, err := in.GetInt(ctx); err != nil {
				return err
			}
			caps := classad.New()
			caps.InsertAttrBool("LateMaterialize", false)
			if err := sendAd(ctx, c, caps); err != nil {
				return err
			}
		case qmgmt.OpSetEffectiveOwner:
			if _, err := in.GetString(ctx); err != nil {
				return err
			}
			if err := reply(ctx, c, 0); err != nil {
				return err
			}
		case qmgmt.OpBeginTransaction, qmgmt.OpAbortTransaction:
			if op == qmgmt.OpAbortTransaction {
				clear(pending)
				clear(edits)
			}
			if err := reply(ctx, c, 0); err != nil {
				return err
			}
		case qmgmt.OpNewCluster:
			f.mu.Lock()
			f.nextCluster++
			id := 100 + f.nextCluster
			f.mu.Unlock()
			created[id] = true
			if err := reply(ctx, c, id); err != nil {
				return err
			}
		case qmgmt.OpNewProc:
			cluster, err := in.GetInt(ctx)
			if err != nil {
				return err
			}
			proc := 0
			for k := range pending {
				if k[0] == cluster && k[1] >= proc {
					proc = k[1] + 1
				}
			}
			pending[[2]int{cluster, proc}] = map[string]string{}
			if err := reply(ctx, c, proc); err != nil {
				return err
			}
		case qmgmt.OpSetAttribute:
			cluster, err := in.GetInt(ctx)
			if err != nil {
				return err
			}
			proc, err := in.GetInt(ctx)
			if err != nil {
				return err
			}
			value, err := in.GetString(ctx)
			if err != nil {
				return err
			}
			name, err := in.GetString(ctx)
			if err != nil {
				return err
			}
			key := [2]int{cluster, proc}
			set := pending
			if !created[cluster] {
				set = edits
			}
			if set[key] == nil {
				set[key] = map[string]string{}
			}
			set[key][name] = value
			if err := reply(ctx, c, 0); err != nil {
				return err
			}
		case qmgmt.OpCommitTransactionNoFlags:
			f.mu.Lock()
			var batch []Submitted
			for k, attrs := range pending {
				batch = append(batch, Submitted{Cluster: k[0], Proc: k[1], Attrs: attrs, User: c.AuthorizationUser()})
			}
			f.submitted = append(f.submitted, batch...)
			if f.queueSubmitted {
				f.queueCommitted(batch)
			}
			f.applyEdits(edits, c.AuthorizationUser())
			f.mu.Unlock()
			clear(pending)
			clear(edits)
			if err := reply(ctx, c, 0); err != nil {
				return err
			}
		case qmgmt.OpCloseSocket:
			return nil
		default:
			return fmt.Errorf("fakeschedd: QMGMT operation %d is not implemented", op)
		}
	}
}

// spoolSink is a filetransfer.Sink that keeps each file.
type spoolSink struct{ spool *Spool }

func (s spoolSink) File(name string, mode int64, size int64) (io.WriteCloser, error) {
	s.spool.Files = append(s.spool.Files, size)
	s.spool.Names = append(s.spool.Names, name)
	s.spool.Modes = append(s.spool.Modes, mode)
	s.spool.Contents = append(s.spool.Contents, nil)
	return &contentWriter{dst: &s.spool.Contents[len(s.spool.Contents)-1]}, nil
}

func (spoolSink) Mkdir(string) error { return nil }

type contentWriter struct{ dst *[]byte }

func (w *contentWriter) Write(p []byte) (int, error) {
	*w.dst = append(*w.dst, p...)
	return len(p), nil
}
func (w *contentWriter) Close() error { return nil }

// spoolJobFiles serves SPOOL_JOB_FILES_WITH_PERMS as the schedd does for
// a remote submitter: the version and job count, the PROC_IDs, then a
// file-transfer download per job, each ended with the TransferAck
// exchange. The files are counted and discarded.
func (f *Schedd) spoolJobFiles(ctx context.Context, c *cedarserver.Conn) error {
	f.mu.Lock()
	f.spooling++
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.spooling--
		if f.spooling == 0 {
			f.spoolIdleCond().Broadcast()
		}
		f.mu.Unlock()
	}()
	in := message.NewMessageFromStream(c.Stream)
	if _, err := in.GetString(ctx); err != nil { // version
		return err
	}
	jobs, err := in.GetInt32(ctx)
	if err != nil {
		return err
	}
	ids := message.NewMessageFromStream(c.Stream)
	spool := Spool{Jobs: int(jobs), User: c.AuthorizationUser()}
	for range jobs {
		cluster, err := ids.GetInt32(ctx)
		if err != nil {
			return err
		}
		proc, err := ids.GetInt32(ctx)
		if err != nil {
			return err
		}
		spool.IDs = append(spool.IDs, fmt.Sprintf("%d.%d", cluster, proc))
	}
	for range jobs {
		if _, err := filetransfer.ReceiveStream(ctx, c.Stream, spoolSink{&spool}, filetransfer.Options{ReceiveAck: true}); err != nil {
			return err
		}
	}
	f.mu.Lock()
	f.spools = append(f.spools, spool)
	if f.queueSubmitted {
		f.releaseSpooled(spool.IDs)
	}
	f.mu.Unlock()
	return nil
}
