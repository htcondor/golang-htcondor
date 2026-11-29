package htcondor

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/client"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/message"
	"github.com/htcondor/cedar/stream"
	"github.com/htcondor/golang-htcondor/filetransfer"
	"github.com/htcondor/golang-htcondor/internal/nullfile"
	"github.com/htcondor/golang-htcondor/tracehook"
	"github.com/htcondor/golang-htcondor/version"
)

// ftOpts is the shared file-transfer wire configuration for the tool-side
// spool/receive paths. Logging is routed to the standard logger to preserve the
// long-standing per-file log output.
var ftOpts = filetransfer.Options{Logf: log.Printf}

// procID represents a job ID (cluster.proc)
type procID struct {
	cluster int32
	proc    int32
}

// ReceiveJobSandbox downloads job output files (sandbox) from the schedd for jobs matching the constraint.
// The files are written to a tar archive via the provided writer.
// This method starts the transfer in a goroutine and returns immediately.
// The caller should read from the returned channel to get the final result.
//
// Protocol (based on DCSchedd::receiveJobSandbox in reference/dc_schedd.cpp):
//  1. Connect to schedd and send TRANSFER_DATA_WITH_PERMS command
//  2. Perform DC_AUTHENTICATE handshake
//  3. Send version string (CondorVersion())
//  4. Send constraint expression
//  5. EOM
//  6. Receive number of matching jobs (int)
//  7. EOM
//  8. For each job:
//     a. Receive job ClassAd
//     b. EOM
//     c. Initialize FileTransfer with job ad
//     d. Call FileTransfer.DownloadFiles() to receive files
//     e. Files are sent using HTCondor's file transfer protocol
//  9. Send OK reply (int = 0)
//  10. EOM
//
// constraint: ClassAd constraint expression to select jobs (e.g., "ClusterId == 123")
// w: Writer where the tar archive will be written
// Returns: A channel that will receive the error result (nil on success)
func (s *Schedd) ReceiveJobSandbox(ctx context.Context, constraint string, w io.Writer) <-chan error {
	return s.ReceiveJobSandboxWithOptions(ctx, constraint, w, SandboxOptions{})
}

// SandboxOptions tunes a sandbox download.
type SandboxOptions struct {
	// OnPreamble, if set, is called with the size a job's sender
	// advertised, before any of that job's files arrive. Returning an
	// error aborts the download.
	//
	// Called once PER JOB, because one constraint can match many and each
	// sends its own preamble. A caller enforcing a size limit on a single
	// job gets one call; one downloading a whole cluster gets the chance
	// to refuse at each job in turn, having already received the ones
	// before it.
	//
	// known is false when the sender advertised no size (a peer predating
	// 8.1.0), and size is then 0 rather than meaning an empty sandbox.
	OnPreamble func(size int64, known bool) error

	// OnJobCount, if set, is called with the number of jobs the
	// constraint matched, before any of them is received. Returning an
	// error aborts the download.
	//
	// Worth checking, because a constraint matching NOTHING is not an
	// error here: the loop runs zero times and the caller gets a valid,
	// empty archive. So a job that does not exist, or is not the
	// caller's, is otherwise indistinguishable from one that produced no
	// output. The count also decides whether names are prefixed with
	// "cluster.proc", which a caller reading one job's files needs to
	// know.
	OnJobCount func(count int) error

	// onFile is the trace's per-file hook (tracehook.TransferTrace.File),
	// set by doReceiveJobSandbox when the session is traced.
	onFile func(bytes int64, d time.Duration)
}

// ReceiveJobSandboxWithOptions is ReceiveJobSandbox with per-call options.
func (s *Schedd) ReceiveJobSandboxWithOptions(ctx context.Context, constraint string, w io.Writer, opts SandboxOptions) <-chan error {
	errChan := make(chan error, 1)

	go func() {
		defer close(errChan)
		err := s.doReceiveJobSandbox(ctx, constraint, w, opts)
		errChan <- err
	}()

	return errChan
}

// doReceiveJobSandbox implements the actual transfer logic
func (s *Schedd) doReceiveJobSandbox(ctx context.Context, constraint string, w io.Writer, opts SandboxOptions) (err error) {
	// Get SecurityConfig from context, HTCondor config, or defaults
	secConfig, err := GetSecurityConfigOrDefault(ctx, s.cfg, commands.TRANSFER_DATA_WITH_PERMS, "CLIENT", s.address)
	if err != nil {
		return fmt.Errorf("failed to create security config: %w", err)
	}

	// Connect to schedd and authenticate using cedar client
	// This handles session resumption failures automatically
	htcondorClient, traceCtx, err := tracehook.Connect(ctx, &client.ClientConfig{Address: s.address, Security: secConfig}, tracehook.Options{})
	if err != nil {
		return fmt.Errorf("failed to connect and authenticate to schedd at %s: %w", s.address, err)
	}
	defer func() {
		if cerr := htcondorClient.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("failed to close connection: %w", cerr)
		}
	}()

	// Get CEDAR stream from client
	cedarStream := htcondorClient.GetStream()

	// 3. Send version string
	msg := message.NewMessageForStream(cedarStream)
	if err := msg.PutString(ctx, wireVersionString()); err != nil {
		return fmt.Errorf("failed to send version string: %w", err)
	}

	// 4. Send constraint expression
	if err := msg.PutString(ctx, constraint); err != nil {
		return fmt.Errorf("failed to send constraint: %w", err)
	}

	// 5. EOM
	if err := msg.FinishMessage(ctx); err != nil {
		return fmt.Errorf("failed to finish initial message: %w", err)
	}

	// 6. Receive number of matching jobs
	responseMsg := message.NewMessageFromStream(cedarStream)
	jobCount, err := responseMsg.GetInt32(ctx)
	if err != nil {
		return fmt.Errorf("failed to receive job count: %w", err)
	}
	if opts.OnJobCount != nil {
		if err := opts.OnJobCount(int(jobCount)); err != nil {
			return err
		}
	}

	// One file-transfer session for every job's files, traced under the
	// command.
	tt := tracehook.StartTransfer(traceCtx, tracehook.TransferSession{
		Direction: tracehook.Download, Jobs: int(jobCount), Protocol: "cedar",
	})
	defer func() { tt.End(err) }()
	if tt != nil {
		opts.onFile = tt.File
	}

	// 7. EOM (implicit)

	// Create tar writer
	tarWriter := tar.NewWriter(w)
	defer func() {
		if cerr := tarWriter.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("failed to close tar writer: %w", cerr)
		}
	}()

	// 8. For each job, receive job ad and files
	for i := int32(0); i < jobCount; i++ {
		if err := s.processJobSandbox(ctx, cedarStream, tarWriter, jobCount, i, opts); err != nil {
			return err
		}
	}

	// 9. Send OK reply
	msg = message.NewMessageForStream(cedarStream)
	if err := msg.PutInt32(ctx, 0); err != nil { // 0 = OK
		return fmt.Errorf("failed to send OK reply: %w", err)
	}

	// 10. EOM
	if err := msg.FinishMessage(ctx); err != nil {
		return fmt.Errorf("failed to finish OK reply: %w", err)
	}

	return nil
}

// processJobSandbox handles the reception of a single job's sandbox
func (s *Schedd) processJobSandbox(ctx context.Context, cedarStream *stream.Stream, tarWriter *tar.Writer, jobCount int32, i int32, opts SandboxOptions) error {
	// a. Receive job ClassAd
	responseMsg := message.NewMessageFromStream(cedarStream)
	jobAd, err := responseMsg.GetClassAd(ctx)
	if err != nil {
		return fmt.Errorf("failed to receive job ad %d: %w", i, err)
	}

	// b. EOM (implicit)

	// Get cluster.proc for directory prefix
	clusterExpr, ok := jobAd.Lookup("ClusterId")
	if !ok {
		return fmt.Errorf("job ad %d missing ClusterId", i)
	}
	clusterVal := clusterExpr.Eval(nil)
	clusterID, err := clusterVal.IntValue()
	if err != nil {
		return fmt.Errorf("job ad %d: ClusterId not an integer: %w", i, err)
	}

	procExpr, ok := jobAd.Lookup("ProcId")
	if !ok {
		return fmt.Errorf("job ad %d missing ProcId", i)
	}
	procVal := procExpr.Eval(nil)
	procID, err := procVal.IntValue()
	if err != nil {
		return fmt.Errorf("job ad %d: ProcId not an integer: %w", i, err)
	}

	dirPrefix := fmt.Sprintf("%d.%d", clusterID, procID)
	if jobCount == 1 {
		dirPrefix = ""
	}

	// Get list of transfer output files (if specified)
	var transferOutputFiles map[string]bool
	// Check TransferOutput (standard) and TransferOutputFiles (legacy/internal)
	lookupAttr := "TransferOutput"
	expr, ok := jobAd.Lookup(lookupAttr)
	if !ok {
		lookupAttr = "TransferOutputFiles"
		expr, ok = jobAd.Lookup(lookupAttr)
	}

	if ok {
		val := expr.Eval(nil)
		if str, err := val.StringValue(); err == nil && str != "" {
			fileList := parseFileList(str)
			transferOutputFiles = make(map[string]bool)
			for _, f := range fileList {
				transferOutputFiles[f] = true
				// The sender flattens: an output file the job listed as
				// "results/data.json" arrives named "data.json", which
				// is also how it sits in the schedd's spool. Filtering
				// on the listed name alone dropped every output file
				// with a directory component -- silently, since the
				// sink logs the skip and returns no error, so the
				// caller got a short tarball and no indication of it.
				if base := path.Base(f); base != f {
					transferOutputFiles[base] = true
				}
			}
		}
	}

	// Also add Stdout and Stderr files if they exist and we are
	// filtering. A stream named by the null file has no file to
	// retrieve; the empty name is a separate case -- it means the ad
	// said nothing, not that it said discard -- and is excluded on its
	// own.
	if transferOutputFiles != nil {
		for _, attr := range []string{"Out", "Err"} {
			expr, ok := jobAd.Lookup(attr)
			if !ok {
				continue
			}
			str, err := expr.Eval(nil).StringValue()
			if err != nil || str == "" || nullfile.Is(str) {
				continue
			}
			transferOutputFiles[str] = true
		}
	}

	// Parse TransferOutputRemaps for output file renaming
	var outputRemaps map[string]OutputRemap

	// Try to get TransferOutputRemaps - may be stored as SUBMIT_TransferOutputRemaps
	var remapsStr string
	for _, attrName := range []string{"TransferOutputRemaps", "SUBMIT_TransferOutputRemaps"} {
		if remapsExpr, ok := jobAd.Lookup(attrName); ok {
			val := remapsExpr.Eval(nil)
			if str, err := val.StringValue(); err == nil && str != "" {
				remapsStr = str
				// Strip outer quotes if present (ClassAd string handling artifact)
				// HTCondor stores string values with quotes as part of the value when using SUBMIT_* prefixed attrs
				remapsStr = strings.Trim(remapsStr, "\"")
				break
			}
		}
	}

	if remapsStr != "" {
		remapsList := parseOutputRemaps(remapsStr)
		outputRemaps = buildRemapLookup(remapsList)
	}

	// c-e. Receive files using the shared FileTransfer stream core, which reads
	// the preamble (final_transfer flag + xfer_info ad) and then the per-file
	// loop, writing to a tar-backed sink that applies the output-file filter and
	// remaps. The tool download path performs no final TransferAck (ReceiveAck
	// left false), preserving its long-standing behavior against the schedd.
	if err := s.receiveJobFiles(ctx, cedarStream, tarWriter, dirPrefix, transferOutputFiles, outputRemaps, opts); err != nil {
		return fmt.Errorf("failed to receive files for job %d.%d: %w", clusterID, procID, err)
	}

	return nil
}

// receiveJobFiles receives files for a single job and writes them to the tar
// archive, delegating the wire protocol to filetransfer.ReceiveStream and
// applying the output-file filter, path-traversal guard and output remaps in a
// tar-backed Sink. ReceiveAck is left false to preserve the tool's behavior
// against the schedd's TRANSFER_DATA uploader (which sends no final ack here).
func (s *Schedd) receiveJobFiles(ctx context.Context, cedarStream *stream.Stream, tarWriter *tar.Writer, dirPrefix string, transferOutputFiles map[string]bool, outputRemaps map[string]OutputRemap, opts SandboxOptions) error {
	sink := &tarSink{
		tw:        tarWriter,
		dirPrefix: dirPrefix,
		filter:    transferOutputFiles,
		remaps:    outputRemaps,
	}
	o := ftOpts
	o.OnPreamble = opts.OnPreamble
	o.OnFile = opts.onFile
	_, err := filetransfer.ReceiveStream(ctx, cedarStream, sink, o)
	return err
}

// tarSink is a filetransfer.Sink that writes received files into a tar archive,
// preserving the download-path semantics of the former inline receive loop: an
// optional output-file allow-list, a path-traversal guard, and TransferOutput
// remaps (URL remaps are skipped since those files were transferred elsewhere).
type tarSink struct {
	tw        *tar.Writer
	dirPrefix string
	filter    map[string]bool        // nil => accept all
	remaps    map[string]OutputRemap // nil => no remaps
}

// tarEntryWriter adapts a tar entry to an io.WriteCloser; Close is a no-op since
// the next WriteHeader (or the tar.Writer's own Close) finalizes the entry.
type tarEntryWriter struct{ tw *tar.Writer }

func (w tarEntryWriter) Write(p []byte) (int, error) { return w.tw.Write(p) }
func (w tarEntryWriter) Close() error                { return nil }

func (t *tarSink) File(name string, mode int64, size int64) (io.WriteCloser, error) {
	if t.filter != nil && !t.filter[name] {
		log.Printf("Skipped file %s (not in TransferOutputFiles)", name)
		return nil, nil
	}
	cleanPath := path.Clean(name)
	if strings.HasPrefix(cleanPath, "..") || strings.Contains(cleanPath, "/../") {
		log.Printf("Ignoring file with path traversal: %s", name)
		return nil, nil
	}
	outputPath := cleanPath
	if t.remaps != nil {
		if remappedPath, remap, found := applyOutputRemap(name, t.remaps); found {
			if remap.IsURL {
				log.Printf("Skipping file %s (remapped to URL: %s)", name, remap.Destination)
				return nil, nil
			}
			outputPath = remappedPath
			log.Printf("Remapping output file %s -> %s", name, outputPath)
		}
	}
	tarPath := path.Join(t.dirPrefix, outputPath)
	header := &tar.Header{Name: tarPath, Size: size, Mode: mode, ModTime: time.Now()}
	if err := t.tw.WriteHeader(header); err != nil {
		return nil, fmt.Errorf("failed to write tar header for %s: %w", tarPath, err)
	}
	return tarEntryWriter{tw: t.tw}, nil
}

func (t *tarSink) Mkdir(name string) error {
	cleanPath := path.Clean(name)
	if strings.HasPrefix(cleanPath, "..") || strings.Contains(cleanPath, "/../") {
		log.Printf("Ignoring directory with path traversal: %s", name)
		return nil
	}
	tarPath := path.Join(t.dirPrefix, cleanPath)
	header := &tar.Header{Name: tarPath + "/", Mode: 0755, Typeflag: tar.TypeDir}
	if err := t.tw.WriteHeader(header); err != nil {
		return fmt.Errorf("failed to write tar header for directory %s: %w", tarPath, err)
	}
	return nil
}

// SpoolJobFilesFromFS uploads input files to the schedd for the specified jobs.
// Files are read from the provided filesystem.
//
// The input files to transfer are determined from each job ad's TransferInput attribute.
// If TransferInput is not present, an error is returned.
//
// Protocol (based on DCSchedd::spoolJobFiles in reference/dc_schedd.cpp):
//  1. Connect to schedd and send SPOOL_JOB_FILES_WITH_PERMS command
//  2. Perform DC_AUTHENTICATE handshake
//  3. Send version string (CondorVersion())
//  4. Send number of jobs (int)
//  5. EOM
//  6. For each job, send PROC_ID structure (cluster, proc)
//  7. EOM
//  8. For each job:
//     a. Initialize FileTransfer with job ad
//     b. Call FileTransfer.UploadFiles() to send files
//     c. Files are sent using HTCondor's file transfer protocol
//  9. EOM
//  10. Receive reply (int, 1 = success, 0 = failure)
//  11. EOM
//
// jobAds: Array of job ClassAds containing ClusterId, ProcId, and TransferInput
// fsys: Filesystem containing the files to upload
// Returns: error if the upload fails
func (s *Schedd) SpoolJobFilesFromFS(ctx context.Context, jobAds []*classad.ClassAd, fsys fs.FS) error {
	if err := s.spoolJobFilesFromFS(ctx, jobAds, fsys); err != nil {
		return err
	}
	return s.afterSpool(ctx, jobAds)
}

func (s *Schedd) spoolJobFilesFromFS(ctx context.Context, jobAds []*classad.ClassAd, fsys fs.FS) (err error) {
	if len(jobAds) == 0 {
		return fmt.Errorf("no job ads provided")
	}

	// Extract job IDs and file lists, and validate
	jobIDs := make([]procID, len(jobAds))
	fileLists := make([][]spoolFile, len(jobAds))

	for i, ad := range jobAds {
		// Get ClusterId
		clusterExpr, ok := ad.Lookup("ClusterId")
		if !ok {
			return fmt.Errorf("job ad %d missing ClusterId attribute", i)
		}
		clusterVal := clusterExpr.Eval(nil)
		clusterInt, err := clusterVal.IntValue()
		if err != nil {
			return fmt.Errorf("job ad %d: ClusterId is not an integer: %w", i, err)
		}

		// Get ProcId
		procExpr, ok := ad.Lookup("ProcId")
		if !ok {
			return fmt.Errorf("job ad %d missing ProcId attribute", i)
		}
		procVal := procExpr.Eval(nil)
		procInt, err := procVal.IntValue()
		if err != nil {
			return fmt.Errorf("job ad %d: ProcId is not an integer: %w", i, err)
		}

		//nolint:gosec // ClusterId and ProcId are bounded by HTCondor to int32 range
		jobIDs[i] = procID{cluster: int32(clusterInt), proc: int32(procInt)}

		// Build the per-job file list. Reuse the same logic as the Tar
		// spool path: TransferInput supplies the explicit inputs, and
		// the executable's basename is added when transfer_executable is
		// true (the default). This lets minimal jobs — those whose only
		// transferable file is the executable itself — spool successfully.
		fileSet, skippedURLs := inputFilesAndURLs(ad)
		logSpoolAllowSet(ad, fileSet, skippedURLs)
		if len(fileSet) == 0 {
			// Distinguish the two ways of having nothing to spool. A
			// job whose inputs are all URLs is not misconfigured --
			// the execute node fetches them -- so an error saying
			// "TransferInput is empty" would send whoever reads it
			// looking for the wrong thing.
			if len(skippedURLs) > 0 {
				return fmt.Errorf("job ad %d (job %d.%d): nothing to spool: every entry in TransferInput is a URL (%s), "+
					"which the execute node fetches itself, and the executable is not being transferred",
					i, clusterInt, procInt, strings.Join(skippedURLs, ", "))
			}
			return fmt.Errorf("job ad %d (job %d.%d): no files to spool (TransferInput is empty and TransferExecutable is false or Cmd is unset)", i, clusterInt, procInt)
		}
		fileLists[i] = make([]spoolFile, 0, len(fileSet))
		for source, wire := range fileSet {
			fileLists[i] = append(fileLists[i], spoolFile{source: source, wire: wire})
		}
		// Sort so the wire order is deterministic across goroutine /
		// map-iteration randomness — easier to reason about in logs and
		// tests.
		sort.Slice(fileLists[i], func(a, b int) bool {
			return fileLists[i][a].source < fileLists[i][b].source
		})
	}

	// Prepare security config — pull from context so an HTTP-handler
	// caller's bearer/JWT (set via WithSecurityConfig) is reused, not
	// silently dropped. Sibling paths (NewQmgmtConnection, the receive
	// path at the top of this file) do the same; spooling without it
	// makes the schedd reject the auth handshake with "no compatible
	// tokens available".
	secConfig, err := GetSecurityConfigOrDefault(ctx, s.cfg, commands.SPOOL_JOB_FILES_WITH_PERMS, "CLIENT", s.address)
	if err != nil {
		return fmt.Errorf("failed to build security config: %w", err)
	}

	// Connect to schedd and authenticate using cedar client
	// This handles session resumption failures automatically
	htcondorClient, traceCtx, err := tracehook.Connect(ctx, &client.ClientConfig{Address: s.address, Security: secConfig}, tracehook.Options{})
	if err != nil {
		return fmt.Errorf("failed to connect and authenticate to schedd at %s: %w", s.address, err)
	}
	defer func() {
		if cerr := htcondorClient.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("failed to close connection: %w", cerr)
		}
	}()

	// Get CEDAR stream from client
	cedarStream := htcondorClient.GetStream()

	// 3. Send version string
	msg := message.NewMessageForStream(cedarStream)
	if err := msg.PutString(ctx, wireVersionString()); err != nil {
		return fmt.Errorf("failed to send version string: %w", err)
	}

	// 4. Send number of jobs
	//nolint:gosec // len is bounded by memory, safe to convert to int32
	if err := msg.PutInt32(ctx, int32(len(jobAds))); err != nil {
		return fmt.Errorf("failed to send job count: %w", err)
	}

	// 5. EOM
	if err := msg.FinishMessage(ctx); err != nil {
		return fmt.Errorf("failed to finish initial message: %w", err)
	}

	// 6. Send PROC_ID structures for each job
	msg = message.NewMessageForStream(cedarStream)
	for i, id := range jobIDs {
		if err := msg.PutInt32(ctx, id.cluster); err != nil {
			return fmt.Errorf("failed to send cluster ID for job %d: %w", i, err)
		}
		if err := msg.PutInt32(ctx, id.proc); err != nil {
			return fmt.Errorf("failed to send proc ID for job %d: %w", i, err)
		}
	}

	// 7. EOM
	if err := msg.FinishMessage(ctx); err != nil {
		return fmt.Errorf("failed to finish job IDs message: %w", err)
	}

	// 8. For each job, send files using file transfer protocol, as one
	// traced file-transfer session.
	tt, opts := startSpoolTrace(traceCtx, len(jobAds))
	defer func() { tt.End(err) }()
	for i, ad := range jobAds {
		if err := s.sendJobFiles(ctx, cedarStream, ad, fsys, fileLists[i], jobIDs[i], opts); err != nil {
			return fmt.Errorf("failed to send files for job %d.%d: %w", jobIDs[i].cluster, jobIDs[i].proc, err)
		}
	}

	return nil
}

// startSpoolTrace starts the traced file-transfer session for a spool of
// jobs' input, under the command's trace context, and returns the wire
// options its files are sent with: ftOpts, plus the session's per-file
// hook when it is traced.
func startSpoolTrace(traceCtx context.Context, jobs int) (*tracehook.TransferTrace, filetransfer.Options) {
	opts := ftOpts
	tt := tracehook.StartTransfer(traceCtx, tracehook.TransferSession{
		Direction: tracehook.Upload, Jobs: jobs, Protocol: "cedar",
	})
	if tt != nil {
		opts.OnFile = tt.File
	}
	return tt, opts
}

// sendSingleFile sends a single file using the HTCondor file transfer protocol.
// It is a thin adapter over filetransfer.SendFile (the shared stream core):
// fileReader supplies the bytes, and peerGoesAheadAlways/fileIndex are bridged
// into a filetransfer.SendState so the GO_AHEAD_ALWAYS latch carries across a
// job's files exactly as before.
func (s *Schedd) sendSingleFile(ctx context.Context, cedarStream *stream.Stream, fileName string, fileSize int64, fileMode int64, fileReader io.Reader, peerGoesAheadAlways *bool, fileIndex int, opts filetransfer.Options) error {
	state := &filetransfer.SendState{PeerGoesAheadAlways: *peerGoesAheadAlways, FileIndex: fileIndex}
	spec := filetransfer.FileSpec{
		WireName: fileName,
		Mode:     fileMode,
		Size:     fileSize,
		Open:     func() (io.ReadCloser, error) { return io.NopCloser(fileReader), nil },
	}
	err := filetransfer.SendFile(ctx, cedarStream, spec, state, opts)
	*peerGoesAheadAlways = state.PeerGoesAheadAlways
	return err
}

// sendJobFiles sends files for a single job using the HTCondor file transfer protocol
// This implements the file sending portion based on FileTransfer::DoUpload from file_transfer.cpp
//
// Protocol (per FileTransfer::DoUpload):
// 1. Send final_transfer flag (int) - 0 for intermediate, 1 for final
// 2. If peer version >= 8.1.0, send xfer_info ClassAd with ATTR_SANDBOX_SIZE
// 3. EOM
// 4. For each file: send CommandXferFile, filename, file data
// 5. Send CommandFinished
func (s *Schedd) sendJobFiles(ctx context.Context, cedarStream *stream.Stream, _ *classad.ClassAd, fsys fs.FS, fileList []spoolFile, _ procID, opts filetransfer.Options) error {
	// Use provided file list
	inputFiles := fileList

	log.Printf("sendJobFiles: received %d input files to send", len(inputFiles))

	// Build the send plan (intermediate/spool transfer). Each file is opened
	// lazily against fsys as filetransfer.SendStream streams it.
	//
	// Read from the source path, sent under the wire name: for a
	// relative input with a directory component the two differ, because
	// the schedd flattens the committed ad to basenames unless the job
	// set PreserveRelativePaths. See spoolWireName.
	plan := filetransfer.SendPlan{FinalTransfer: false}
	for _, f := range inputFiles {
		info, err := fs.Stat(fsys, f.source)
		if err != nil {
			return fmt.Errorf("failed to stat file %s: %w", f.source, err)
		}
		plan.Files = append(plan.Files, filetransfer.FileSpec{
			WireName: f.wire,
			Mode:     int64(info.Mode().Perm()),
			Size:     info.Size(),
			Open:     func() (io.ReadCloser, error) { return fsys.Open(f.source) },
		})
	}

	return filetransfer.SendStream(ctx, cedarStream, plan, opts)
}

// SpoolJobFilesFromTar uploads input files to the schedd for the specified jobs.
// Files are read from a tar archive.
//
// Protocol: Same as SpoolJobFilesFromFS
//
// The tar archive should be organized as:
//   - For single job: files directly at root (no cluster.proc prefix)
//   - For multiple jobs: cluster.proc/filename (e.g., "123.0/input.txt")
//
// Files are spooled in the order they appear in the tar archive.
// Only files listed in the job's TransferInput are spooled.
// Files for jobs not in jobAds are ignored.
//
// jobAds: Array of job ClassAds containing ClusterId, ProcId, and file transfer attributes
// r: Reader providing the tar archive
// Returns: error if the upload fails
func (s *Schedd) SpoolJobFilesFromTar(ctx context.Context, jobAds []*classad.ClassAd, r io.Reader) error {
	if err := s.spoolJobFilesFromTar(ctx, jobAds, r); err != nil {
		return err
	}
	return s.afterSpool(ctx, jobAds)
}

func (s *Schedd) spoolJobFilesFromTar(ctx context.Context, jobAds []*classad.ClassAd, r io.Reader) (err error) {
	if len(jobAds) == 0 {
		return fmt.Errorf("no job ads provided")
	}

	// Extract job IDs and create job info map
	jobIDs, jobInfoMap, err := parseJobAdsForSpooling(jobAds)
	if err != nil {
		return err
	}

	// Prepare security config from context (see SpoolJobFilesFromFS for
	// the same rationale).
	secConfig, err := GetSecurityConfigOrDefault(ctx, s.cfg, commands.SPOOL_JOB_FILES_WITH_PERMS, "CLIENT", s.address)
	if err != nil {
		return fmt.Errorf("failed to build security config: %w", err)
	}

	// Connect to schedd and authenticate using cedar client
	// This handles session resumption failures automatically
	htcondorClient, traceCtx, err := tracehook.Connect(ctx, &client.ClientConfig{Address: s.address, Security: secConfig}, tracehook.Options{})
	if err != nil {
		return fmt.Errorf("failed to connect and authenticate to schedd at %s: %w", s.address, err)
	}
	defer func() {
		if cerr := htcondorClient.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("failed to close connection: %w", cerr)
		}
	}()

	// Get CEDAR stream from client
	cedarStream := htcondorClient.GetStream()

	// 3. Send version string
	msg := message.NewMessageForStream(cedarStream)
	if err := msg.PutString(ctx, wireVersionString()); err != nil {
		return fmt.Errorf("failed to send version string: %w", err)
	}

	// 4. Send number of jobs
	//nolint:gosec // len is bounded by memory, safe to convert to int32
	if err := msg.PutInt32(ctx, int32(len(jobAds))); err != nil {
		return fmt.Errorf("failed to send job count: %w", err)
	}

	// 5. EOM
	if err := msg.FinishMessage(ctx); err != nil {
		return fmt.Errorf("failed to finish initial message: %w", err)
	}

	// 6. Send PROC_ID structures for each job
	msg = message.NewMessageForStream(cedarStream)
	for i, id := range jobIDs {
		if err := msg.PutInt32(ctx, id.cluster); err != nil {
			return fmt.Errorf("failed to send cluster ID for job %d: %w", i, err)
		}
		if err := msg.PutInt32(ctx, id.proc); err != nil {
			return fmt.Errorf("failed to send proc ID for job %d: %w", i, err)
		}
	}

	// 7. EOM
	if err := msg.FinishMessage(ctx); err != nil {
		return fmt.Errorf("failed to finish job IDs message: %w", err)
	}

	// 8. Process tar archive and send files for each job
	singleJobMode := len(jobAds) == 1
	tt, opts := startSpoolTrace(traceCtx, len(jobAds))
	defer func() { tt.End(err) }()
	if err := s.sendJobFilesFromTar(ctx, cedarStream, r, jobInfoMap, jobIDs, singleJobMode, opts); err != nil {
		return fmt.Errorf("failed to send files from tar: %w", err)
	}

	return nil
}

// jobInfo holds information about a job for tar processing
type jobInfo struct {
	ad *classad.ClassAd
	// inputFiles maps each name the submitter may supply a file under
	// to the name the spool transfer sends it on as. See
	// inputFilesAndURLs and spoolWireName.
	inputFiles map[string]string
	index      int // Index in the original jobAds array
	jobID      procID
}

// parseJobAdsForSpooling extracts job IDs and builds a map of job info from job ads.
// This includes determining which files need to be transferred for each job.
func parseJobAdsForSpooling(jobAds []*classad.ClassAd) ([]procID, map[procID]*jobInfo, error) {
	jobIDs := make([]procID, len(jobAds))
	jobInfoMap := make(map[procID]*jobInfo)

	for i, ad := range jobAds {
		// Get ClusterId
		clusterExpr, ok := ad.Lookup("ClusterId")
		if !ok {
			return nil, nil, fmt.Errorf("job ad %d missing ClusterId attribute", i)
		}
		clusterVal := clusterExpr.Eval(nil)
		clusterInt, err := clusterVal.IntValue()
		if err != nil {
			return nil, nil, fmt.Errorf("job ad %d: ClusterId is not an integer: %w", i, err)
		}

		// Get ProcId
		procExpr, ok := ad.Lookup("ProcId")
		if !ok {
			return nil, nil, fmt.Errorf("job ad %d missing ProcId attribute", i)
		}
		procVal := procExpr.Eval(nil)
		procInt, err := procVal.IntValue()
		if err != nil {
			return nil, nil, fmt.Errorf("job ad %d: ProcId is not an integer: %w", i, err)
		}

		//nolint:gosec // ClusterId and ProcId are bounded by HTCondor to int32 range
		id := procID{cluster: int32(clusterInt), proc: int32(procInt)}
		jobIDs[i] = id

		// Get list of input files for this job
		inputFileSet, skippedURLs := inputFilesAndURLs(ad)
		logSpoolAllowSet(ad, inputFileSet, skippedURLs)

		jobInfoMap[id] = &jobInfo{
			ad:         ad,
			inputFiles: inputFileSet,
			index:      i,
			jobID:      id,
		}
	}

	return jobIDs, jobInfoMap, nil
}

// systemExecutablePrefixes are directories whose contents belong to the
// machine, not to the submitter: an executable under one of these can never
// be supplied through an upload, so it is never part of a spool file list.
// Deliberately narrower than "any absolute path" -- an absolute path into a
// home or project directory CAN be satisfied by uploading a file with the
// same basename.
var systemExecutablePrefixes = []string{
	"/bin/",
	"/sbin/",
	"/lib/",
	"/lib64/",
	"/usr/",
	"/opt/",
	"/cvmfs/",
}

// IsSystemExecutablePath reports whether an executable path names a file the
// machine owns rather than one the submitter can supply.
func IsSystemExecutablePath(cmd string) bool {
	for _, prefix := range systemExecutablePrefixes {
		if strings.HasPrefix(cmd, prefix) {
			return true
		}
	}
	return false
}

// getInputFilesFromJobAd extracts the set of files that need to be transferred for a job.
// This includes TransferInput and the executable if TransferExecutable is true.
func getInputFilesFromJobAd(ad *classad.ClassAd) map[string]string {
	set, _ := inputFilesAndURLs(ad)
	return set
}

// inputFilesAndURLs splits TransferInput into the files this access
// point has to spool and the URLs it must not try to.
//
// A URL in transfer_input_files is fetched by the execute node's
// transfer plugin, not uploaded from here, so it is not a file the
// spooler can open. The C++ does the same thing for the same reason --
// file_transfer.cpp erases URLs from InputFiles when spooling "so the
// file transfer plugin [is] invoked at the starter, not the schedd" --
// and this side did not, which made a URL fatal rather than ignored:
// SpoolJobFilesFromFS stats every name in the allow-set and fails the
// whole job on the first one that is not a real path. That took out
// every surface built on the FS spool path, interactive sessions and
// DAGs among them, for a submit file that is perfectly legal.
//
// The URLs are returned rather than dropped so a caller left with
// nothing to spool can say which it was: "TransferInput was empty" and
// "TransferInput was nothing but URLs" need different answers from
// whoever reads the error.
func inputFilesAndURLs(ad *classad.ClassAd) (map[string]string, []string) {
	var inputFiles []string

	transferInputRaw, _ := ad.EvaluateAttrString("TransferInput")
	if transferInputRaw != "" {
		inputFiles = parseFileList(transferInputRaw)
	}

	// Keyed by the name the submitter supplies the file under -- the
	// entry as TransferInput spells it, which is also the name it
	// carries in an uploaded tar -- mapped to the name the spool
	// transfer sends it under. The two differ for a relative entry with
	// a directory component: see spoolWireName.
	inputFileSet := make(map[string]string)
	var urls []string
	for _, f := range inputFiles {
		if isURL(f) {
			urls = append(urls, f)
			continue
		}
		inputFileSet[f] = spoolWireName(ad, f)
	}

	// Also include the executable if TransferExecutable is true (the
	// default) and the executable is something the caller could have
	// supplied. "Relative" used to be the test for that, but it stopped
	// working when the submit parser began resolving the executable
	// against the submitting directory the way condor_submit does: Cmd is
	// absolute now whether the submit file said "run.sh" or
	// "/home/alice/run.sh". What still separates the two cases is whether
	// the path is machine-owned — /bin/echo cannot be uploaded under any
	// name, while an absolute path into a home or project directory is
	// satisfied by uploading its basename, which is exactly what
	// submitlint tells a caller to do.
	transferExe := true // default is true
	if expr, ok := ad.Lookup("TransferExecutable"); ok {
		val := expr.Eval(nil)
		if b, err := val.BoolValue(); err == nil {
			transferExe = b
		}
	}
	cmdValue := ""
	if expr, ok := ad.Lookup("Cmd"); ok {
		val := expr.Eval(nil)
		if cmd, err := val.StringValue(); err == nil {
			cmdValue = cmd
		}
	}
	if transferExe && cmdValue != "" && !IsSystemExecutablePath(cmdValue) {
		inputFileSet[path.Base(cmdValue)] = path.Base(cmdValue)
	}

	// And the job's stdin file. C++ folds ATTR_JOB_INPUT into the
	// transfer list alongside TransferInput (file_transfer.cpp,
	// _SimpleInit's hasJobInput block, which both ends of the spool
	// protocol and the shadow all reach), skipping only the null file.
	// Without it a job whose stdin names a real file spools without it:
	// the tar path drops the name as "not in the allow-set" and the FS
	// path never sends it, both reporting success, and the job then
	// fails its spool->execute input transfer on a file the submitter
	// was told had uploaded.
	//
	// By basename, because the schedd rewrites ATTR_JOB_INPUT to its
	// basename under the spool Iwd and uploads arrive by that name. The
	// submit parser writes In = "/dev/null" for every job that names no
	// stdin, hence the nullfile guard; a URL is the execute node's work,
	// as it is for TransferInput.
	//
	// Gated on TransferIn: see stdinSpoolName.
	if name, ok := stdinSpoolName(ad); ok {
		inputFileSet[name] = name
	}

	return inputFileSet, urls
}

// stdinSpoolName returns the name a job's stdin file is spooled under,
// and whether it is spooled at all.
//
// The one predicate for that question, because two callers ask it:
// inputFilesAndURLs, building the set of names a spool will accept, and
// configureRemoteJobAd, deciding whether to hold the job for a spool in
// the first place. A job held for an upload that the allow-set then
// refuses to accept is held forever, so these must not drift apart --
// the same reason isURL is shared rather than reimplemented.
//
// Returns the basename, because the schedd rewrites ATTR_JOB_INPUT to
// condor_basename under the spool Iwd (qmgmt.cpp rewriteSpooledJobAd)
// and uploads arrive by that name.
//
// Not spooled when:
//   - unset or empty;
//   - the null file: the submit parser writes In = "/dev/null" for every
//     job that names no stdin, so without this every job would look like
//     it had one;
//   - a URL, which the execute node fetches itself, as for TransferInput;
//   - TransferIn is explicitly false. That is what decides whether the ad
//     will name the basename at all -- the schedd's rewrite skips In in
//     that case (the AttrXferBool gate in rewriteSpooledJobAd), leaving
//     the submit-side path in the committed ad, so a basename in the
//     allow-set would be a name the job never references. Deliberately
//     narrower than C++'s transfer list, which adds In regardless of
//     TransferIn: the two C++ sites differ, and only the rewrite governs
//     the name a spooled file has to have.
func stdinSpoolName(ad *classad.ClassAd) (string, bool) {
	stdinPath, ok := ad.EvaluateAttrString("In")
	if !ok || stdinPath == "" || nullfile.Is(stdinPath) || isURL(stdinPath) {
		return "", false
	}
	if xfer, set := ad.EvaluateAttrBool("TransferIn"); set && !xfer {
		return "", false
	}
	return path.Base(stdinPath), true
}

// spoolWireName returns the name a spooled input file is sent under,
// which is not always the name TransferInput spells it with.
//
// The schedd rewrites its own copy of the job ad as it commits the
// spool (qmgmt.cpp rewriteSpooledJobAd): TransferInput entries are
// reduced to condor_basename and Iwd is repointed at the spool
// directory, except that a RELATIVE entry keeps its path when the job
// sets PreserveRelativePaths. C++ DoUpload sends the matching name --
// condor_basename, prefixed by the entry's directory only in the
// preserve case, where ExpandFileTransferList put that directory in the
// transfer item's dest_dir.
//
// Sending the entry verbatim instead, as this package used to, agrees
// with the schedd only for the preserve-relative-paths minority. For
// the default, "subdir/input3.txt" is written to <spool>/subdir/ while
// the committed ad names "input3.txt" in <spool>: the upload succeeds
// (the receiver creates the parent directory), the spooling hold
// clears, and the job is held at execute time on a missing input.
func spoolWireName(ad *classad.ClassAd, entry string) string {
	if !path.IsAbs(entry) {
		if preserve, ok := ad.EvaluateAttrBool("PreserveRelativePaths"); ok && preserve {
			return entry
		}
	}
	return path.Base(entry)
}

// logSpoolAllowSet records the inputs that went into building a spool's
// allow-set.
//
// Without it it is nearly impossible to tell from a held-job postmortem
// whether the proc ad's TransferInput was empty, whether Cmd was missing
// from the projection, or whether Cmd was absolute and therefore
// (intentionally) excluded. The cluster.proc isn't on the ad at this
// point, but the caller's logging usually carries it via the
// surrounding context.
//
// Called by the two spool paths rather than by inputFilesAndURLs
// itself, because the set is also computed to ANSWER questions --
// SpoolInputAllowSet, which the share-URL mint path and the SFTP
// template service call to find out which names a job would accept.
// Logging there put a spool diagnostic in the daemon log for a
// directory listing.
func logSpoolAllowSet(ad *classad.ClassAd, set map[string]string, urls []string) {
	transferInputRaw, _ := ad.EvaluateAttrString("TransferInput")
	cmdValue, cmdPresent := ad.EvaluateAttrString("Cmd")
	transferExe, transferExePresent := ad.EvaluateAttrBool("TransferExecutable")
	if !transferExePresent {
		transferExe = true // the default inputFilesAndURLs applies
	}
	log.Printf("spool allow-set source: TransferInput=%q Cmd=%q (present=%v) TransferExecutable=%v (present=%v) urls_skipped=%v → set=%v",
		transferInputRaw, cmdValue, cmdPresent, transferExe, transferExePresent, urls, set)
}

// transferInputHasFile reports whether TransferInput names anything this
// access point would have to upload.
//
// The question configureRemoteJobAd asks before deciding a submission
// needs an input spool at all, and it is not the same as "TransferInput
// is non-empty": a list of URLs is work for the execute node, not for
// the submitter. Shares isURL with inputFilesAndURLs so that the job
// held for spooling and the allow-set it is waiting on cannot disagree
// about what a URL is.
func transferInputHasFile(ad *classad.ClassAd) bool {
	raw, _ := ad.EvaluateAttrString("TransferInput")
	for _, f := range parseFileList(raw) {
		if !isURL(f) {
			return true
		}
	}
	return false
}

// SpoolInputAllowSet returns, sorted, the filenames the schedd will
// accept into this job's input spool. Any name outside the set is
// dropped in silence on its way through sendJobFilesFromTar, so a
// caller who uploads by that name gets a clean success and a job that
// runs without the file.
//
// Exported for the share-URL mint path: the person redeeming an upload
// URL is often not the person who wrote the submit file, and has no
// other way to learn which names are expected before spending an upload
// on the wrong one.
//
// The ad must carry jobInputSpoolProjection's attributes with the
// cluster ad overlaid, or the set comes back missing the executable --
// see fetchProcAdForSpool.
func SpoolInputAllowSet(ad *classad.ClassAd) []string {
	set := getInputFilesFromJobAd(ad)
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ErrInvalidTarEntry is returned (wrapped) by SpoolJobFilesFromTar when an
// entry's name is not a canonical path inside the sandbox. The upload is
// abandoned before that entry is sent and without the final command, so
// the schedd does not release the job.
var ErrInvalidTarEntry = errors.New("invalid tar entry name")

// ErrSpoolTarOutOfOrder is returned (wrapped) by SpoolJobFilesFromTar when a
// multi-job tar does not keep each job's entries together and in the order of
// the job list. The schedd pairs the i'th transfer segment with the i'th
// PROC_ID it was sent, and a stream cannot be reordered, so the upload is
// abandoned rather than delivered into the wrong job's spool.
var ErrSpoolTarOutOfOrder = errors.New("spool tar entries are out of job order")

// validateSpoolEntryName refuses a tar entry name (a directory's without
// its trailing "/") that is empty, absolute, not in canonical form
// ("foo/../bar", "./x", "a//b"), contains a ".." segment, a backslash or
// a NUL. The schedd refuses traversal itself; checking here means every
// upload route refuses the same names, before the name is sent at all.
func validateSpoolEntryName(name string) error {
	var reason string
	switch {
	case name == "":
		reason = "empty name"
	case strings.ContainsRune(name, 0):
		reason = "contains NUL byte"
	case strings.ContainsRune(name, '\\'):
		reason = "contains backslash"
	case strings.HasPrefix(name, "/"):
		reason = "absolute path"
	case path.Clean(name) != name:
		reason = fmt.Sprintf("not in canonical form (cleans to %q)", path.Clean(name))
	case name == ".." || strings.HasPrefix(name, "../"):
		reason = "contains '..' segment"
	default:
		return nil
	}
	return fmt.Errorf("%w %q: %s", ErrInvalidTarEntry, name, reason)
}

// spoolFile is one file of an FS-backed spool: the path it is read from,
// and the name it is sent under. They differ for a relative input with a
// directory component -- see spoolWireName.
type spoolFile struct {
	source string
	wire   string
}

// dirInAllowSet reports whether dir is an allowed input or the parent of
// one, which is the only reason to create it in the spool.
//
// Judged against the names the files are SENT under, not the names they
// arrive under: those differ for a relative entry with a directory
// component, which is flattened to its basename unless the job sets
// PreserveRelativePaths (see spoolWireName). A spool that flattens
// "subdir/input3.txt" to "input3.txt" has no subdir for anything to go
// in, so creating one would leave an empty directory behind.
func dirInAllowSet(allowed map[string]string, dir string) bool {
	for _, wire := range allowed {
		if wire == dir || strings.HasPrefix(wire, dir+"/") {
			return true
		}
	}
	return false
}

// sendJobFilesFromTar processes the tar archive and sends files to schedd
//
// opts is the wire configuration each file is sent with: ftOpts, plus the
// trace's per-file hook when the session is traced.
//
//nolint:gocyclo // Complex function handling tar streaming, job switching, and file transfer protocol
func (s *Schedd) sendJobFilesFromTar(ctx context.Context, cedarStream *stream.Stream, r io.Reader, jobInfoMap map[procID]*jobInfo, jobIDs []procID, singleJobMode bool, opts filetransfer.Options) error {
	tarReader := tar.NewReader(r)

	var currentJobID *procID
	var currentJobInfo *jobInfo
	processedJobs := make(map[procID]bool) // Track which jobs have been processed
	peerGoesAheadAlways := false           // Track GoAhead state
	fileIndex := 0                         // Track file index for GoAhead handshake

	// Where the stream has got to in the PROC_ID list. The schedd pairs
	// the i'th transfer segment with the i'th PROC_ID it was sent, so the
	// segments have to leave in that order whatever order the tar is in.
	// switchToJob keeps them in it.
	jobOrder := make(map[procID]int, len(jobIDs))
	for i, id := range jobIDs {
		jobOrder[id] = i
	}
	nextJob := 0

	// switchToJob opens the segment for the job the tar has reached,
	// closing the open one first.
	//
	// A job the tar skips over -- one with no files of its own, sitting
	// earlier in the list -- gets an empty segment here rather than at
	// the end, because a segment appended at the end is a segment in the
	// wrong place: the schedd would pair it with some other job's
	// PROC_ID and that job's files with this one's. The symptom is a job
	// released with another job's sandbox and no sign of a failed
	// transfer.
	//
	// A tar that revisits a job whose segment is already closed cannot be
	// served: this is a stream, so there is nothing to reorder, and
	// sending the files now would put them in whichever segment is open.
	switchToJob := func(parsedJobID procID) error {
		if currentJobID != nil && *currentJobID == parsedJobID {
			return nil
		}
		idx, ok := jobOrder[parsedJobID]
		if !ok {
			return fmt.Errorf("%w: %d.%d is not one of the jobs being spooled",
				ErrSpoolTarOutOfOrder, parsedJobID.cluster, parsedJobID.proc)
		}
		if idx < nextJob {
			return fmt.Errorf("%w: entries for job %d.%d appear after another job's; "+
				"a spool tar must keep each job's entries together and in the order of the job list",
				ErrSpoolTarOutOfOrder, parsedJobID.cluster, parsedJobID.proc)
		}

		if currentJobID != nil && currentJobInfo != nil {
			if err := s.sendCommandFinished(ctx, cedarStream); err != nil {
				return fmt.Errorf("failed to send CommandFinished for job %d.%d: %w",
					currentJobID.cluster, currentJobID.proc, err)
			}
			processedJobs[*currentJobID] = true
		}
		for ; nextJob < idx; nextJob++ {
			skipped := jobIDs[nextJob]
			if processedJobs[skipped] {
				continue
			}
			if err := s.sendTransferProtocolHeaders(ctx, cedarStream, 0); err != nil {
				return fmt.Errorf("failed to send protocol headers for job %d.%d: %w",
					skipped.cluster, skipped.proc, err)
			}
			if err := s.sendCommandFinished(ctx, cedarStream); err != nil {
				return fmt.Errorf("failed to send CommandFinished for job %d.%d: %w",
					skipped.cluster, skipped.proc, err)
			}
			processedJobs[skipped] = true
		}
		nextJob = idx + 1

		currentJobID = &parsedJobID
		currentJobInfo = jobInfoMap[parsedJobID]
		fileIndex = 0
		peerGoesAheadAlways = false
		if err := s.sendTransferProtocolHeaders(ctx, cedarStream, 1*1024*1024); err != nil {
			return fmt.Errorf("failed to send protocol headers for job %d.%d: %w",
				parsedJobID.cluster, parsedJobID.proc, err)
		}
		return nil
	}

	// In single job mode, set the current job immediately
	if singleJobMode {
		currentJobID = &jobIDs[0]
		currentJobInfo = jobInfoMap[*currentJobID]

		// Send protocol headers for the single job
		if err := s.sendTransferProtocolHeaders(ctx, cedarStream, 1*1024*1024); err != nil {
			return fmt.Errorf("failed to send protocol headers for job %d.%d: %w", currentJobID.cluster, currentJobID.proc, err)
		}
	}

	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("error reading tar: %w", err)
		}

		// Every name is checked, whatever its type and whether or not
		// it would be sent: a bad name refuses the whole upload.
		if err := validateSpoolEntryName(strings.TrimSuffix(header.Name, "/")); err != nil {
			return err
		}

		// Handle directories - send mkdir command
		if header.Typeflag == tar.TypeDir {
			var dirName string

			if singleJobMode {
				// In single job mode, directories are at root level
				dirName = strings.TrimSuffix(header.Name, "/")
			} else {
				// In multi-job mode, parse cluster.proc/dirname
				parts := strings.SplitN(header.Name, "/", 2)
				if len(parts) != 2 {
					// Directory not in cluster.proc/dirname format, skip
					continue
				}

				// Parse cluster.proc
				procParts := strings.SplitN(parts[0], ".", 2)
				if len(procParts) != 2 {
					// Not in cluster.proc format, skip
					continue
				}

				cluster, err := strconv.ParseInt(procParts[0], 10, 32)
				if err != nil {
					// Invalid cluster ID, skip
					continue
				}

				proc, err := strconv.ParseInt(procParts[1], 10, 32)
				if err != nil {
					// Invalid proc ID, skip
					continue
				}

				parsedJobID := procID{cluster: int32(cluster), proc: int32(proc)}
				dirName = strings.TrimSuffix(parts[1], "/")

				// Check if this job is in our list
				if _, ok := jobInfoMap[parsedJobID]; !ok {
					// Job not in our list, skip
					continue
				}

				if err := switchToJob(parsedJobID); err != nil {
					return err
				}
			}

			// Send CommandMkdir, for a directory an allowed input needs;
			// files outside the allow-set are skipped below, and so are
			// directories.
			if dirName != "" && dirName != "." && currentJobInfo != nil &&
				dirInAllowSet(currentJobInfo.inputFiles, dirName) {
				log.Printf("Sending mkdir command for: %s", dirName)
				msg := message.NewMessageForStream(cedarStream)
				if err := msg.PutInt32(ctx, int32(CommandMkdir)); err != nil {
					return fmt.Errorf("failed to send CommandMkdir: %w", err)
				}
				if err := msg.FinishMessage(ctx); err != nil {
					return fmt.Errorf("failed to finish CommandMkdir message: %w", err)
				}

				// Send directory name
				msg = message.NewMessageForStream(cedarStream)
				if err := msg.PutString(ctx, dirName); err != nil {
					return fmt.Errorf("failed to send directory name: %w", err)
				}
				if err := msg.FinishMessage(ctx); err != nil {
					return fmt.Errorf("failed to finish directory name message: %w", err)
				}
			}

			continue
		}

		// Only process regular files
		if header.Typeflag != tar.TypeReg {
			continue
		}

		var fileName string

		if singleJobMode {
			// In single job mode, files are at root level
			fileName = header.Name
		} else {
			// In multi-job mode, parse cluster.proc/filename
			parts := strings.SplitN(header.Name, "/", 2)
			if len(parts) != 2 {
				// File not in cluster.proc/filename format, skip
				continue
			}

			// Parse cluster.proc
			procParts := strings.SplitN(parts[0], ".", 2)
			if len(procParts) != 2 {
				// Not in cluster.proc format, skip
				continue
			}

			cluster, err := strconv.ParseInt(procParts[0], 10, 32)
			if err != nil {
				// Invalid cluster ID, skip
				continue
			}

			proc, err := strconv.ParseInt(procParts[1], 10, 32)
			if err != nil {
				// Invalid proc ID, skip
				continue
			}

			parsedJobID := procID{cluster: int32(cluster), proc: int32(proc)}
			fileName = parts[1]

			// Check if this job is in our list
			if _, ok := jobInfoMap[parsedJobID]; !ok {
				// Job not in our list, skip all its files
				continue
			}

			if err := switchToJob(parsedJobID); err != nil {
				return err
			}
		}

		// Check if this file should be transferred, and under which
		// name: the tar names it as the submitter supplied it, which is
		// not always the name the schedd will have rewritten the job ad
		// to expect (spoolWireName).
		var wireName string
		if currentJobInfo != nil {
			wireName = currentJobInfo.inputFiles[fileName]
		}
		if wireName == "" {
			// File not in the input files list, skip it. Log a
			// warning so the silent drop is visible when something
			// references a file we never spool — e.g., the SPA
			// uploaded an inline script "run.sh" but the proc ad
			// projection didn't pull Cmd / TransferExecutable, so
			// getInputFilesFromJobAd never folded run.sh into the
			// allow-set. Without this log line the symptom is the
			// schedd holding the job at execute-time with ENOENT
			// and no clue why.
			if currentJobInfo == nil {
				log.Printf("spool: skipping %s: no current job in stream", fileName)
			} else {
				allowed := make([]string, 0, len(currentJobInfo.inputFiles))
				for k := range currentJobInfo.inputFiles {
					allowed = append(allowed, k)
				}
				log.Printf("spool: skipping %s for job %d.%d (not in allow-set %v) — check that the proc ad's TransferInput/Cmd/TransferExecutable cover this file",
					fileName, currentJobInfo.jobID.cluster, currentJobInfo.jobID.proc, allowed)
			}
			continue
		}

		// Stream this file to schedd using the common protocol
		fileSize := header.Size
		fileMode := header.FileInfo().Mode().Perm()

		// Use the shared sendSingleFile function with tarReader as the file reader
		if err := s.sendSingleFile(ctx, cedarStream, wireName, fileSize, int64(fileMode), tarReader, &peerGoesAheadAlways, fileIndex, opts); err != nil {
			return err
		}

		fileIndex++
	}

	// Send CommandFinished for the last job
	if currentJobID != nil {
		if err := s.sendCommandFinished(ctx, cedarStream); err != nil {
			return fmt.Errorf("failed to send final CommandFinished: %w", err)
		}
		processedJobs[*currentJobID] = true
	}

	// Send CommandFinished for any jobs that had no files (must send for each job in order)
	for _, jobID := range jobIDs {
		if !processedJobs[jobID] {
			// This job had no files, send protocol headers and CommandFinished
			if err := s.sendTransferProtocolHeaders(ctx, cedarStream, 0); err != nil {
				return fmt.Errorf("failed to send protocol headers for job %d.%d: %w", jobID.cluster, jobID.proc, err)
			}
			if err := s.sendCommandFinished(ctx, cedarStream); err != nil {
				return fmt.Errorf("failed to send CommandFinished for job %d.%d: %w", jobID.cluster, jobID.proc, err)
			}
		}
	}

	return nil
}

// sendCommandFinished sends a CommandFinished message and receives the transfer acknowledgment
// This follows the same protocol as the end of sendJobFiles (ExitDoUpload)
func (s *Schedd) sendCommandFinished(ctx context.Context, cedarStream *stream.Stream) error {
	return filetransfer.SendFinished(ctx, cedarStream, ftOpts)
}

// sendTransferProtocolHeaders sends the file transfer protocol headers required before sending files
// This includes the final_transfer flag and xfer_info ClassAd with SandboxSize
func (s *Schedd) sendTransferProtocolHeaders(ctx context.Context, cedarStream *stream.Stream, sandboxSize int64) error {
	return filetransfer.SendPreamble(ctx, cedarStream, sandboxSize, false, ftOpts)
}

// releaseJobsWithEmptySpool performs an empty spool for jobs that don't need input files.
// This triggers the schedd to release the job from the hold state and set the Iwd.
func (s *Schedd) releaseJobsWithEmptySpool(ctx context.Context, jobAds []*classad.ClassAd) error {
	// An empty archive, built here rather than piped from a goroutine.
	// It is one kilobyte, and a pipe needs someone to read it:
	// SpoolJobFilesFromTar can return before it reads a byte -- the
	// security config, the connect, the handshake and the PROC_ID sends
	// all come first -- and the writer would then park on the pipe for
	// the life of the process, once per failed submission.
	var empty bytes.Buffer
	if err := tar.NewWriter(&empty).Close(); err != nil {
		return fmt.Errorf("failed to build the empty spool archive: %w", err)
	}

	return s.SpoolJobFilesFromTar(ctx, jobAds, bytes.NewReader(empty.Bytes()))
}

// OutputRemap represents a single output file remap entry
type OutputRemap struct {
	Source      string // Original filename from the job sandbox
	Destination string // Remapped destination path or URL
	IsURL       bool   // True if destination is a URL (should be skipped in tarball)
}

// parseOutputRemaps parses the TransferOutputRemaps format: "name1=path1;name2=path2"
// Supports escaped characters: \= for literal = and \; for literal ;
// If the destination is a URL (s3://, http://, https://, etc.), IsURL is set to true.
// Returns a slice of OutputRemap structs preserving order.
func parseOutputRemaps(remaps string) []OutputRemap {
	if remaps == "" {
		return nil
	}

	var result []OutputRemap

	// Parse with escape handling
	// Split by semicolons, respecting escaped semicolons (\;)
	pairs := splitWithEscape(remaps, ';')

	for _, pair := range pairs {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}

		// Split by first =, respecting escaped equals (\=)
		src, dst, found := splitFirstWithEscape(pair, '=')
		if !found {
			continue
		}

		src = strings.TrimSpace(src)
		dst = strings.TrimSpace(dst)

		if src == "" || dst == "" {
			continue
		}

		// Unescape the strings
		src = unescapeRemapString(src)
		dst = unescapeRemapString(dst)

		result = append(result, OutputRemap{
			Source:      src,
			Destination: dst,
			IsURL:       isURL(dst),
		})
	}

	return result
}

// splitWithEscape splits a string by a delimiter, respecting backslash escapes.
// For example, "a\;b;c" with delimiter ';' returns ["a;b", "c"]
func splitWithEscape(s string, delim byte) []string {
	var result []string
	var current strings.Builder

	i := 0
	for i < len(s) {
		switch {
		case s[i] == '\\' && i+1 < len(s):
			// Escape sequence - include next character literally
			current.WriteByte(s[i])
			current.WriteByte(s[i+1])
			i += 2
		case s[i] == delim:
			result = append(result, current.String())
			current.Reset()
			i++
		default:
			current.WriteByte(s[i])
			i++
		}
	}
	result = append(result, current.String())
	return result
}

// splitFirstWithEscape splits a string at the first unescaped occurrence of the delimiter.
// Returns (before, after, true) if found, or (s, "", false) if not found.
func splitFirstWithEscape(s string, delim byte) (string, string, bool) {
	i := 0
	for i < len(s) {
		switch {
		case s[i] == '\\' && i+1 < len(s):
			// Skip escape sequence
			i += 2
		case s[i] == delim:
			return s[:i], s[i+1:], true
		default:
			i++
		}
	}
	return s, "", false
}

// unescapeRemapString removes backslash escapes from a string.
// Handles \= and \; specifically, and removes any other backslash escapes.
func unescapeRemapString(s string) string {
	var result strings.Builder
	i := 0
	for i < len(s) {
		if s[i] == '\\' && i+1 < len(s) {
			// Unescape: skip the backslash and include the next character
			result.WriteByte(s[i+1])
			i += 2
		} else {
			result.WriteByte(s[i])
			i++
		}
	}
	return result.String()
}

// isURL checks if a path looks like a URL (has a scheme://)
// Common schemes: s3://, http://, https://, gs://, file://, osdf://, etc.
// Per RFC 3986, schemes must start with a letter.
func isURL(path string) bool {
	// Look for scheme://
	idx := strings.Index(path, "://")
	if idx <= 0 {
		return false
	}
	// Check that scheme starts with a letter (RFC 3986)
	scheme := path[:idx]
	if len(scheme) == 0 {
		return false
	}
	firstChar := scheme[0]
	isLetter := func(c byte) bool {
		return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
	}
	if !isLetter(firstChar) {
		return false
	}
	// Rest of scheme can be letters, digits, +, -, .
	isValidSchemeChar := func(c byte) bool {
		return isLetter(c) || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.'
	}
	for i := 1; i < len(scheme); i++ {
		if !isValidSchemeChar(scheme[i]) {
			return false
		}
	}
	return true
}

// buildRemapLookup converts a slice of OutputRemaps to a map for fast lookup.
// The map key is the source filename, value is the OutputRemap.
func buildRemapLookup(remaps []OutputRemap) map[string]OutputRemap {
	lookup := make(map[string]OutputRemap)
	for _, r := range remaps {
		lookup[r.Source] = r
	}
	return lookup
}

// applyOutputRemap looks up a filename in the remap table and returns the remapped path.
// It supports both exact matches and prefix-based directory remapping.
// For prefix matching, if a remap source matches the start of the filename followed by a path separator,
// the matching prefix is replaced with the destination.
// For example, remap "result_files=files" will map "result_files/foo.txt" to "files/foo.txt".
// Returns (remappedPath, remap, found). If found is false, the file has no remap.
// If the remap destination is a URL, the caller should skip the file.
func applyOutputRemap(fileName string, remaps map[string]OutputRemap) (string, OutputRemap, bool) {
	// First, try exact match
	if remap, found := remaps[fileName]; found {
		return remap.Destination, remap, true
	}

	// Try prefix-based directory remapping
	// Look for remaps where the source matches the beginning of fileName followed by "/"
	for source, remap := range remaps {
		// Check if fileName starts with "source/"
		prefix := source + "/"
		if strings.HasPrefix(fileName, prefix) {
			// Replace the prefix with the destination
			suffix := fileName[len(prefix):]
			remappedPath := remap.Destination + "/" + suffix
			return remappedPath, remap, true
		}
	}

	return fileName, OutputRemap{}, false
}

// wireVersionString is the CondorVersion this library announces on
// file-transfer and peek streams. It reports version.HTCondorCompat --
// the C++ release whose protocol we implement -- because the peer parses
// it to choose protocol behavior; see version.CondorVersionString.
func wireVersionString() string {
	return version.CondorVersionString(version.GetBuild().BuildID())
}
