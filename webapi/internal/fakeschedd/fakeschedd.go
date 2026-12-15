// Package fakeschedd is a CEDAR schedd for tests: a fixed set of job,
// history and epoch ads behind the commands the job read and action
// paths use.
package fakeschedd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/message"
	"github.com/htcondor/cedar/rpctrace"
	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"

	"github.com/htcondor/golang-htcondor/filetransfer"
)

// Schedd answers QUERY_JOB_ADS(_WITH_AUTH), QUERY_SCHEDD_HISTORY,
// ACT_ON_JOBS and TRANSFER_DATA_WITH_PERMS by evaluating the request's constraint against its ads the
// way the real schedd does, and DC_NOP / DC_NOP_READ, which identity
// resolution pings. It also answers QUERY_STARTD_ADS from slot ads added
// with AddStartds, so its address can stand in for a collector. It
// applies NO owner filter of its own, which
// is the property that matters to an owner-scoping test: a real schedd
// does not filter job-ad reads by owner either, so whatever this returns
// is exactly what the constraint the client sent admits.
//
// It also takes submissions: the QMGMT_WRITE_CMD queue transaction a
// submit sends and the SPOOL_JOB_FILES_WITH_PERMS spool that follows (see
// SubmittedJobs and Spools).
//
// It authenticates TOKEN only, verified with the pool signing key it was
// started with.
type Schedd struct {
	addr string

	mu      sync.Mutex
	jobs    []*classad.ClassAd
	history []*classad.ClassAd
	epochs  []*classad.ClassAd
	// startds are slot ads, for a test that points its collector here.
	startds []*classad.ClassAd
	// startdQueries counts QUERY_STARTD_ADS requests.
	startdQueries int
	// actedOn is every job id an ACT_ON_JOBS request matched.
	actedOn []string
	// sandboxes holds each job's output files, by "cluster.proc".
	sandboxes map[string][]SandboxFile
	// jobQueries counts QUERY_JOB_ADS requests and lastConstraint is the
	// constraint of the latest one.
	jobQueries     int
	lastConstraint string
	// historyQueries counts QUERY_SCHEDD_HISTORY requests and
	// lastHistoryConstraint is the constraint of the latest one.
	historyQueries        int
	lastHistoryConstraint string
	// transfers is every sandbox download request.
	transfers []Transfer

	// refuseRead makes the schedd refuse every READ-level command; see
	// RefuseRead.
	refuseRead atomic.Bool

	// traces is every command the cedar server dispatched, as its
	// TraceCommand hook saw it.
	traces []ServerTrace

	// submitted is every ad a QMGMT commit committed, spools every input
	// spool, and nextCluster the last cluster id handed out, less 100.
	submitted   []Submitted
	edits       []Edit
	spools      []Spool
	nextCluster int
	// spooling counts spool handlers still running, and spoolIdle (on mu)
	// is broadcast when it drops to zero; see Spools.
	spooling  int
	spoolIdle *sync.Cond
	// queueSubmitted puts committed jobs in the queue; see
	// QueueSubmissions.
	queueSubmitted bool
	// schedds are schedd ads, for a test that points its collector here.
	schedds []*classad.ClassAd

	// config answers DC_CONFIG_VAL once SetConfig has set it, by
	// upper-cased name; configReads is every name asked, in order.
	config      map[string]string
	configReads []string
}

// ServerTrace is a command the schedd's cedar server dispatched, as the
// server's TraceCommand hook saw it: the command, the trace context the
// client sent in the security handshake, and whether the server trusted
// it as its parent.
type ServerTrace struct {
	Command int
	Trace   rpctrace.TraceContext
	Trusted bool
}

// ServerTraces is every command dispatched so far, in order.
func (f *Schedd) ServerTraces() []ServerTrace {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ServerTrace(nil), f.traces...)
}

// WaitServerTraces returns the dispatched commands once there are at least
// n of them, or whatever has arrived after a few seconds. The server runs its
// TraceCommand hook on its own goroutine, so a client that has already closed
// can get here before the hook has recorded its command.
func (f *Schedd) WaitServerTraces(n int) []ServerTrace {
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := f.ServerTraces()
		if len(got) >= n || time.Now().After(deadline) {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// JobAd builds a minimal job ad.
func JobAd(cluster, proc int, owner string, status int) *classad.ClassAd {
	ad := classad.New()
	ad.InsertAttr("ClusterId", int64(cluster))
	ad.InsertAttr("ProcId", int64(proc))
	ad.InsertAttrString("Owner", owner)
	ad.InsertAttr("JobStatus", int64(status))
	return ad
}

// Start runs a fake schedd for the life of the test. keyFile is the pool
// signing key (its basename is the key id), trustDomain the token issuer
// it accepts.
func Start(t testing.TB, keyFile, trustDomain string) *Schedd {
	t.Helper()
	f := &Schedd{}
	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // test-only loopback listener
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	sec := &security.SecurityConfig{
		AuthMethods:             []security.AuthMethod{security.AuthToken},
		Authentication:          security.SecurityRequired,
		CryptoMethods:           []security.CryptoMethod{security.CryptoAES},
		Encryption:              security.SecurityOptional,
		Integrity:               security.SecurityOptional,
		TrustDomain:             trustDomain,
		TokenPoolSigningKeyFile: keyFile,
		SessionCache:            security.NewSessionCache(),
	}
	srv := cedarserver.New(sec)
	// Refused READ commands are answered DENIED in the post-auth reply, as
	// a real schedd answers them, so a ping sees the refusal too.
	srv.Authorizer = func(perm, _, _ string) bool {
		return perm != "READ" || !f.refuseRead.Load()
	}
	// Recording what the server's trace hook sees also makes the server
	// read the trace context a client sends: it does only when a hook is
	// set.
	srv.TraceCommand = func(ctx context.Context, cmd cedarserver.TracedCommand) (context.Context, func(cedarserver.TraceResult)) {
		f.mu.Lock()
		f.traces = append(f.traces, ServerTrace{Command: cmd.Command, Trace: cmd.Trace, Trusted: cmd.Trusted})
		f.mu.Unlock()
		return ctx, nil
	}
	nop := func(context.Context, *cedarserver.Conn) error { return nil }
	srv.Handle(commands.DC_NOP, nop, "ALLOW")
	srv.Handle(commands.DC_NOP_READ, nop, "READ")
	srv.Handle(commands.QUERY_JOB_ADS, f.queryJobs, "READ")
	srv.Handle(commands.QUERY_JOB_ADS_WITH_AUTH, f.queryJobs, "READ")
	srv.Handle(commands.QUERY_SCHEDD_HISTORY, f.queryHistory, "READ")
	srv.Handle(commands.QUERY_STARTD_ADS, f.queryStartds, "READ")
	srv.Handle(commands.QUERY_SCHEDD_ADS, f.querySchedds, "READ")
	srv.Handle(commands.ACT_ON_JOBS, f.actOnJobs, "WRITE")
	srv.Handle(commands.TRANSFER_DATA_WITH_PERMS, f.transferData, "WRITE")
	srv.Handle(commands.QMGMT_WRITE_CMD, f.qmgmtWrite, "WRITE")
	srv.Handle(commands.SPOOL_JOB_FILES_WITH_PERMS, f.spoolJobFiles, "WRITE")
	srv.Handle(commands.DC_CONFIG_VAL, f.configVal, "READ")
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(ctx, ln) }()
	t.Cleanup(func() { cancel(); _ = ln.Close() })
	f.addr = fmt.Sprintf("<%s>", ln.Addr().String())
	return f
}

// Addr is the schedd's sinful string.
func (f *Schedd) Addr() string { return f.addr }

// RefuseRead makes the schedd refuse every READ-level command (DC_NOP_READ
// and the job and history queries) while still authenticating callers
// and answering DC_NOP, as a schedd whose READ authorization excludes the
// caller does. It applies to every caller.
func (f *Schedd) RefuseRead(refuse bool) { f.refuseRead.Store(refuse) }

// AddJobs adds ads to the queue.
func (f *Schedd) AddJobs(ads ...*classad.ClassAd) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobs = append(f.jobs, ads...)
}

// AddHistory adds ads to the job history.
func (f *Schedd) AddHistory(ads ...*classad.ClassAd) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.history = append(f.history, ads...)
}

// AddEpochs adds ads to the epoch history (HistoryRecordSource JOB_EPOCH).
func (f *Schedd) AddEpochs(ads ...*classad.ClassAd) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.epochs = append(f.epochs, ads...)
}

// SandboxFile is one file in a job's output sandbox. Open supplies its
// Size bytes each time the sandbox is transferred.
type SandboxFile struct {
	Name string
	Size int64
	Open func() io.ReadCloser
}

// AddSandbox sets the output files TRANSFER_DATA_WITH_PERMS sends for job
// cluster.proc.
func (f *Schedd) AddSandbox(cluster, proc int, files ...SandboxFile) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sandboxes == nil {
		f.sandboxes = map[string][]SandboxFile{}
	}
	f.sandboxes[fmt.Sprintf("%d.%d", cluster, proc)] = files
}

// JobQueries reports how many job-ad queries the schedd has answered and
// the constraint of the latest.
func (f *Schedd) JobQueries() (int, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.jobQueries, f.lastConstraint
}

// HistoryQueries reports how many history queries (job history or
// epochs) the schedd has answered and the constraint of the latest.
func (f *Schedd) HistoryQueries() (int, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.historyQueries, f.lastHistoryConstraint
}

// ActedOn returns the "cluster.proc" ids ACT_ON_JOBS has acted on so far.
func (f *Schedd) ActedOn() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.actedOn...)
}

// epochRecords is the epoch history as the schedd's backwards scan
// returns it: newest first, and only the record kinds asked for --
// HistoryAdTypeFilter, else run instances (EPOCH), the condor_history
// helper's default. The schedd selects by the record's banner, whose name
// it also writes into the record as EpochAdType; a record with no
// EpochAdType is kept, so fixtures written before this filter still read.
func epochRecords(set []*classad.ClassAd, req *classad.ClassAd) []*classad.ClassAd {
	types := map[string]bool{"EPOCH": true}
	if filter, ok := req.EvaluateAttrString("HistoryAdTypeFilter"); ok && filter != "" {
		types = map[string]bool{}
		for _, t := range strings.Split(filter, ",") {
			types[strings.ToUpper(strings.TrimSpace(t))] = true
		}
	}
	out := make([]*classad.ClassAd, 0, len(set))
	for i := len(set) - 1; i >= 0; i-- {
		typ, ok := set[i].EvaluateAttrString("EpochAdType")
		if ok && !types[strings.ToUpper(typ)] && !types["ALL"] {
			continue
		}
		out = append(out, set[i])
	}
	return out
}

// limited is ads cut to the request's NumJobMatches, as the schedd stops.
func limited(ads []*classad.ClassAd, req *classad.ClassAd) []*classad.ClassAd {
	if n, ok := req.EvaluateAttrInt("NumJobMatches"); ok && n >= 0 && int64(len(ads)) > n {
		return ads[:n]
	}
	return ads
}

// projected is ads cut to the request's Projection, as the schedd sends
// them; no projection is every attribute.
func projected(ads []*classad.ClassAd, req *classad.ClassAd) []*classad.ClassAd {
	list, ok := req.EvaluateAttrString("Projection")
	if !ok || strings.TrimSpace(list) == "" {
		return ads
	}
	out := make([]*classad.ClassAd, 0, len(ads))
	for _, ad := range ads {
		p := classad.New()
		for _, name := range strings.Split(list, ",") {
			name = strings.TrimSpace(name)
			if e, ok := ad.Lookup(name); ok {
				_ = p.Set(name, e)
			}
		}
		out = append(out, p)
	}
	return out
}

// snapshot copies ads for a reply written after f.mu is let go. f.mu is
// held. A queued job's ad is edited in place under f.mu -- a spool
// handler finishing after its client has its ack releases the job and
// deletes HoldReasonCode -- and a ClassAd is not safe to read while it is
// written. Serialized live, an attribute deleted between the count and
// the expressions also leaves the reply one expression short. The copies
// share the attributes' expressions, which a write replaces rather than
// changes.
func snapshot(ads []*classad.ClassAd) []*classad.ClassAd {
	out := make([]*classad.ClassAd, 0, len(ads))
	for _, ad := range ads {
		c := classad.New()
		for _, name := range ad.GetAttributes() {
			if e, ok := ad.Lookup(name); ok {
				c.InsertExpr(name, e)
			}
		}
		out = append(out, c)
	}
	return out
}

// matching returns the ads in set that constraint admits. A missing
// constraint admits everything, as on the real schedd.
func matching(set []*classad.ClassAd, constraint *classad.Expr) []*classad.ClassAd {
	var out []*classad.ClassAd
	for _, ad := range set {
		if constraint != nil {
			if ok, _ := constraint.Eval(ad).BoolValue(); !ok {
				continue
			}
		}
		out = append(out, ad)
	}
	return out
}

func readRequest(ctx context.Context, c *cedarserver.Conn) (*classad.ClassAd, error) {
	return message.NewMessageFromStream(c.Stream).GetClassAd(ctx)
}

func sendAd(ctx context.Context, c *cedarserver.Conn, ad *classad.ClassAd) error {
	m := message.NewMessageForStream(c.Stream)
	if err := m.PutClassAd(ctx, ad); err != nil {
		return err
	}
	return m.FinishMessage(ctx)
}

func (f *Schedd) queryJobs(ctx context.Context, c *cedarserver.Conn) error {
	req, err := readRequest(ctx, c)
	if err != nil {
		return err
	}
	constraint, _ := req.Lookup("Requirements")
	f.mu.Lock()
	ads := snapshot(projected(matching(f.jobs, constraint), req))
	f.jobQueries++
	if constraint != nil {
		f.lastConstraint = constraint.String()
	}
	f.mu.Unlock()
	for _, ad := range ads {
		if err := sendAd(ctx, c, ad); err != nil {
			return err
		}
	}
	final := classad.New()
	final.InsertAttr("Owner", 0)
	return sendAd(ctx, c, final)
}

// AddStartds adds slot ads, answered to QUERY_STARTD_ADS the way a
// collector answers it, so the same address can stand in for a collector.
func (f *Schedd) AddStartds(ads ...*classad.ClassAd) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.startds = append(f.startds, ads...)
}

// StartdQueries is how many QUERY_STARTD_ADS requests have arrived.
func (f *Schedd) StartdQueries() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.startdQueries
}

// SetConfig makes the schedd answer DC_CONFIG_VAL from values, as daemon
// core does: a parameter's expanded value followed by the name it was
// found under, where it was set, its default and a use count, or a lone
// empty value for a parameter it does not have; and "?names:<pattern>"
// with the names matching pattern, without regard to case. Until it is
// called the schedd refuses DC_CONFIG_VAL.
func (f *Schedd) SetConfig(values map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.config = map[string]string{}
	for k, v := range values {
		f.config[strings.ToUpper(k)] = v
	}
}

// ConfigReads is every DC_CONFIG_VAL request so far, in order: a
// parameter name, or "?names:<pattern>".
func (f *Schedd) ConfigReads() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.configReads...)
}

func (f *Schedd) configVal(ctx context.Context, c *cedarserver.Conn) error {
	name, err := message.NewMessageFromStream(c.Stream).GetString(ctx)
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.configReads = append(f.configReads, name)
	cfg := f.config
	var reply []string
	switch {
	case cfg == nil:
	case strings.HasPrefix(name, "?names:"):
		re, rerr := regexp.Compile("(?i)" + strings.TrimPrefix(name, "?names:"))
		if rerr != nil {
			reply = []string{"!error:regex:0: error code 1"}
			break
		}
		for k := range cfg {
			if re.MatchString(k) {
				reply = append(reply, k)
			}
		}
		if len(reply) == 0 {
			reply = []string{""}
		}
	default:
		v, ok := cfg[strings.ToUpper(name)]
		if !ok {
			reply = []string{""}
			break
		}
		reply = []string{v, strings.ToUpper(name) + " = " + v, "/etc/condor/condor_config.local, line 1", "", "1"}
	}
	f.mu.Unlock()
	if cfg == nil {
		return errors.New("DC_CONFIG_VAL is not answered until SetConfig")
	}
	out := message.NewMessageForStream(c.Stream)
	for _, r := range reply {
		if err := out.PutString(ctx, r); err != nil {
			return err
		}
	}
	return out.FinishMessage(ctx)
}

// AddSchedds adds schedd ads, answered to QUERY_SCHEDD_ADS as a
// collector answers it.
func (f *Schedd) AddSchedds(ads ...*classad.ClassAd) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.schedds = append(f.schedds, ads...)
}

// queryStartds answers as a collector does: every matching ad in ONE
// message, each preceded by a non-zero "more" flag, then a zero.
func (f *Schedd) queryStartds(ctx context.Context, c *cedarserver.Conn) error {
	return f.queryCollector(ctx, c, &f.startds, &f.startdQueries)
}

func (f *Schedd) querySchedds(ctx context.Context, c *cedarserver.Conn) error {
	var n int
	return f.queryCollector(ctx, c, &f.schedds, &n)
}

func (f *Schedd) queryCollector(ctx context.Context, c *cedarserver.Conn, set *[]*classad.ClassAd, count *int) error {
	req, err := readRequest(ctx, c)
	if err != nil {
		return err
	}
	constraint, _ := req.Lookup("Requirements")
	f.mu.Lock()
	ads := snapshot(matching(*set, constraint))
	*count++
	f.mu.Unlock()
	m := message.NewMessageForStream(c.Stream)
	for _, ad := range ads {
		if err := m.PutInt32(ctx, 1); err != nil {
			return err
		}
		if err := m.PutClassAd(ctx, ad); err != nil {
			return err
		}
	}
	if err := m.PutInt32(ctx, 0); err != nil {
		return err
	}
	return m.FinishMessage(ctx)
}

func (f *Schedd) queryHistory(ctx context.Context, c *cedarserver.Conn) error {
	req, err := readRequest(ctx, c)
	if err != nil {
		return err
	}
	constraint, _ := req.Lookup("Requirements")
	source, _ := req.EvaluateAttrString("HistoryRecordSource")
	f.mu.Lock()
	f.historyQueries++
	if constraint != nil {
		f.lastHistoryConstraint = constraint.String()
	}
	set := f.history
	if source == "JOB_EPOCH" {
		set = f.epochs
	}
	// The schedd scans newest first and stops after ScanLimit records,
	// whether or not anything matched; the most recently added records
	// are the newest. AdCount in the closing ad is how many it examined.
	if scanLimit, ok := req.EvaluateAttrInt("ScanLimit"); ok && scanLimit > 0 && int64(len(set)) > scanLimit {
		set = set[int64(len(set))-scanLimit:]
	}
	scanned := len(set)
	if source == "JOB_EPOCH" {
		set = epochRecords(set, req)
	}
	ads := matching(set, constraint)
	if source == "JOB_EPOCH" {
		ads = projected(limited(ads, req), req)
	}
	ads = snapshot(ads)
	f.mu.Unlock()
	for _, ad := range ads {
		if err := sendAd(ctx, c, ad); err != nil {
			return err
		}
	}
	final := classad.New()
	final.InsertAttr("Owner", 0)
	final.InsertAttr("NumMatches", int64(len(ads)))
	final.InsertAttr("MalformedAds", 0)
	final.InsertAttr("AdCount", int64(scanned))
	return sendAd(ctx, c, final)
}

// actOnJobs records every job the constraint matches as acted on (hold,
// release or remove -- the fake does not care which) and reports the
// count the way the schedd does: ActionResult OK and the commit
// handshake when something matched, a refusal with zero counts when
// nothing did.
func (f *Schedd) actOnJobs(ctx context.Context, c *cedarserver.Conn) error {
	req, err := readRequest(ctx, c)
	if err != nil {
		return err
	}
	constraint, _ := req.Lookup("ActionConstraint")
	var ads []*classad.ClassAd
	f.mu.Lock()
	if constraint != nil {
		ads = matching(f.jobs, constraint)
	}
	for _, ad := range ads {
		cluster, _ := ad.EvaluateAttrInt("ClusterId")
		proc, _ := ad.EvaluateAttrInt("ProcId")
		f.actedOn = append(f.actedOn, fmt.Sprintf("%d.%d", cluster, proc))
	}
	f.mu.Unlock()

	result := classad.New()
	result.InsertAttr("result_total_1", int64(len(ads)))
	if len(ads) == 0 {
		result.InsertAttr("ActionResult", 0)
		return sendAd(ctx, c, result)
	}
	result.InsertAttr("ActionResult", 1)
	if err := sendAd(ctx, c, result); err != nil {
		return err
	}
	if _, err := message.NewMessageFromStream(c.Stream).GetInt(ctx); err != nil {
		return err
	}
	m := message.NewMessageForStream(c.Stream)
	if err := m.PutInt(ctx, 1); err != nil {
		return err
	}
	return m.FinishMessage(ctx)
}

// Transfer is one sandbox download (TRANSFER_DATA_WITH_PERMS) request:
// who asked, with what authorization limits, and for which jobs.
type Transfer struct {
	User       string
	Limits     []string
	Constraint string
}

// Transfers returns the sandbox download requests made so far.
func (f *Schedd) Transfers() []Transfer {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Transfer(nil), f.transfers...)
}

// transferData answers TRANSFER_DATA_WITH_PERMS the way the schedd does
// for a tool fetching output: the count of matching jobs, then each job's
// ad followed by a file-transfer upload of its sandbox, then the tool's
// OK reply.
func (f *Schedd) transferData(ctx context.Context, c *cedarserver.Conn) error {
	in := message.NewMessageFromStream(c.Stream)
	if _, err := in.GetString(ctx); err != nil { // version
		return err
	}
	text, err := in.GetString(ctx)
	if err != nil {
		return err
	}
	constraint, err := classad.ParseExpr(text)
	if err != nil {
		return err
	}
	f.mu.Lock()
	ads := snapshot(matching(f.jobs, constraint))
	f.transfers = append(f.transfers, Transfer{User: c.AuthorizationUser(), Limits: c.AuthorizationLimits(), Constraint: text})
	f.mu.Unlock()

	out := message.NewMessageForStream(c.Stream)
	if err := out.PutInt32(ctx, int32(len(ads))); err != nil { //nolint:gosec // a test queue is small
		return err
	}
	if err := out.FinishMessage(ctx); err != nil {
		return err
	}
	opts := filetransfer.Options{}
	for _, ad := range ads {
		if err := sendAd(ctx, c, ad); err != nil {
			return err
		}
		cluster, _ := ad.EvaluateAttrInt("ClusterId")
		proc, _ := ad.EvaluateAttrInt("ProcId")
		f.mu.Lock()
		files := f.sandboxes[fmt.Sprintf("%d.%d", cluster, proc)]
		f.mu.Unlock()
		var size int64
		for _, sf := range files {
			size += sf.Size
		}
		if err := filetransfer.SendPreamble(ctx, c.Stream, size, false, opts); err != nil {
			return err
		}
		state := &filetransfer.SendState{}
		for _, sf := range files {
			open := sf.Open
			spec := filetransfer.FileSpec{
				WireName: sf.Name,
				Mode:     0o644,
				Size:     sf.Size,
				Open:     func() (io.ReadCloser, error) { return open(), nil },
			}
			if err := filetransfer.SendFile(ctx, c.Stream, spec, state, opts); err != nil {
				return err
			}
		}
		// The tool's receiver performs no TransferAck exchange, so
		// CommandFinished alone ends this job's files.
		done := message.NewMessageForStream(c.Stream)
		if err := done.PutInt32(ctx, int32(filetransfer.CmdFinished)); err != nil {
			return err
		}
		if err := done.FinishMessage(ctx); err != nil {
			return err
		}
	}
	_, err = message.NewMessageFromStream(c.Stream).GetInt32(ctx)
	return err
}
