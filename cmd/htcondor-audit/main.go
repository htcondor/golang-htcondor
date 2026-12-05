// Command htcondor-audit reads and checks a daemon's audit journal offline.
//
//	htcondor-audit verify <files...>
//	htcondor-audit cat [-from SEQ] <active-file>
//
// verify checks the hash chain, Seq and RotationSeq continuity, and each
// rotated file's hash, across the files given (rotated files, compressed or
// not, and the active file, in any order). It prints every break and every
// gap the journal recorded itself, and exits 1 if it found a break.
//
// cat prints the journal's records in order, from the rotated files through
// the active file, starting at Seq SEQ.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/htcondor/golang-htcondor/audit"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// printf writes to a terminal or pipe; a failed write has nowhere to be reported.
func printf(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

const usage = `usage:
  htcondor-audit verify <files...>
  htcondor-audit cat [-from SEQ] <active-file>
`

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printf(stderr, usage)
		return 2
	}
	switch args[0] {
	case "verify":
		return verify(args[1:], stdout, stderr)
	case "cat":
		return cat(args[1:], stdout, stderr)
	case "-h", "-help", "--help", "help":
		printf(stdout, usage)
		return 0
	}
	printf(stderr, "htcondor-audit: unknown command %q\n%s", args[0], usage)
	return 2
}

func verify(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printf(stderr, usage)
		return 2
	}
	rep := audit.Verify(args...)
	for _, n := range rep.Notices {
		printf(stdout, "notice: %s\n", n)
	}
	for _, b := range rep.Breaks {
		printf(stdout, "BREAK: %s\n", b)
	}
	printf(stdout, "%d files, %d records, %d breaks, %d notices\n", rep.Files, rep.Records, len(rep.Breaks), len(rep.Notices))
	if !rep.OK() {
		return 1
	}
	return 0
}

func cat(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cat", flag.ContinueOnError)
	fs.SetOutput(stderr)
	from := fs.Int64("from", 0, "first Seq to print")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		printf(stderr, usage)
		return 2
	}
	r, err := audit.NewReader(fs.Arg(0), *from)
	if err != nil {
		printf(stderr, "htcondor-audit: %v\n", err)
		return 1
	}
	defer func() { _ = r.Close() }()
	for {
		l, err := r.Next()
		if errors.Is(err, io.EOF) {
			return 0
		}
		if err != nil {
			printf(stderr, "htcondor-audit: %v\n", err)
			return 1
		}
		if _, err := stdout.Write(l.Raw); err != nil {
			printf(stderr, "htcondor-audit: %v\n", err)
			return 1
		}
	}
}
