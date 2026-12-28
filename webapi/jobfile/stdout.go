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
// The file lives in StdoutDir under the scratch directory, named so that
// names sort by age. Before each capture the oldest are deleted so that,
// with the new one, at most KeepStdoutFiles remain: a URL for an older
// capture stops working once that many newer ones have been made in the
// same job. They count against the job's disk like anything else it
// writes, and go away with the sandbox when the job ends.

// StdoutDir holds captured output, relative to the scratch directory.
const StdoutDir = ".htcondor-stdout"

// KeepStdoutFiles is how many captures one job keeps, the new one
// included.
const KeepStdoutFiles = 5

// stdoutMarker starts the line the capture wrapper prints on its own
// standard output, which is otherwise empty: the command's goes to the
// file.
const stdoutMarker = "HTCSTDOUT"

// NewStdoutName returns a fresh capture file name: a fixed-width
// timestamp, so names sort by age, and a random part, so two captures in
// the same second do not collide and a name cannot be guessed.
func NewStdoutName(now time.Time) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%020d-%s.out", now.UnixNano(), hex.EncodeToString(b[:])), nil
}

// stdoutScript runs the caller's command ($1) under the account's own
// shell with its standard output in the file $2 under StdoutDir, after
// pruning the directory to $4-1 older captures, and then reports what it
// wrote, with the first 512 bytes in hex for deciding its type. The
// command's exit status is the wrapper's.
//
// At most $3+1 bytes are ever written: past that the rest of the output
// is read and thrown away, so the command runs to the end without
// filling the job's disk, and the over-long capture is deleted. The exit
// status comes back on descriptor 3, which the command does not inherit,
// because in a POSIX sh a pipeline's status is its last command's.
//
// Like the file-read script, one line with no single quote and no '!'.
// The pruning only ever removes names ending .out, and every name in the
// directory is one NewStdoutName made.
const stdoutScript = `m=` + stdoutMarker + `; c=$1; n=$2; max=$3; keep=$4; ` +
	`s=${_CONDOR_SCRATCH_DIR:-}; [ -n "$s" ] || { echo "$m ERR ` + CodeNoScratch + `"; exit 125; }; ` +
	`d=$s/` + StdoutDir + `; mkdir -p "$d" 2>/dev/null || { echo "$m ERR nodir"; exit 125; }; ` +
	`k=$(ls -1 "$d" | grep -c "[.]out\$"); ` +
	`if [ "$k" -ge "$keep" ]; then ls -1 "$d" | grep "[.]out\$" | sort | head -n $((k - keep + 1)) | ` +
	`while read -r x; do case $x in *.out) rm -f -- "$d/$x";; esac; done; fi; ` +
	`f=$d/$n; ` +
	`rc=$( { { ${SHELL:-/bin/sh} -c "$c" 3>&-; echo $? >&3; } | { head -c $((max + 1)) > "$f"; cat > /dev/null; }; } 3>&1 ); ` +
	`[ -n "$rc" ] || rc=125; ` +
	`z=$(wc -c < "$f" | tr -d " \t"); ` +
	`if [ "$z" -gt "$max" ]; then rm -f -- "$f"; echo "$m OVER $rc"; exit $rc; fi; ` +
	`echo "$m OK $rc $z $(od -An -tx1 -N512 "$f" | tr -d " \n")"; exit $rc`

// StdoutCommand wraps cmd so that its standard output goes to the
// capture file name in the job instead of back over the connection.
func StdoutCommand(cmd, name string, maxBytes int64) string {
	return fmt.Sprintf("/bin/sh -c %s sh %s %s %d %d",
		shellQuote(stdoutScript), shellQuote(cmd), shellQuote(name), maxBytes, KeepStdoutFiles)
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
			if len(f) > 2 && f[2] == CodeNoScratch {
				return nil, errors.New("the job did not report a scratch directory to write the output to; the command was not run")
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
