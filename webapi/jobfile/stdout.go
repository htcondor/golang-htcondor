package jobfile

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Capturing a command's standard output to a file in the job, so the
// exec tools can hand back a URL for it rather than the bytes.
//
// A capture is written as <name>.part in StdoutDir under the scratch
// directory and renamed to <name> when the command finishes, so a
// capture still being written is never pruned. Before each capture the
// finished ones are pruned, newest first by modification time in the
// job: at most KeepStdoutFiles-1 are kept, and only while together they
// come to no more than the size limit for one capture. With the new one
// a job therefore holds at most KeepStdoutFiles captures and twice the
// limit. A .part file left by a command that was killed is removed by
// the server after a timeout, or by the next capture once it is
// staleMinutes old. Captures count against the job's disk like
// anything else it writes, and go away with the sandbox when the job
// ends.

// StdoutDir holds captured output, relative to the scratch directory.
const StdoutDir = ".htcondor-stdout"

// KeepStdoutFiles is how many captures one job keeps, the new one
// included.
const KeepStdoutFiles = 5

// staleMinutes is how old, in minutes, a .part file must be before a
// later capture removes it: longer than any command is let run.
const staleMinutes = "60"

// stdoutMarker starts the line the capture wrapper prints on its own
// standard output, which is otherwise empty: the command's goes to the
// file.
const stdoutMarker = "HTCSTDOUT"

// NewStdoutName returns a fresh capture file name: a timestamp for a
// person reading the directory, and a random part, so two captures do
// not collide and a name cannot be guessed. Pruning goes by the files'
// times in the job, not by this name.
func NewStdoutName(now time.Time) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%020d-%s.out", now.UnixNano(), hex.EncodeToString(b[:])), nil
}

// stdoutScript runs the caller's command ($1) with its standard output
// in the capture $2, after pruning the earlier captures (see above, with
// $3 the size limit and $4 KeepStdoutFiles), and then reports what it
// wrote, with the first 512 bytes in hex for deciding its type. The
// command's exit status is the wrapper's.
//
// The command runs as "$SHELL -c command", which is how the job's sshd
// runs an inline one: under the account's shell, falling back to
// /bin/sh when $SHELL is unset or names no executable (a container
// without the account's shell, say).
//
// At most $3+1 bytes are ever written: past that the rest of the output
// is read and thrown away, so the command runs to the end without
// filling the job's disk, and the over-long capture is deleted. The exit
// status comes back on descriptor 3, which the command does not inherit,
// because in a POSIX sh a pipeline's status is its last command's.
const stdoutScript = `m=` + stdoutMarker + `; dec "$1"; c=$r; dec "$2"; n=$r; dec "$3"; max=$r; dec "$4"; keep=$r; ` +
	`s=${_CONDOR_SCRATCH_DIR:-}; [ -n "$s" ] || { echo "$m ERR ` + CodeNoScratch + `"; exit 125; }; ` +
	`d=$s/` + StdoutDir + `; mkdir -p "$d" 2>/dev/null || { echo "$m ERR nodir"; exit 125; }; ` +
	`find "$d" -type f -name "*.part" -mmin +` + staleMinutes + ` -exec rm -f -- {} + 2>/dev/null; ` +
	`ls -1t "$d" 2>/dev/null | { i=0; t=0; while read -r y; do case $y in *.out) ;; *) continue;; esac; ` +
	`z=$(wc -c < "$d/$y" 2>/dev/null | tr -d " \t"); [ -n "$z" ] || continue; i=$((i + 1)); t=$((t + z)); ` +
	`if [ "$i" -ge "$keep" ] || [ "$t" -gt "$max" ]; then rm -f -- "$d/$y"; fi; done; }; ` +
	`f=$d/$n; p=$f.part; x=${SHELL:-/bin/sh}; [ -x "$x" ] || x=/bin/sh; ` +
	`rc=$( { { "$x" -c "$c" 3>&-; echo $? >&3; } | { head -c $((max + 1)) > "$p"; cat > /dev/null; }; } 3>&1 ); ` +
	`[ -n "$rc" ] || rc=125; ` +
	`z=$(wc -c < "$p" | tr -d " \t"); ` +
	`if [ "$z" -gt "$max" ]; then rm -f -- "$p"; echo "$m OVER $rc"; exit $rc; fi; ` +
	`mv -f -- "$p" "$f" || { rm -f -- "$p"; echo "$m ERR nokeep $rc"; exit $rc; }; ` +
	`echo "$m OK $rc $z $(od -An -tx1 -N512 "$f" | tr -d " \n")"; exit $rc`

// stdoutCleanupScript removes capture $1, finished or not.
const stdoutCleanupScript = `s=${_CONDOR_SCRATCH_DIR:-}; [ -n "$s" ] || exit 0; dec "$1"; ` +
	`rm -f -- "$s/` + StdoutDir + `/$r.part" "$s/` + StdoutDir + `/$r"`

// StdoutCommand wraps cmd so that its standard output goes to the
// capture file name in the job instead of back over the connection. It
// fails only for a command too long to send this way.
func StdoutCommand(cmd, name string, maxBytes int64) (string, error) {
	if err := checkStdoutName(name); err != nil {
		return "", err
	}
	s, err := loginCommand(stdoutScript, cmd, name, strconv.FormatInt(maxBytes, 10), strconv.Itoa(KeepStdoutFiles))
	if errors.Is(err, errTooLong) {
		return "", fmt.Errorf("the command is too long for stdout='url' (about %d KiB once encoded; the limit is %d KiB): "+
			"write it to a file in the job first and run that", len(cmd)/1024+1, maxLoginCommand/1024)
	}
	return s, err
}

// StdoutCleanupCommand removes the capture name, for a command that was
// killed before it could finish its own.
func StdoutCleanupCommand(name string) (string, error) {
	if err := checkStdoutName(name); err != nil {
		return "", err
	}
	return loginCommand(stdoutCleanupScript, name)
}

// checkStdoutName refuses a name NewStdoutName did not make: the
// scripts use it as a file name in StdoutDir without further checks.
func checkStdoutName(name string) error {
	if !strings.HasSuffix(name, ".out") || len(name) > 128 {
		return fmt.Errorf("not a capture name: %q", name)
	}
	for i := 0; i < len(name); i++ {
		if !loginSafe(name[i]) || name[i] == '/' {
			return fmt.Errorf("not a capture name: %q", name)
		}
	}
	return nil
}

// StdoutPath is where the capture name lives, relative to the scratch
// directory: the path a job-file URL for it names.
func StdoutPath(name string) string { return StdoutDir + "/" + name }

// Capture is what the wrapper reported.
type Capture struct {
	// ExitCode is the command's.
	ExitCode int
	// Size is the bytes the command wrote to its standard output, when
	// not Over.
	Size int64
	// Over is set when the output was over the limit: the capture was
	// deleted, and how far over it went is not known.
	Over bool
	// Head is the start of the capture, for deciding its type.
	Head []byte
}

// ErrNoCapture is returned when the wrapper's report is missing: the
// command was killed (a timeout), or the session ended under it.
var ErrNoCapture = errors.New("the command's output was not captured")

// ParseCapture reads the wrapper's report out of everything it printed
// on its standard output.
func ParseCapture(out string) (*Capture, error) {
	lines := strings.Split(out, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		f := strings.Fields(lines[i])
		if len(f) < 2 || f[0] != stdoutMarker {
			continue
		}
		switch f[1] {
		case "ERR":
			switch {
			case len(f) > 2 && f[2] == CodeNoScratch:
				return nil, errors.New("the job did not report a scratch directory to write the output to; the command was not run")
			case len(f) > 2 && f[2] == "nokeep":
				return nil, fmt.Errorf("the command ran, but its output could not be kept in %s in the job's scratch directory", StdoutDir)
			}
			return nil, fmt.Errorf("could not create %s in the job's scratch directory; the command was not run", StdoutDir)
		case "OVER":
			if rc, err := strconv.Atoi(f[len(f)-1]); err == nil && len(f) == 3 {
				return &Capture{ExitCode: rc, Over: true}, nil
			}
		case "OK":
			if len(f) < 4 {
				break
			}
			rc, err1 := strconv.Atoi(f[2])
			size, err2 := strconv.ParseInt(f[3], 10, 64)
			if err1 != nil || err2 != nil || size < 0 {
				break
			}
			c := &Capture{ExitCode: rc, Size: size}
			if len(f) > 4 {
				head, err := hex.DecodeString(f[4])
				if err != nil {
					break
				}
				c.Head = head
			}
			return c, nil
		}
		return nil, fmt.Errorf("malformed report from the job: %q", lines[i])
	}
	return nil, ErrNoCapture
}

// Types a captured output may be served as, by the names a caller may
// use for them. Every one is in passive or is the attachment fallback.
var typeHints = map[string]string{
	"png":                      "image/png",
	"image/png":                "image/png",
	"jpeg":                     "image/jpeg",
	"jpg":                      "image/jpeg",
	"image/jpeg":               "image/jpeg",
	"gif":                      "image/gif",
	"image/gif":                "image/gif",
	"webp":                     "image/webp",
	"image/webp":               "image/webp",
	"text":                     textPlain,
	"txt":                      textPlain,
	"text/plain":               textPlain,
	"json":                     "application/json",
	"application/json":         "application/json",
	"binary":                   octetStream,
	"application/octet-stream": octetStream,
}

const (
	textPlain   = "text/plain; charset=utf-8"
	octetStream = "application/octet-stream"
)

// HintNames lists the content_type values a caller may give.
const HintNames = "png, jpeg, gif, webp, text, json or binary"

// TypeFromHint maps a caller's content-type hint to the type served.
// Only the passive types and the download fallback are accepted: a
// caller choosing text/html would have this server render the job's
// bytes as a page.
func TypeFromHint(hint string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(hint))
	if i := strings.IndexByte(h, ';'); i >= 0 {
		h = strings.TrimSpace(h[:i])
	}
	if ct, ok := typeHints[h]; ok {
		return ct, nil
	}
	return "", fmt.Errorf("content_type %q is not one this server serves; use %s", hint, HintNames)
}

// Sniff decides a capture's type from its first bytes, among the same
// types: an image format by its signature, text if it is text (JSON if
// it starts like JSON), and otherwise a download.
func Sniff(head []byte) string {
	switch ct := http.DetectContentType(head); {
	case ct == "image/png", ct == "image/jpeg", ct == "image/gif", ct == "image/webp":
		return ct
	case strings.HasPrefix(ct, "text/plain"):
		if t := strings.TrimLeft(string(head), " \t\r\n"); strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
			return "application/json"
		}
		return textPlain
	}
	return octetStream
}

// ServedType checks a type carried in a share token against the types a
// capture may be served as, and says whether it is shown inline.
func ServedType(ct string) (inline, ok bool) {
	switch ct {
	case octetStream:
		return false, true
	case "image/png", "image/jpeg", "image/gif", "image/webp", textPlain, "application/json":
		return true, true
	}
	return false, false
}

// extensions name a download of each served type.
var extensions = map[string]string{
	"image/png":        ".png",
	"image/jpeg":       ".jpg",
	"image/gif":        ".gif",
	"image/webp":       ".webp",
	textPlain:          ".txt",
	"application/json": ".json",
	octetStream:        ".bin",
}

// StdoutFilename is the name a browser saves a capture of type ct as.
func StdoutFilename(ct string) string {
	if ext, ok := extensions[ct]; ok {
		return "stdout" + ext
	}
	return "stdout"
}
