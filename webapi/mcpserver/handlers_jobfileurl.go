// A download URL for one file in a running job's scratch directory.
//
// create_output_download_url serves the spooled sandbox, which for a
// running vanilla job does not hold the files yet -- they are on the
// execute node -- and exec_in_job can only get a file out by printing it
// into the conversation, which for an image means base64 in the context
// window. This tool hands back a URL instead: the REST server reads the
// file over condor_ssh_to_job when the URL is fetched and streams it,
// so the bytes go wherever the fetcher wants them and never through MCP.

package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/interactive"
	"github.com/htcondor/golang-htcondor/webapi/jobfile"
	"github.com/htcondor/golang-htcondor/webapi/shareurl"
)

// jobFileCheckTimeout bounds the check made before minting: one path
// resolved and one file stat'd in the sandbox, plus the connection.
const jobFileCheckTimeout = 60 * time.Second

// jobFileNeeds is create_job_file_download_url's wording for a job it
// cannot reach.
var jobFileNeeds = liveJobNeeds{
	whyRunning: "this tool reads the file from the execute node, which holds it only while the job runs; " +
		"once the job has finished, use create_output_download_url for its output sandbox",
	schedulerUniverse: "job %s is a scheduler-universe job (JobUniverse=7); it runs under no starter, so there is " +
		"no execute node to read from. Its files are written in place in its spool: use create_output_download_url.",
}

func jobFileURLTool() Tool {
	return Tool{
		Name: "create_job_file_download_url",
		Description: "Create a short-lived URL for downloading ONE file from a RUNNING job's working (scratch) " +
			"directory on the execute node, so the bytes never pass through this conversation. Use it instead of " +
			"printing a file with exec_in_job -- for a screenshot, a plot, a log or a result file the job is " +
			"still writing -- and never base64 a file into your context to look at it.\n\n" +
			"The URL needs no credentials of its own: possession is the authorization, and it reads as the job's " +
			"owner. Fetch it with a shell command, e.g.\n" +
			"  curl -fsSL -o shot.png '<url>'\n" +
			"or show it to the person you are working for: images (png, jpeg, gif, webp), text (txt, log, csv, " +
			"xml, ...) and json open directly in a browser, including on a phone; anything else downloads.\n\n" +
			"The file is checked now (it must exist, be a regular file inside the scratch directory, and be under " +
			"the size limit) and read again when the URL is fetched, so a file the job is still writing is served " +
			"as it is then. The URL stops working when it expires or when the job stops running. For a job that " +
			"has finished, or for the whole sandbox, use create_output_download_url.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"job_id": map[string]interface{}{
					"type":        "string",
					"description": "Job ID in format 'cluster.proc' (e.g. '123.0'). The job must be running.",
				},
				"path": map[string]interface{}{
					"type": "string",
					"description": "The file, relative to the job's scratch directory (its working directory), " +
						"e.g. 'screenshot.png' or 'outputs/result.json'. Absolute paths, '..', and symbolic links " +
						"that lead outside the scratch directory are refused.",
				},
				"ttl_seconds": map[string]interface{}{
					"type": "integer",
					"description": fmt.Sprintf("How long the URL stays valid, in seconds. Default %d, maximum %d. "+
						"The job's running is the real limit: the URL stops working when it ends.",
						int(shareurl.DefaultJobFileTTL.Seconds()), int(shareurl.MaxJobFileTTL.Seconds())),
				},
			},
			"required": []string{"job_id", "path"},
		},
	}
}

// jobFileLimit is the largest file this server mints a URL for.
func (s *Server) jobFileLimit() int64 {
	if s.jobFileMaxBytes > 0 {
		return s.jobFileMaxBytes
	}
	return jobfile.DefaultMaxBytes
}

func (s *Server) toolCreateJobFileDownloadURL(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	if s.shareSigner == nil {
		return nil, fmt.Errorf("download URLs are unavailable: this server has no pool signing key configured " +
			"(set SEC_TOKEN_POOL_SIGNING_KEY_FILE, or HTTP_API_SIGNING_KEY)")
	}
	base := strings.TrimRight(strings.TrimSpace(s.httpBaseURL), "/")
	if base == "" {
		return nil, fmt.Errorf("download URLs are unavailable: this server does not know the REST API's " +
			"public address (set HTTP_API_BASE_URL)")
	}
	mgr, err := s.interactiveManager()
	if err != nil {
		return nil, err
	}

	jobID := strings.TrimSpace(stringArg(args, "job_id"))
	rel, err := jobfile.CleanPath(stringArg(args, "path"))
	if err != nil {
		return nil, err
	}

	// Owner-scoped like the other share URLs and the live-job tools: the
	// URL is a bearer capability that reads the owner's files for whoever
	// holds it, and it is redeemed as the caller's bare name.
	caller, err := s.localJobCaller(ctx)
	if err != nil {
		return nil, err
	}
	cluster, proc, err := s.requireOwnRunningJob(ctx, jobID, jobFileNeeds)
	if err != nil {
		return nil, err
	}
	authz, err := shareurl.GrantAuthz(shareurl.KindJobFile, callerToken(ctx))
	if err != nil {
		return nil, err
	}

	// Check the file now, so a wrong path or an oversized file is an
	// answer to this call rather than an error page at whoever opens
	// the URL. The redeem checks it all again.
	limit := s.jobFileLimit()
	size, err := checkJobFile(ctx, mgr, cluster, proc, rel, limit)
	if err != nil {
		return nil, err
	}

	ttl := shareurl.ClampTTL(shareurl.KindJobFile, ttlSecondsArg(args))
	exp := time.Now().Add(ttl)
	url, err := mintJobFileURL(s.shareSigner, base, routedSchedd(ctx), cluster, proc, caller.Owner, rel, exp, authz)
	if err != nil {
		return nil, err
	}
	ct, inline := jobfile.ContentType(rel)
	local := fmt.Sprintf("%d.%d", cluster, proc)

	var sb strings.Builder
	fmt.Fprintf(&sb, "Download URL for %s in job %s (%d bytes, %s; valid until %s, reads as %s):\n\n%s\n\n",
		rel, local, size, ct, exp.Format(time.RFC3339), caller.Owner, url)
	sb.WriteString("Fetch it with a shell command rather than reading it into the conversation, for example:\n")
	fmt.Fprintf(&sb, "  curl -fsSL -o %s '%s'\n\n", shellWord(baseName(rel)), url)
	if inline {
		sb.WriteString("It opens directly in a browser, so it can be handed to the person you are working for " +
			"to look at, on a phone too. ")
	} else {
		sb.WriteString("A browser downloads it rather than displaying it. ")
	}
	sb.WriteString("It needs no credentials. The file is read when the URL is fetched, and the URL stops " +
		"working when it expires or when the job stops running.")

	structured := map[string]interface{}{
		"job_id":       local,
		"path":         rel,
		"size_bytes":   size,
		"content_type": ct,
		"url":          url,
		"owner":        caller.Owner,
		"expires_at":   exp.Format(time.RFC3339),
		"ttl_seconds":  int(ttl.Seconds()),
	}
	return structuredTextResult(sb.String(), structured), nil
}

// checkJobFile asks the job whether it would serve rel, and how big it
// is, the way the redeem will.
func checkJobFile(ctx context.Context, mgr *interactive.Manager, cluster, proc int, rel string, limit int64) (int64, error) {
	res, err := mgr.RunInJob(ctx, cluster, proc, interactive.ExecRequest{
		Command: jobfile.Command(rel, limit, false),
		Timeout: jobFileCheckTimeout,
	})
	if err != nil {
		return 0, fmt.Errorf("checking %s in job %d.%d: %w", rel, cluster, proc, err)
	}
	if res.TimedOut {
		return 0, fmt.Errorf("checking %s in job %d.%d: the job did not answer within %s", rel, cluster, proc, jobFileCheckTimeout)
	}
	return jobfile.ParseOutput(res.Stdout, rel, limit)
}

// mintJobFileURL signs one job-file token and builds the URL that
// redeems it. Split out so the kind and the route -- the two things that
// fail only when somebody fetches the URL -- are testable without a job.
func mintJobFileURL(
	signer *shareurl.Signer,
	base, schedd string,
	cluster, proc int,
	owner, rel string,
	exp time.Time,
	authz []string,
) (string, error) {
	tok, err := signer.Sign(shareurl.Payload{
		Schedd:  schedd,
		Cluster: cluster,
		Proc:    proc,
		Owner:   owner,
		Exp:     exp.Unix(),
		Kind:    shareurl.KindJobFile,
		Authz:   authz,
		File:    rel,
	})
	if err != nil {
		return "", fmt.Errorf("failed to sign download URL: %w", err)
	}
	return fmt.Sprintf("%s/api/v1/share/jobfile?t=%s", base, tok), nil
}

// baseName is the last element of a slash-separated path.
func baseName(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}
