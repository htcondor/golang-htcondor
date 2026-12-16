package httpserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/PelicanPlatform/classad/classad"
	"go.opentelemetry.io/otel/attribute"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/connectors"
)

// Putting a job's connector files into its spool.
//
// SpoolJobFilesFromTar sends what the stream holds and then releases
// the job, so the connector files and the user's upload have to be in
// ONE stream. The refs travel from submit to here on the job ad
// (connectors.InputAttribute), and this merges them into the upload as
// it goes past.
//
// Streaming throughout: the connector file is opened only when the tar
// writer is ready for its bytes, and nothing is buffered here. The
// cluster path's own bounded buffer (spool.Growing) is fed the merged
// stream rather than the raw one, so one fetch serves every proc
// instead of one fetch per proc.

// connectorUploadReader returns upload with the job's connector files
// merged in, or upload unchanged when it has none.
//
// The returned reader must be consumed; abandoning it leaks the
// goroutine feeding the pipe until its writes fail.
func (s *Handler) connectorUploadReader(
	ctx context.Context,
	r *http.Request,
	ad *classad.ClassAd,
	upload io.Reader,
) (io.Reader, error) {
	refs, err := connectorRefsOf(ad)
	if err != nil {
		return nil, err
	}
	refs = refsThisProcAwaits(ad, refs)
	if len(refs) == 0 {
		return upload, nil
	}

	session, ok := s.connectCaller(r)
	if !ok || session.Username == "" {
		return nil, fmt.Errorf("this job needs connector files, which only the browser " +
			"session that owns them can supply")
	}

	files, err := s.spoolFilesFor(ctx, session, refs)
	if err != nil {
		return nil, err
	}

	pr, pw := io.Pipe()
	go func() {
		// MergeSpoolTarToPipe owns the close, including closing WITH
		// the error on failure -- a plain close would hand the schedd
		// a well-formed archive holding a prefix of the files and it
		// would release the jobs with a partial sandbox.
		_ = connectors.MergeSpoolTarToPipe(pw, upload, files)
	}()
	return pr, nil
}

// connectorRefsOf reads the refs a submission recorded on its job ad.
func connectorRefsOf(ad *classad.ClassAd) ([]connectors.InputRef, error) {
	if ad == nil {
		return nil, nil
	}
	value, ok := ad.EvaluateAttrString(connectors.InputAttribute)
	if !ok || value == "" {
		return nil, nil
	}
	refs, err := connectors.DecodeInputRefs(value)
	if err != nil {
		return nil, fmt.Errorf("this job's %s is unreadable: %w", connectors.InputAttribute, err)
	}
	return refs, nil
}

// spoolFilesFor turns refs into fetchable spool entries.
//
// One token per connector rather than one per file, and the size is
// read first because tar writes it before the body -- which is what
// keeps this streaming rather than buffering a file to measure it.
func (s *Handler) spoolFilesFor(
	ctx context.Context,
	session *SessionData,
	refs []connectors.InputRef,
) ([]connectors.SpoolFile, error) {
	tokens := map[string]string{}
	defs := map[string]connectors.Definition{}

	out := make([]connectors.SpoolFile, 0, len(refs))
	for _, ref := range refs {
		def, ok := defs[ref.Service]
		if !ok {
			found, err := s.connectorByService(ref.Service)
			if err != nil {
				return nil, err
			}
			// Group membership is checked HERE, at use, against
			// current membership -- not against a list frozen when the
			// job was submitted. A user removed from the group between
			// submit and upload gets no files, which is the half that
			// makes removing somebody from a group take something
			// away.
			if !found.Permits(session.Groups) {
				return nil, fmt.Errorf("connector %q is not available to you", found.ID)
			}
			def, defs[ref.Service] = found, found
		}

		token, ok := tokens[ref.Service]
		if !ok {
			t, err := s.connectorAccessToken(ctx, def, session.Username)
			if err != nil {
				return nil, err
			}
			token, tokens[ref.Service] = t, t
		}

		drive := &connectors.Drive{BaseURL: s.connectorDriveBaseURL}
		meta, err := drive.Stat(ctx, token, ref.FileID)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", ref.Name, err)
		}

		out = append(out, connectors.SpoolFile{
			Name:      ref.Name,
			Size:      meta.Size,
			SizeKnown: meta.SizeKnown,
			// Opened only when the tar writer wants its bytes, so a
			// submission with several large inputs holds one stream at
			// a time rather than all of them.
			Open: func() (io.ReadCloser, error) {
				return drive.Open(ctx, token, ref.FileID)
			},
		})
	}

	for service := range defs {
		def := defs[service]
		if store := s.connectorStore(); store != nil {
			if err := store.MarkUsed(ctx, session.Username, def.ID); err != nil {
				s.logger.Warn(logging.DestinationHTTP, "could not record connector use",
					"connector", def.ID.String(), "user", session.Username, "error", err)
			}
		}
	}
	return out, nil
}

// connectorByService finds the connector a spool reference names.
func (s *Handler) connectorByService(service string) (connectors.Definition, error) {
	for _, d := range s.connectorDefinitions() {
		if d.Service == service && d.Enabled {
			return d, nil
		}
	}
	return connectors.Definition{}, fmt.Errorf(
		"this job names connector files from %q, which this access point does not configure",
		service)
}

// connectorAccessToken mints a token for one connector and user.
func (s *Handler) connectorAccessToken(
	ctx context.Context,
	def connectors.Definition,
	user string,
) (string, error) {
	return s.mintConnectorToken(ctx, def, user, s.refreshConnectorGrant)
}

// connectorListingToken is connectorAccessToken for one listing, which
// is done with the token within seconds: it reuses the last token while
// it lasts (see connectorGrantToken).
func (s *Handler) connectorListingToken(
	ctx context.Context,
	def connectors.Definition,
	user string,
) (string, error) {
	return s.mintConnectorToken(ctx, def, user, s.connectorGrantToken)
}

func (s *Handler) mintConnectorToken(
	ctx context.Context,
	def connectors.Definition,
	user string,
	mint func(context.Context, connectors.Definition, string) (connectors.AccessToken, error),
) (string, error) {
	unlock, err := s.connectorGrantLocks.lock(ctx, user, def.ID)
	if err != nil {
		return "", fmt.Errorf("%s: %w", def.ID, err)
	}
	tok, err := mint(ctx, def, user)
	unlock()
	if errors.Is(err, errNotConnected) {
		return "", fmt.Errorf("you have not connected %s; visit %s",
			def.ID, connectURL(def.ID))
	}
	if errors.Is(err, errSecretUnreadable) {
		return "", fmt.Errorf("connector %s is not usable: %w", def.ID, err)
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", def.ID, err)
	}
	return tok.Token, nil
}

// prepareConnectorInputs takes the connector references out of a submit
// file and records them on the job instead.
//
// The reference cannot stay where it is: nothing advertises a
// a connector transfer method, so the schedd would add a
// TARGET.HasFileTransferPluginMethods clause nothing satisfies and the
// job would sit idle for ever with no error to explain it. So each is
// rewritten to the name its spooled copy will have, and the originals
// ride on the job ad for the upload to find.
//
// A caller limited to a project cannot reference a connector: what it
// reaches is the user's, in no project.
func (s *Handler) prepareConnectorInputs(ctx context.Context, submitFile string) (string, error) {
	rewritten, refs, err := connectors.SplitSpoolInputs(submitFile)
	if err != nil {
		return "", err
	}
	if len(refs) == 0 {
		return submitFile, nil
	}
	if err := refuseConnectedData(ctx); err != nil {
		return "", err
	}

	// An output destination would need a transfer plugin on the
	// execute node, which is the direct path, not this one. Refusing
	// beats leaving the URL in place and letting the job never match.
	if outs := connectors.OutputRefs(submitFile); len(outs) > 0 {
		return "", fmt.Errorf("a connector cannot receive output in spool mode: %s. "+
			"Let the job write the file normally and push it afterwards", outs[0])
	}

	return connectors.RecordInputRefs(rewritten, refs), nil
}

// connectorsSupplyAll reports whether every input the schedd is still
// waiting for is one a connector will provide.
func connectorsSupplyAll(awaiting []string, refs []connectors.InputRef) bool {
	have := make(map[string]bool, len(refs))
	for _, ref := range refs {
		have[ref.Name] = true
	}
	for _, name := range awaiting {
		if !have[name] {
			return false
		}
	}
	return true
}

// finishConnectorOnlySpool spools the jobs whose every awaited input
// comes from a connector, which also releases them.
//
// SubmitRemote releases a job with nothing to spool and holds one that
// is waiting for files. A connector reference is rewritten at submit
// into the plain name its spooled copy will have, so the schedd waits
// for a file that only this server can supply -- and nothing supplied
// it unless the caller happened to upload something of its own in the
// same breath. A batch whose inputs all came from Drive therefore sat
// at "Spooling input data files" for ever, while the submit was
// reported as a success: the silent version of not working at all.
//
// Only when connectors account for EVERY awaited input. If the job is
// also waiting for a file the caller holds, the caller's upload is what
// finishes the spool, and spooling here would release the job without
// it -- the partial sandbox that connectorUploadReader exists to avoid.
//
// Returns a warning per job it could not finish, and how many it spooled.
// The job is already in the queue by then, so a failure here is advice
// about a job that will stay held, not a reason to fail the submission.
//
// Traced as submit.connector_spool, with the jobs it spooled; each spool
// is a cedar.command SPOOL_JOB_FILES_WITH_PERMS span under it.
func (s *Handler) finishConnectorOnlySpool(
	ctx context.Context,
	r *http.Request,
	ads []*classad.ClassAd,
) (warnings []string, spooled int) {
	ctx, span := startSpan(ctx, "submit.connector_spool")
	defer func() {
		if span.IsRecording() {
			span.SetAttributes(
				attribute.Int("htcondor.submit.spooled_jobs", spooled),
				attribute.Int("htcondor.submit.warnings", len(warnings)),
			)
		}
		span.End()
	}()
	schedd := s.scheddFor(ctx)

	for _, ad := range ads {
		awaiting := htcondor.SpoolInputAllowSet(ad)
		if len(awaiting) == 0 {
			continue // SubmitRemote released it; there is nothing to send.
		}
		refs, err := connectorRefsOf(ad)
		if err != nil || len(refs) == 0 {
			continue
		}
		if !connectorsSupplyAll(awaiting, refs) {
			continue // The caller's own upload will finish this one.
		}

		jobID := jobIDOf(ad)
		reader, err := s.connectorUploadReader(ctx, r, ad, bytes.NewReader(nil))
		if err != nil {
			s.logger.Error(logging.DestinationHTTP,
				"could not fetch a job's connector files at submit",
				"job", jobID, "error", err)
			warnings = append(warnings, fmt.Sprintf(
				"Job %s stays held: its connector files could not be fetched (%v).", jobID, err))
			continue
		}
		if err := schedd.SpoolJobFilesFromTar(ctx, []*classad.ClassAd{ad}, reader); err != nil {
			s.logger.Error(logging.DestinationHTTP,
				"could not spool a job's connector files at submit",
				"job", jobID, "error", err)
			warnings = append(warnings, fmt.Sprintf(
				"Job %s stays held: its connector files could not be spooled (%v).", jobID, err))
			continue
		}
		spooled++
	}
	return warnings, spooled
}

// jobIDOf is "cluster.proc", for a message about one job.
func jobIDOf(ad *classad.ClassAd) string {
	cluster, _ := ad.EvaluateAttrInt("ClusterId")
	proc, _ := ad.EvaluateAttrInt("ProcId")
	return fmt.Sprintf("%d.%d", cluster, proc)
}

// refsThisProcAwaits narrows a cluster's connector references to the
// ones this proc is actually waiting for.
//
// ConnectorInputs is recorded once for the whole submission, so every
// proc's ad lists every reference the submission mentioned. That is
// right when the files are common to the batch -- each proc transfers
// all of them -- and badly wrong when they are per-job: a batch of N
// files would fetch all N for each of N procs, N^2 fetches against the
// provider for N files' worth of work.
//
// Only the fetches. The sandboxes stay correct either way, because the
// awaited set IS the schedd's allow list and it discards a spooled file
// it was not waiting for -- measured, not assumed, in
// TestPerJobConnectorInputsIntegration, where disabling this narrowing
// doubles the download counts and leaves every sandbox right.
//
// The proc's own awaited set is the authority on what it needs, and it
// is the same set the schedd is holding it for.
//
// Conservative when that set is empty or unreadable: an empty set here
// would otherwise mean "fetch nothing", and a job released with an
// empty sandbox is a worse failure than a redundant fetch. Narrowing
// only ever happens on evidence.
func refsThisProcAwaits(ad *classad.ClassAd, refs []connectors.InputRef) []connectors.InputRef {
	awaiting := htcondor.SpoolInputAllowSet(ad)
	if len(awaiting) == 0 {
		return refs
	}
	want := make(map[string]bool, len(awaiting))
	for _, name := range awaiting {
		want[name] = true
	}
	out := make([]connectors.InputRef, 0, len(refs))
	for _, ref := range refs {
		if want[ref.Name] {
			out = append(out, ref)
		}
	}
	return out
}
