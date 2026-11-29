package tracehook

import (
	"context"
	"time"
)

// QueueOp is one job-queue (QMGMT) operation on a schedd connection, for
// Hooks.QueueOp.
type QueueOp struct {
	// Op names the operation: "GetCapabilities", "SetEffectiveOwner",
	// "BeginTransaction", "NewCluster", "NewProc", "SetAttributes",
	// "SetJobFactory", "SendMaterializeData", "CommitTransaction" or
	// "AbortTransaction". "SetAttributes" is a batch: every attribute
	// sent to one ad, counted rather than reported one by one.
	Op string
	// Code is the QMGMT operation number (qmgmt.OpNewCluster and so on);
	// for a batch, the one each of its attributes was sent with.
	Code int
}

// QueueOpResult is what a queue operation did. It counts what was sent and
// never carries it: an attribute's value can be anything a user wrote.
type QueueOpResult struct {
	// Err is the operation's error, nil on success.
	Err error
	// Attributes is how many attributes a batch sent, and Bytes the length
	// of their names and values together.
	Attributes int
	Bytes      int64
}

// QueueOpTrace is a queue operation in progress. The zero value, which
// StartQueueOp returns when nothing is installed, does nothing.
type QueueOpTrace struct{ finish func(QueueOpResult) }

// StartQueueOp reports the start of a queue operation to the installed
// QueueOp hook. parent is the context the connection's command is traced
// under (see Connect); a nil parent reports nothing.
func StartQueueOp(parent context.Context, op QueueOp) QueueOpTrace {
	if parent == nil {
		return QueueOpTrace{}
	}
	h := installed.Load()
	if h == nil || h.QueueOp == nil {
		return QueueOpTrace{}
	}
	return QueueOpTrace{finish: h.QueueOp(parent, op)}
}

// End reports the operation's outcome.
func (t QueueOpTrace) End(res QueueOpResult) {
	if t.finish != nil {
		t.finish(res)
	}
}

// Direction is which way a file-transfer session moves files, seen from
// this side.
type Direction uint8

const (
	// Upload sends files to the daemon: spooling a job's input.
	Upload Direction = iota + 1
	// Download receives files from it: fetching a job's sandbox.
	Download
)

func (d Direction) String() string {
	switch d {
	case Upload:
		return "upload"
	case Download:
		return "download"
	}
	return "unknown"
}

// TransferSession is one file-transfer session over a CEDAR connection,
// for Hooks.Transfer: every file of every job one command moves.
type TransferSession struct {
	Direction Direction
	// Jobs is how many jobs' files the session moves: the jobs spooled, or
	// the jobs whose sandboxes the schedd said it would send.
	Jobs int
	// Protocol is how the files move: "cedar" for HTCondor's file
	// transfer protocol on the command's own connection.
	Protocol string
}

// TransferFile is one file a session moved: its size and how long it took,
// never its name.
type TransferFile struct {
	Bytes    int64
	Duration time.Duration
}

// TransferResult is what a session did: how many files and bytes it
// moved, and its error.
type TransferResult struct {
	Files int
	Bytes int64
	Err   error
}

// TransferHooks is what Hooks.Transfer returns for a session it traces.
// Either may be nil.
type TransferHooks struct {
	// File is called for each file, as it completes. A session can move
	// thousands; the hook decides how many to keep.
	File func(TransferFile)
	// End is called once, when the session ends.
	End func(TransferResult)
}

// TransferTrace is a file-transfer session in progress. A nil
// *TransferTrace, which StartTransfer returns when nothing is installed,
// does nothing.
type TransferTrace struct {
	hooks TransferHooks
	files int
	bytes int64
}

// StartTransfer reports the start of a file-transfer session to the
// installed Transfer hook, and returns nil when there is none. parent is
// the context the session's command is traced under (see Connect).
func StartTransfer(parent context.Context, s TransferSession) *TransferTrace {
	if parent == nil {
		return nil
	}
	h := installed.Load()
	if h == nil || h.Transfer == nil {
		return nil
	}
	hooks := h.Transfer(parent, s)
	if hooks.File == nil && hooks.End == nil {
		return nil
	}
	return &TransferTrace{hooks: hooks}
}

// File records one file the session moved. It has the signature of
// filetransfer.Options.OnFile.
func (t *TransferTrace) File(bytes int64, d time.Duration) {
	if t == nil {
		return
	}
	t.files++
	t.bytes += bytes
	if t.hooks.File != nil {
		t.hooks.File(TransferFile{Bytes: bytes, Duration: d})
	}
}

// End reports the session's outcome: the files and bytes File recorded,
// and err.
func (t *TransferTrace) End(err error) {
	if t == nil || t.hooks.End == nil {
		return
	}
	t.hooks.End(TransferResult{Files: t.files, Bytes: t.bytes, Err: err})
}

// StepResult is what a step did: how many things it produced (0 when it
// counts nothing), and its error.
type StepResult struct {
	Count int
	Err   error
}

// StepTrace is a step in progress. The zero value, which StartStep returns
// when nothing is installed, does nothing.
type StepTrace struct{ finish func(StepResult) }

// StartStep reports the start of a step that is not a CEDAR command --
// "htcondor.submit.parse", "htcondor.submit.generate" -- to the installed
// Step hook, under ctx.
func StartStep(ctx context.Context, name string) StepTrace {
	h := installed.Load()
	if h == nil || h.Step == nil {
		return StepTrace{}
	}
	return StepTrace{finish: h.Step(ctx, name)}
}

// End reports the step's outcome.
func (t StepTrace) End(res StepResult) {
	if t.finish != nil {
		t.finish(res)
	}
}
