// stdout="url" on the exec tools: the command's standard output goes to
// a file in the job, and the call returns a job-file URL for it instead
// of the bytes.
//
// It is create_job_file_download_url folded into the call that produced
// the output, for the case where the output IS the file -- a
// screenshot written to stdout, a tarball, a long log. Nothing is stored
// on this server: the capture is in the job's sandbox and the URL is
// redeemed by streaming it from there, as for any job-file URL. Stderr
// and the exit code still come back inline.
//
// Captures are bounded per job, by count and by size (see
// webapi/jobfile); making a new one prunes the older ones, and the
// sandbox takes the rest with it when the job ends.

package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/interactive"
	"github.com/htcondor/golang-htcondor/webapi/jobfile"
	"github.com/htcondor/golang-htcondor/webapi/shareurl"
)

// execStdoutProperties are the input-schema properties both exec tools
// take for url mode.
func execStdoutProperties() map[string]interface{} {
	return map[string]interface{}{
		"stdout": map[string]interface{}{
			"type": "string",
			"enum": []string{"inline", "url"},
			"description": "Where the command's standard output goes. 'inline' (the default) returns it in the result. " +
				"'url' writes it to a file in the job and returns a short-lived download URL for it instead, so the " +
				"bytes never pass through this conversation: use it for binary or large output -- a screenshot " +
				"('python3 shot.py' writing the PNG to stdout, 'cat plot.png'), a tarball ('tar czf - results'), a long " +
				"log. Stderr and the exit code still come back inline. Fetch the URL with curl, or hand it to the " +
				"person you are working for; images, text and JSON open in a browser.",
		},
		"content_type": map[string]interface{}{
			"type": "string",
			"description": "Only with stdout='url' (an error otherwise): what the output is, one of " + jobfile.HintNames +
				". Omit it to decide from the output's first bytes. Anything else is served as a download.",
		},
		"ttl_seconds": map[string]interface{}{
			"type": "integer",
			"description": fmt.Sprintf("Only with stdout='url' (an error otherwise): how long the URL stays valid, in "+
				"seconds. Default %d, maximum %d. It also stops working when the job ends, or once newer url-mode output "+
				"in the same job displaces it: a job keeps at most %d earlier outputs, and only while together they are "+
				"within the size limit for one.",
				int(shareurl.DefaultJobFileTTL.Seconds()), int(shareurl.MaxJobFileTTL.Seconds()), jobfile.KeepStdoutFiles-1),
		},
	}
}

// withExecStdoutProperties adds the url-mode properties to an exec tool's
// input schema.
func withExecStdoutProperties(schema map[string]interface{}) map[string]interface{} {
	props, _ := schema["properties"].(map[string]interface{})
	for k, v := range execStdoutProperties() {
		props[k] = v
	}
	return schema
}

// stdoutURLPlan is a url-mode call, checked before anything runs.
type stdoutURLPlan struct {
	base  string
	name  string
	limit int64
	ttl   time.Duration
	authz []string
	// hint is the content type the caller named, "" to sniff.
	hint string
}

// planStdoutURL reads the url-mode arguments. It returns nil for an
// inline call, and refuses -- before the command runs -- a url-mode
// call this server could not mint a URL for: better the command not run
// than run and have its output stranded where nobody can fetch it.
func (s *Server) planStdoutURL(ctx context.Context, args map[string]interface{}) (*stdoutURLPlan, error) {
	switch mode := strings.ToLower(strings.TrimSpace(stringArg(args, "stdout"))); mode {
	case "", "inline":
		// Refused rather than ignored: a caller who passed them meant
		// url mode and would otherwise get the bytes it was avoiding.
		for _, k := range []string{"content_type", "ttl_seconds"} {
			if v, ok := args[k]; ok && v != nil && v != "" {
				return nil, fmt.Errorf("%s applies only with stdout='url'; the command was not run", k)
			}
		}
		return nil, nil
	case "url":
	default:
		return nil, fmt.Errorf("stdout must be 'inline' or 'url', not %q", mode)
	}
	if s.shareSigner == nil {
		return nil, fmt.Errorf("stdout='url' is unavailable: this server has no pool signing key configured " +
			"(set SEC_TOKEN_POOL_SIGNING_KEY_FILE, or HTTP_API_SIGNING_KEY); the command was not run")
	}
	base := strings.TrimRight(strings.TrimSpace(s.httpBaseURL), "/")
	if base == "" {
		return nil, fmt.Errorf("stdout='url' is unavailable: this server does not know the REST API's public " +
			"address (set HTTP_API_BASE_URL); the command was not run")
	}
	p := &stdoutURLPlan{base: base, limit: s.jobFileLimit(), ttl: shareurl.ClampTTL(shareurl.KindJobFile, ttlSecondsArg(args))}
	if h := stringArg(args, "content_type"); strings.TrimSpace(h) != "" {
		ct, err := jobfile.TypeFromHint(h)
		if err != nil {
			return nil, err
		}
		p.hint = ct
	}
	authz, err := shareurl.GrantAuthz(shareurl.KindJobFile, callerToken(ctx))
	if err != nil {
		return nil, err
	}
	p.authz = authz
	if p.name, err = jobfile.NewStdoutName(time.Now()); err != nil {
		return nil, fmt.Errorf("naming the output file: %w", err)
	}
	return p, nil
}

// command wraps cmd so its standard output is captured in the job.
func (p *stdoutURLPlan) command(cmd string) (string, error) {
	wrapped, err := jobfile.StdoutCommand(cmd, p.name, p.limit)
	if err != nil {
		return "", fmt.Errorf("%w; the command was not run", err)
	}
	return wrapped, nil
}

// stdoutCleanupTimeout bounds the command that removes a capture left
// by a command that did not finish.
const stdoutCleanupTimeout = 20 * time.Second

// result turns a url-mode run into the tool result: the URL in place of
// stdout, everything else as the inline result has it.
//
// cleanup runs a command in the same job; it is used to remove the
// capture when the wrapper did not report, which is when the command
// was killed or the connection lost mid-run.
func (s *Server) stdoutURLResult(
	ctx context.Context,
	p *stdoutURLPlan,
	res *interactive.ExecResult,
	schedd string,
	owner string,
	cleanup func(ctx context.Context, cmd string),
) (interface{}, error) {
	// The wrapper's report is the run's stdout; the command's own went
	// to the file.
	report := res.Stdout
	res.Stdout, res.StdoutTruncated = "", false

	structured := map[string]interface{}{
		"job_id":           res.JobID,
		"stderr":           res.Stderr,
		"exit_code":        res.ExitCode,
		"duration_ms":      res.Duration.Milliseconds(),
		"timed_out":        res.TimedOut,
		"stderr_truncated": res.StderrTruncated,
	}
	var sb strings.Builder
	head := func() {
		if res.TimedOut {
			fmt.Fprintf(&sb, "Command timed out and was killed after %s.\n", res.Duration.Round(time.Second))
		} else {
			fmt.Fprintf(&sb, "exit code %d (%s)\n", res.ExitCode, res.Duration.Round(time.Millisecond))
		}
	}
	tail := func() {
		sb.WriteString("\nstderr:\n")
		sb.WriteString(streamSection(res.Stderr, res.StderrTruncated, res.MaxOutputBytes))
	}

	capture, err := jobfile.ParseCapture(report)
	if err != nil {
		// Whatever the command printed on stderr, and its status, are
		// still the answer; only the URL is missing.
		reason := err.Error()
		if res.TimedOut {
			reason = "the command was killed before it finished"
		}
		if errors.Is(err, jobfile.ErrNoCapture) || res.TimedOut {
			s.removeCapture(ctx, p, cleanup)
		}
		structured["stdout_error"] = reason
		head()
		fmt.Fprintf(&sb, "\nstdout: not captured, so there is no URL: %s.\n", strings.TrimSuffix(reason, "."))
		tail()
		return structuredTextResult(sb.String(), structured), nil
	}

	head()
	if capture.Over {
		structured["stdout_overflow"] = true
		fmt.Fprintf(&sb, "\nstdout: more than %d bytes, the limit for a download URL (HTTP_API_JOB_FILE_SHARE_MAX_BYTES), "+
			"so it was discarded and there is no URL. The command itself ran to completion. Make the output smaller "+
			"(compress it, or split it), or transfer it as job output.\n", p.limit)
		tail()
		return structuredTextResult(sb.String(), structured), nil
	}

	structured["stdout_bytes"] = capture.Size
	ct := p.hint
	if ct == "" {
		ct = jobfile.Sniff(capture.Head)
	}
	exp := time.Now().Add(p.ttl)
	rel := jobfile.StdoutPath(p.name)
	tok, err := s.shareSigner.Sign(shareurl.Payload{
		Schedd:  schedd,
		Cluster: res.Cluster,
		Proc:    res.Proc,
		Owner:   owner,
		Exp:     exp.Unix(),
		Kind:    shareurl.KindJobFile,
		Authz:   p.authz,
		File:    rel,
		Type:    ct,
	})
	if err != nil {
		return nil, fmt.Errorf("the command ran, but signing the URL for its output failed: %w", err)
	}
	url := fmt.Sprintf("%s/api/v1/share/jobfile?t=%s", p.base, tok)
	file := jobfile.StdoutFilename(ct)

	fmt.Fprintf(&sb, "\nstdout: %d bytes, %s, at this URL (valid until %s, reads as %s):\n\n%s\n\n",
		capture.Size, ct, exp.Format(time.RFC3339), owner, url)
	fmt.Fprintf(&sb, "Fetch it with a shell command rather than reading it into the conversation, e.g.\n"+
		"  curl -fsSL -o %s '%s'\n", file, url)
	if inline, _ := jobfile.ServedType(ct); inline {
		sb.WriteString("It opens directly in a browser, so it can also be handed to the person you are working for. ")
	}
	sb.WriteString("It stops working when it expires, when the job ends, or once newer url-mode output in this job displaces it.\n")
	tail()

	structured["stdout_url"] = url
	structured["stdout_content_type"] = ct
	structured["stdout_path"] = rel
	structured["expires_at"] = exp.Format(time.RFC3339)
	structured["ttl_seconds"] = int(p.ttl.Seconds())
	return structuredTextResult(sb.String(), structured), nil
}

// removeCapture deletes what is left of p's capture in the job, best
// effort: it counts against the job's disk, and no URL will name it.
func (s *Server) removeCapture(ctx context.Context, p *stdoutURLPlan, cleanup func(context.Context, string)) {
	if cleanup == nil {
		return
	}
	cmd, err := jobfile.StdoutCleanupCommand(p.name)
	if err != nil {
		return
	}
	// The call's own context may be the thing that ended; the cleanup
	// still runs, briefly, with the caller's credentials.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stdoutCleanupTimeout+5*time.Second)
	defer cancel()
	cleanup(cctx, cmd)
}

// execResultSchedd is the access point to sign into a URL for output
// from res: the session's in multi-AP mode, "" with one schedd.
func (s *Server) execResultSchedd(ctx context.Context, res *interactive.ExecResult) string {
	if s.multi == nil {
		return ""
	}
	if res.Schedd != "" {
		return res.Schedd
	}
	return routedSchedd(ctx)
}
