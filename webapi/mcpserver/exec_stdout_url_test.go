package mcpserver

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/webapi/interactive"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakeschedd"
	"github.com/htcondor/golang-htcondor/webapi/jobfile"
	"github.com/htcondor/golang-htcondor/webapi/shareurl"
)

// toolText splits a tool result into its text and structured content.
func toolText(t *testing.T, res interface{}) (string, map[string]interface{}) {
	t.Helper()
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		Structured map[string]interface{} `json:"structuredContent"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Content) == 0 {
		t.Fatalf("no content in %s", raw)
	}
	return parsed.Content[0].Text, parsed.Structured
}

// stdoutToken checks the URL in a url-mode result and returns its payload.
func stdoutToken(t *testing.T, f *actionScopeFixture, st map[string]interface{}) *shareurl.Payload {
	t.Helper()
	raw, _ := st["stdout_url"].(string)
	u, err := url.Parse(raw)
	if err != nil || u.Host != "ap.example.org" || u.Path != "/api/v1/share/jobfile" {
		t.Fatalf("stdout_url %q", raw)
	}
	p, err := f.server.shareSigner.Verify(u.Query().Get("t"), shareurl.KindJobFile)
	if err != nil {
		t.Fatalf("the URL does not verify as a job-file token: %v", err)
	}
	return p
}

// captured reads the file a url-mode token names from the scratch dir.
func captured(t *testing.T, shell *localShell, p *shareurl.Payload) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(shell.scratch, filepath.FromSlash(p.File)))
	if err != nil {
		t.Fatalf("the capture is not in the job: %v", err)
	}
	return string(b)
}

func TestExecInJobStdoutURL(t *testing.T) {
	f, shell := jobFileFixture(t)
	alice := f.as(t, "alice", "mcp:read", "mcp:write")

	res, err := f.server.toolExecInJob(alice, map[string]interface{}{
		"job_id":      "1.0",
		"command":     `printf '\211PNG\r\n\032\n....' && echo oops >&2 && exit 3`,
		"stdout":      "url",
		"ttl_seconds": float64(90),
	})
	if err != nil {
		t.Fatal(err)
	}
	text, st := toolText(t, res)
	validateStructured(t, "exec_in_job", st)
	if st["exit_code"] != float64(3) || st["stderr"] != "oops\n" || st["stdout_bytes"] != float64(12) ||
		st["stdout_content_type"] != "image/png" || st["ttl_seconds"] != float64(90) || st["stdout"] != nil {
		t.Errorf("structured %v", st)
	}
	p := stdoutToken(t, f, st)
	if p.Cluster != 1 || p.Proc != 0 || p.Owner != "alice" || p.Type != "image/png" ||
		!strings.HasPrefix(p.File, jobfile.StdoutDir+"/") || p.File != st["stdout_path"] ||
		strings.Join(p.Authz, ",") != "READ,WRITE" {
		t.Errorf("payload %+v", p)
	}
	if got := captured(t, shell, p); got != "\x89PNG\r\n\x1a\n...." {
		t.Errorf("capture %q", got)
	}
	for _, want := range []string{"curl -fsSL -o stdout.png '", "browser", "exit code 3", "oops"} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "HTCSTDOUT") {
		t.Errorf("the wrapper's report leaked into the text:\n%s", text)
	}
}

func TestExecInJobStdoutURLTypes(t *testing.T) {
	f, shell := jobFileFixture(t)
	alice := f.as(t, "alice", "mcp:read", "mcp:write")
	for _, tc := range []struct {
		command, hint, want string
	}{
		{`echo '{"a": 1}'`, "", "application/json"},
		{`echo hello`, "", "text/plain; charset=utf-8"},
		{`printf '\001\002\003'`, "", "application/octet-stream"},
		{`echo '<svg xmlns="http://www.w3.org/2000/svg"/>'`, "", "text/plain; charset=utf-8"},
		{`echo hello`, "json", "application/json"},
		{`echo hello`, "image/webp", "image/webp"},
		{`echo hello`, "binary", "application/octet-stream"},
	} {
		res, err := f.server.toolExecInJob(alice, map[string]interface{}{
			"job_id": "1.0", "command": tc.command, "stdout": "url", "content_type": tc.hint,
		})
		if err != nil {
			t.Errorf("%s (%q): %v", tc.command, tc.hint, err)
			continue
		}
		_, st := toolText(t, res)
		p := stdoutToken(t, f, st)
		if st["stdout_content_type"] != tc.want || p.Type != tc.want {
			t.Errorf("%s (%q): %v / %q, want %q", tc.command, tc.hint, st["stdout_content_type"], p.Type, tc.want)
		}
	}
	// Refused hints stop the call before anything runs.
	before := len(shell.ran)
	for _, hint := range []string{"text/html", "svg", "application/pdf", "nonsense"} {
		_, err := f.server.toolExecInJob(alice, map[string]interface{}{
			"job_id": "1.0", "command": "echo hi", "stdout": "url", "content_type": hint,
		})
		if err == nil {
			t.Errorf("content_type %q was accepted", hint)
		}
	}
	if _, err := f.server.toolExecInJob(alice, map[string]interface{}{
		"job_id": "1.0", "command": "echo hi", "stdout": "file",
	}); err == nil || !strings.Contains(err.Error(), "'inline' or 'url'") {
		t.Errorf("stdout=file: %v", err)
	}
	if len(shell.ran) != before {
		t.Errorf("a refused call ran %q", shell.ran[before:])
	}
}

// Output over HTTP_API_JOB_FILE_SHARE_MAX_BYTES (100 in the fixture):
// the command ran to the end, the capture is gone, and the result says so.
func TestExecInJobStdoutURLOverflow(t *testing.T) {
	f, shell := jobFileFixture(t)
	alice := f.as(t, "alice", "mcp:read", "mcp:write")
	res, err := f.server.toolExecInJob(alice, map[string]interface{}{
		"job_id": "1.0", "command": `head -c 500 /dev/zero && touch finished`, "stdout": "url",
	})
	if err != nil {
		t.Fatal(err)
	}
	text, st := toolText(t, res)
	validateStructured(t, "exec_in_job", st)
	if st["stdout_overflow"] != true || st["stdout_bytes"] != nil || st["stdout_url"] != nil || st["exit_code"] != float64(0) {
		t.Errorf("structured %v", st)
	}
	if !strings.Contains(text, "more than 100 bytes") || !strings.Contains(text, "ran to completion") {
		t.Errorf("text %s", text)
	}
	if _, err := os.Stat(filepath.Join(shell.scratch, "finished")); err != nil {
		t.Errorf("the command did not run to the end: %v", err)
	}
	left, _ := filepath.Glob(filepath.Join(shell.scratch, jobfile.StdoutDir, "*"))
	if len(left) != 0 {
		t.Errorf("the oversized capture was kept: %v", left)
	}
}

// Each url-mode call prunes the job's captures to the newest few.
func TestExecInJobStdoutURLKeepsTheNewest(t *testing.T) {
	f, shell := jobFileFixture(t)
	alice := f.as(t, "alice", "mcp:read", "mcp:write")
	var files []string
	for i := 0; i < jobfile.KeepStdoutFiles+3; i++ {
		res, err := f.server.toolExecInJob(alice, map[string]interface{}{
			"job_id": "1.0", "command": "echo run", "stdout": "url",
		})
		if err != nil {
			t.Fatal(err)
		}
		_, st := toolText(t, res)
		files = append(files, stdoutToken(t, f, st).File)
	}
	left, _ := filepath.Glob(filepath.Join(shell.scratch, jobfile.StdoutDir, "*"))
	if len(left) != jobfile.KeepStdoutFiles {
		t.Fatalf("%d captures left, want %d: %v", len(left), jobfile.KeepStdoutFiles, left)
	}
	for i, rel := range files {
		_, err := os.Stat(filepath.Join(shell.scratch, filepath.FromSlash(rel)))
		if kept := i >= len(files)-jobfile.KeepStdoutFiles; kept != (err == nil) {
			t.Errorf("capture %d (%s): kept=%v, stat %v", i, rel, kept, err)
		}
	}
}

// Inline mode is what it was: stdout in the result, nothing captured.
func TestExecInJobInlineIsUnchanged(t *testing.T) {
	f, shell := jobFileFixture(t)
	alice := f.as(t, "alice", "mcp:read", "mcp:write")
	for _, mode := range []string{"", "inline"} {
		args := map[string]interface{}{"job_id": "1.0", "command": "echo hello"}
		if mode != "" {
			args["stdout"] = mode
		}
		res, err := f.server.toolExecInJob(alice, args)
		if err != nil {
			t.Fatal(err)
		}
		_, st := toolText(t, res)
		if st["stdout"] != "hello\n" || st["stdout_url"] != nil {
			t.Errorf("stdout=%q: %v", mode, st)
		}
	}
	for _, cmd := range shell.ran {
		if strings.Contains(cmd, "HTCSTDOUT") {
			t.Errorf("inline mode ran the capture wrapper: %q", cmd)
		}
	}
	if _, err := os.Stat(filepath.Join(shell.scratch, jobfile.StdoutDir)); !os.IsNotExist(err) {
		t.Errorf("inline mode made the capture directory: %v", err)
	}
}

// Without what a URL needs, url mode is refused and nothing runs.
func TestExecInJobStdoutURLNeedsSigningAndBase(t *testing.T) {
	f, shell := jobFileFixture(t)
	alice := f.as(t, "alice", "mcp:read", "mcp:write")
	signer := f.server.shareSigner
	f.server.shareSigner = nil
	_, err := f.server.toolExecInJob(alice, map[string]interface{}{"job_id": "1.0", "command": "echo hi", "stdout": "url"})
	if err == nil || !strings.Contains(err.Error(), "signing key") || !strings.Contains(err.Error(), "not run") {
		t.Errorf("no signer: %v", err)
	}
	f.server.shareSigner = signer
	f.server.httpBaseURL = ""
	_, err = f.server.toolExecInJob(alice, map[string]interface{}{"job_id": "1.0", "command": "echo hi", "stdout": "url"})
	if err == nil || !strings.Contains(err.Error(), "HTTP_API_BASE_URL") {
		t.Errorf("no base URL: %v", err)
	}
	// Someone else's job is refused as before, url mode or not.
	f.server.httpBaseURL = "https://ap.example.org/"
	if _, err := f.server.toolExecInJob(alice, map[string]interface{}{"job_id": "2.0", "command": "echo hi", "stdout": "url"}); err == nil {
		t.Error("url mode ran in bob's job")
	}
	if len(shell.ran) != 0 {
		t.Errorf("refused calls ran %q", shell.ran)
	}
}

// interactive_session_exec takes the same parameter: the session's job
// is found in the queue, the capture lands in its sandbox, and the URL
// names that job.
func TestInteractiveSessionExecStdoutURL(t *testing.T) {
	f, shell := jobFileFixture(t)
	ad := fakeschedd.JobAd(7, 0, "alice", 2)
	ad.InsertAttrString("JobBatchName", interactive.BatchNameForSession("work"))
	f.schedd.AddJobs(ad)
	alice := f.as(t, "alice", "mcp:read", "mcp:write")

	res, err := f.server.toolInteractiveSessionExec(alice, map[string]interface{}{
		"session": "work", "command": `echo '[1, 2]'`, "stdout": "url",
	})
	if err != nil {
		t.Fatal(err)
	}
	text, st := toolText(t, res)
	validateStructured(t, "interactive_session_exec", st)
	p := stdoutToken(t, f, st)
	if p.Cluster != 7 || p.Proc != 0 || p.Owner != "alice" || p.Type != "application/json" || st["exit_code"] != float64(0) {
		t.Errorf("payload %+v, structured %v", p, st)
	}
	if got := captured(t, shell, p); got != "[1, 2]\n" {
		t.Errorf("capture %q", got)
	}
	if !strings.Contains(text, "curl -fsSL -o stdout.json") {
		t.Errorf("text %s", text)
	}

	// Inline mode is unchanged.
	res, err = f.server.toolInteractiveSessionExec(alice, map[string]interface{}{"session": "work", "command": "echo hi"})
	if err != nil {
		t.Fatal(err)
	}
	if text, _ := toolText(t, res); !strings.Contains(text, "hi") || strings.Contains(text, "share/jobfile") {
		t.Errorf("inline text %s", text)
	}

	// An empty command is refused rather than wrapped into a real one.
	if _, err := f.server.toolInteractiveSessionExec(alice, map[string]interface{}{
		"session": "work", "command": " ", "stdout": "url",
	}); err == nil || !strings.Contains(err.Error(), "command is required") {
		t.Errorf("empty command: %v", err)
	}
}

func TestExecToolsAdvertiseStdoutURL(t *testing.T) {
	tools := append([]Tool{execInJobTool()}, interactiveTools()...)
	seen := 0
	for _, tool := range tools {
		if tool.Name != "exec_in_job" && tool.Name != "interactive_session_exec" {
			continue
		}
		seen++
		props, _ := tool.InputSchema["properties"].(map[string]interface{})
		for _, p := range []string{"stdout", "content_type", "ttl_seconds"} {
			if _, ok := props[p]; !ok {
				t.Errorf("%s has no %s argument", tool.Name, p)
			}
		}
		if !strings.Contains(tool.Description, "stdout='url'") {
			t.Errorf("%s does not say when to use url mode", tool.Name)
		}
	}
	if seen != 2 {
		t.Errorf("found %d exec tools", seen)
	}
}

// content_type and ttl_seconds belong to url mode; given without it they
// are refused rather than silently ignored.
func TestExecStdoutURLArgumentsNeedURLMode(t *testing.T) {
	f, shell := jobFileFixture(t)
	alice := f.as(t, "alice", "mcp:read", "mcp:write")
	for _, extra := range []map[string]interface{}{
		{"content_type": "png"},
		{"ttl_seconds": float64(60)},
		{"content_type": "png", "stdout": "inline"},
	} {
		args := map[string]interface{}{"job_id": "1.0", "command": "echo hi"}
		for k, v := range extra {
			args[k] = v
		}
		_, err := f.server.toolExecInJob(alice, args)
		if err == nil || !strings.Contains(err.Error(), "only with stdout='url'") {
			t.Errorf("%v: %v", extra, err)
		}
	}
	if len(shell.ran) != 0 {
		t.Errorf("refused calls ran %q", shell.ran)
	}
}

// A command killed at its timeout has no capture to point at: the
// result still carries its stderr and status, says why there is no URL,
// and what it had written is removed from the job.
func TestExecInJobStdoutURLTimeout(t *testing.T) {
	f, shell := jobFileFixture(t)
	alice := f.as(t, "alice", "mcp:read", "mcp:write")
	res, err := f.server.toolExecInJob(alice, map[string]interface{}{
		"job_id": "1.0", "command": "echo partial; echo on-stderr >&2; sleep 30", "stdout": "url",
		"timeout_seconds": float64(1),
	})
	if err != nil {
		t.Fatal(err)
	}
	text, st := toolText(t, res)
	validateStructured(t, "exec_in_job", st)
	if st["timed_out"] != true || st["stdout_url"] != nil || st["stderr"] != "on-stderr\n" ||
		!strings.Contains(fmt.Sprint(st["stdout_error"]), "killed") {
		t.Errorf("structured %v", st)
	}
	if !strings.Contains(text, "no URL") || !strings.Contains(text, "on-stderr") {
		t.Errorf("text %s", text)
	}
	left, _ := filepath.Glob(filepath.Join(shell.scratch, jobfile.StdoutDir, "*"))
	if len(left) != 0 {
		t.Errorf("the partial capture was left behind: %v", left)
	}
	if len(shell.ran) != 2 {
		t.Errorf("want the command and its cleanup, ran %d commands", len(shell.ran))
	}
}

// When the wrapper says why it could not capture, that is the answer,
// with the command's stderr and status beside it.
func TestExecInJobStdoutURLNoScratch(t *testing.T) {
	f, shell := jobFileFixture(t)
	shell.scratch = ""
	alice := f.as(t, "alice", "mcp:read", "mcp:write")
	res, err := f.server.toolExecInJob(alice, map[string]interface{}{
		"job_id": "1.0", "command": "echo hi", "stdout": "url",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, st := toolText(t, res)
	validateStructured(t, "exec_in_job", st)
	if st["stdout_url"] != nil || !strings.Contains(fmt.Sprint(st["stdout_error"]), "scratch directory") ||
		st["exit_code"] != float64(125) {
		t.Errorf("structured %v", st)
	}
}
