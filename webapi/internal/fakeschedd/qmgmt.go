package fakeschedd

import (
	"context"
	"fmt"
	"io"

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
}

// Spool is one SPOOL_JOB_FILES_WITH_PERMS request: the jobs it named and
// the size of each file it sent.
type Spool struct {
	Jobs  int
	Files []int64
}

// SubmittedJobs is every ad committed so far, cluster ads included.
func (f *Schedd) SubmittedJobs() []Submitted {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Submitted(nil), f.submitted...)
}

// Spools is every input spool so far.
func (f *Schedd) Spools() []Spool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Spool(nil), f.spools...)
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
// committed. It accepts every write; it is not a policy test.
//
//nolint:gocyclo // one case per operation, as the schedd's do_Q_request
func (f *Schedd) qmgmtWrite(ctx context.Context, c *cedarserver.Conn) error {
	pending := map[[2]int]map[string]string{}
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
			}
			if err := reply(ctx, c, 0); err != nil {
				return err
			}
		case qmgmt.OpNewCluster:
			f.mu.Lock()
			f.nextCluster++
			id := 100 + f.nextCluster
			f.mu.Unlock()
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
			if pending[key] == nil {
				pending[key] = map[string]string{}
			}
			pending[key][name] = value
			if err := reply(ctx, c, 0); err != nil {
				return err
			}
		case qmgmt.OpCommitTransactionNoFlags:
			f.mu.Lock()
			for k, attrs := range pending {
				f.submitted = append(f.submitted, Submitted{Cluster: k[0], Proc: k[1], Attrs: attrs})
			}
			f.mu.Unlock()
			clear(pending)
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

// sizeSink is a filetransfer.Sink that keeps only each file's size.
type sizeSink struct{ sizes *[]int64 }

func (s sizeSink) File(_ string, _ int64, size int64) (io.WriteCloser, error) {
	*s.sizes = append(*s.sizes, size)
	return nopWriteCloser{}, nil
}

func (sizeSink) Mkdir(string) error { return nil }

type nopWriteCloser struct{}

func (nopWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (nopWriteCloser) Close() error                { return nil }

// spoolJobFiles serves SPOOL_JOB_FILES_WITH_PERMS as the schedd does for
// a remote submitter: the version and job count, the PROC_IDs, then a
// file-transfer download per job, each ended with the TransferAck
// exchange. The files are counted and discarded.
func (f *Schedd) spoolJobFiles(ctx context.Context, c *cedarserver.Conn) error {
	in := message.NewMessageFromStream(c.Stream)
	if _, err := in.GetString(ctx); err != nil { // version
		return err
	}
	jobs, err := in.GetInt32(ctx)
	if err != nil {
		return err
	}
	ids := message.NewMessageFromStream(c.Stream)
	for range jobs {
		if _, err := ids.GetInt32(ctx); err != nil {
			return err
		}
		if _, err := ids.GetInt32(ctx); err != nil {
			return err
		}
	}
	spool := Spool{Jobs: int(jobs)}
	for range jobs {
		if _, err := filetransfer.ReceiveStream(ctx, c.Stream, sizeSink{&spool.Files}, filetransfer.Options{ReceiveAck: true}); err != nil {
			return err
		}
	}
	f.mu.Lock()
	f.spools = append(f.spools, spool)
	f.mu.Unlock()
	return nil
}
