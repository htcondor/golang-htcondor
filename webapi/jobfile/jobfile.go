// Package jobfile reads one file out of a running job's scratch
// directory over condor_ssh_to_job, for the share URL that hands that
// file to somebody without passing it through an agent's context.
//
// Nothing is staged. The command this package builds runs inside the
// sandbox and does both halves of the job: it resolves the path and
// refuses anything outside the scratch directory, then, when asked to,
// streams the file to its standard output behind a one-line header.
// The caller reads the header, and copies exactly the number of bytes
// it names into the HTTP response.
//
// The confinement is a policy, not a security boundary. The command
// runs as the job's owner, who is the only person a URL can be minted
// for, and who can read anything the job can through exec_in_job. What
// it prevents is a URL that serves the owner's home directory, or a
// file on the execute node, to whoever the URL is handed to.
package jobfile

import (
	"bufio"
	"errors"
	"fmt"
	"mime"
	"path"
	"strconv"
	"strings"
)

// DefaultMaxBytes is the largest file served when no limit is
// configured. Big enough for a screenshot, a log or a small result
// file; anything bigger belongs in the job's output sandbox.
const DefaultMaxBytes int64 = 256 << 20

// MaxPathBytes bounds the path a caller may name. PATH_MAX on Linux.
const MaxPathBytes = 4096

// marker starts the header line the command prints. A shell rc file
// can print before the command runs, so the reader skips lines until
// it finds this.
const marker = "HTCJOBFILE"

// maxPreamble is how much output before the header the reader will
// skip before deciding the header is not coming.
const maxPreamble = 64 * 1024

// Refusal codes the command reports, and their meaning.
const (
	CodeNoScratch  = "noscratch"
	CodeNotFound   = "notfound"
	CodeUnresolved = "unresolved"
	CodeOutside    = "outside"
	CodeNotRegular = "notregular"
	CodeUnreadable = "unreadable"
	CodeTooLarge   = "toolarge"
)

// Refusal is the command's answer when it will not serve the file.
type Refusal struct {
	Code string
	Path string
	// Size is the file's size, for CodeTooLarge.
	Size int64
	// Max is the limit the file was over, for CodeTooLarge.
	Max int64
}

func (r *Refusal) Error() string {
	switch r.Code {
	case CodeNoScratch:
		return "the job did not report a scratch directory (_CONDOR_SCRATCH_DIR), so there is nothing to resolve the path against"
	case CodeNotFound:
		return fmt.Sprintf("%q does not exist in the job's scratch directory", r.Path)
	case CodeUnresolved:
		return fmt.Sprintf("%q could not be resolved to a real path inside the job", r.Path)
	case CodeOutside:
		return fmt.Sprintf("%q resolves to a file outside the job's scratch directory (through a symbolic link); "+
			"only files inside it are served", r.Path)
	case CodeNotRegular:
		return fmt.Sprintf("%q is not a regular file (a directory, socket or device); only one regular file is served per URL", r.Path)
	case CodeUnreadable:
		return fmt.Sprintf("%q cannot be read as the job's owner", r.Path)
	case CodeTooLarge:
		return fmt.Sprintf("%q is %d bytes, over the %d-byte limit for one file; "+
			"transfer it as job output instead (create_output_download_url once the job has written it back)",
			r.Path, r.Size, r.Max)
	}
	return fmt.Sprintf("%q was refused by the job (%s)", r.Path, r.Code)
}

// CleanPath checks a path a caller named and returns its clean form.
//
// Refused: empty, absolute, any ".." component, anything that cleans
// to the scratch directory itself, control characters -- a newline
// would split the command's header, and none of them belong in a name
// somebody types -- and '!', which a csh login shell would expand.
func CleanPath(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("path is required: a file relative to the job's scratch directory, e.g. 'screenshot.png'")
	}
	if len(p) > MaxPathBytes {
		return "", fmt.Errorf("path is %d bytes; the limit is %d", len(p), MaxPathBytes)
	}
	for _, c := range p {
		if c < 0x20 || c == 0x7f {
			return "", errors.New("path contains a control character")
		}
	}
	if strings.Contains(p, "!") {
		return "", errors.New("path contains '!'; rename the file, or copy it to a name without one")
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, "~") {
		return "", fmt.Errorf("path %q is absolute; name the file relative to the job's scratch directory "+
			"(its working directory), e.g. 'outputs/result.json'", p)
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return "", fmt.Errorf("path %q contains '..'; only files inside the job's scratch directory are served", p)
		}
	}
	clean := path.Clean(p)
	if clean == "." {
		return "", fmt.Errorf("path %q names the scratch directory itself; name one file in it", p)
	}
	return clean, nil
}

// script is the command run inside the job, as one line of POSIX sh.
// It is handed to the login shell as loginCommand describes; the path,
// the limit and the mode arrive encoded as $1, $2 and $3.
//
// Resolution prefers realpath(1), then readlink -f, and falls back to
// resolving the directory with cd -P and refusing a final component
// that is itself a symbolic link, so a container with neither tool
// still gets the confinement right rather than skipping it.
const script = `m=` + marker + `; dec "$1"; p=./$r; dec "$2"; max=$r; dec "$3"; mode=$r; ` +
	`die() { echo "$m ERR $1 $2"; exit 0; }; ` +
	`s=${_CONDOR_SCRATCH_DIR:-}; [ -n "$s" ] || die ` + CodeNoScratch + `; ` +
	`s=$(cd -P -- "$s" 2>/dev/null && pwd -P) || die ` + CodeNoScratch + `; ` +
	`cd -- "$s" || die ` + CodeNoScratch + `; ` +
	`[ -e "$p" ] || die ` + CodeNotFound + `; ` +
	`t=$(realpath -- "$p" 2>/dev/null) || t=$(readlink -f -- "$p" 2>/dev/null) || t=; ` +
	`if [ -z "$t" ]; then ` +
	`d=$(cd -P -- "$(dirname -- "$p")" 2>/dev/null && pwd -P) || die ` + CodeUnresolved + `; ` +
	`b=$(basename -- "$p"); [ -L "$d/$b" ] && die ` + CodeUnresolved + `; t=$d/$b; fi; ` +
	`case $t in "$s"/*) ;; *) die ` + CodeOutside + `;; esac; ` +
	`[ -f "$t" ] || die ` + CodeNotRegular + `; ` +
	`[ -r "$t" ] || die ` + CodeUnreadable + `; ` +
	`z=$(wc -c < "$t" | tr -d " \t") || die ` + CodeUnreadable + `; ` +
	`[ "$z" -le "$max" ] || die ` + CodeTooLarge + ` "$z"; ` +
	`echo "$m OK $z"; ` +
	`[ "$mode" = stream ] || exit 0; ` +
	`exec cat -- "$t"`

// Command is what to run in the job for rel, a path CleanPath
// accepted. With stream false it only checks the file and prints the
// header; with stream true the file's bytes follow the header.
func Command(rel string, maxBytes int64, stream bool) string {
	mode := "check"
	if stream {
		mode = "stream"
	}
	// rel passed CleanPath: no NUL, and at most MaxPathBytes, so it
	// cannot make the command too long.
	cmd, _ := loginCommand(script, rel, strconv.FormatInt(maxBytes, 10), mode)
	return cmd
}

// ReadHeader reads the command's header from r, skipping anything a
// shell printed first, and returns the size of the file that follows.
// A refusal comes back as a *Refusal naming rel and maxBytes.
func ReadHeader(r *bufio.Reader, rel string, maxBytes int64) (int64, error) {
	skipped := 0
	for {
		line, err := r.ReadString('\n')
		if size, done, herr := parseHeaderLine(strings.TrimRight(line, "\r\n"), rel, maxBytes); done {
			return size, herr
		}
		if err != nil {
			return 0, fmt.Errorf("the job's shell ended without answering: %w", err)
		}
		skipped += len(line)
		if skipped > maxPreamble {
			return 0, errors.New("the job's shell printed too much before answering")
		}
	}
}

// ParseOutput reads the header out of the whole output of a check-mode
// Command.
func ParseOutput(out, rel string, maxBytes int64) (int64, error) {
	for _, line := range strings.Split(out, "\n") {
		if size, done, err := parseHeaderLine(strings.TrimRight(line, "\r"), rel, maxBytes); done {
			return size, err
		}
	}
	return 0, errors.New("the job's shell did not answer the file check")
}

// parseHeaderLine reports whether line is the header, and if so what
// it says.
func parseHeaderLine(line, rel string, maxBytes int64) (size int64, done bool, err error) {
	fields := strings.Fields(line)
	if len(fields) < 2 || fields[0] != marker {
		return 0, false, nil
	}
	switch fields[1] {
	case "OK":
		if len(fields) != 3 {
			return 0, true, fmt.Errorf("malformed answer from the job: %q", line)
		}
		n, perr := strconv.ParseInt(fields[2], 10, 64)
		if perr != nil || n < 0 {
			return 0, true, fmt.Errorf("malformed size from the job: %q", line)
		}
		return n, true, nil
	case "ERR":
		if len(fields) < 3 {
			return 0, true, fmt.Errorf("malformed answer from the job: %q", line)
		}
		ref := &Refusal{Code: fields[2], Path: rel, Max: maxBytes}
		if len(fields) > 3 {
			ref.Size, _ = strconv.ParseInt(fields[3], 10, 64)
		}
		return 0, true, ref
	}
	return 0, false, nil
}

// passive are the types served inline: ones a browser displays without
// running anything in them. Everything else is an attachment.
//
// XML is deliberately text/plain. Served as application/xml a browser
// parses it as a document, and an XHTML namespace in it runs script
// with this server's origin.
var passive = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
	".txt":  "text/plain; charset=utf-8",
	".log":  "text/plain; charset=utf-8",
	".out":  "text/plain; charset=utf-8",
	".err":  "text/plain; charset=utf-8",
	".csv":  "text/plain; charset=utf-8",
	".tsv":  "text/plain; charset=utf-8",
	".md":   "text/plain; charset=utf-8",
	".xml":  "text/plain; charset=utf-8",
	".yaml": "text/plain; charset=utf-8",
	".yml":  "text/plain; charset=utf-8",
	".json": "application/json",
}

// ContentType is the type rel is served as, and whether a browser may
// show it inline. Anything not known to be passive is
// application/octet-stream and downloaded.
func ContentType(rel string) (contentType string, inline bool) {
	if ct, ok := passive[strings.ToLower(path.Ext(rel))]; ok {
		return ct, true
	}
	return "application/octet-stream", false
}

// Disposition is the Content-Disposition for rel: inline or attachment,
// with the file's base name.
func Disposition(rel string, inline bool) string {
	kind := "attachment"
	if inline {
		kind = "inline"
	}
	if d := mime.FormatMediaType(kind, map[string]string{"filename": path.Base(rel)}); d != "" {
		return d
	}
	return kind
}
