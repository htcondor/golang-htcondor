// Command htcondor-audit reads and checks a daemon's audit journal: its files
// offline, or the daemon's journal over AUDIT_READ.
//
//	htcondor-audit verify <files...>
//	htcondor-audit cat [-from SEQ] <active-file>
//	htcondor-audit cat -remote <addr> [-from SEQ] [-follow]
//
// verify checks the hash chain, Seq and RotationSeq continuity, and each
// rotated file's hash, across the files given (rotated files, plain or
// compressed with zstd or gzip, and the active file, in any order). It prints every break and every
// gap the journal recorded itself, and exits 1 if it found a break.
//
// cat prints the journal's records in order, from the rotated files through
// the active file, plain or compressed, starting at Seq SEQ. With -remote it reads the journal of
// the daemon at addr over AUDIT_READ, authenticating as HTCondor's
// configuration says (the daemon admits the identities in its ALLOW_AUDIT, or
// those holding DAEMON while that is unset); -follow then keeps printing new
// records until interrupted.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/htcondor/cedar/commands"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/config"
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
  htcondor-audit cat -remote <addr> [-from SEQ] [-follow]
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
	remote := fs.String("remote", "", "read the journal of the daemon at this address over AUDIT_READ")
	follow := fs.Bool("follow", false, "with -remote, keep printing new records until interrupted")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *remote != "" {
		if fs.NArg() != 0 {
			printf(stderr, usage)
			return 2
		}
		return catRemote(*remote, *from, *follow, stdout, stderr)
	}
	if fs.NArg() != 1 || *follow {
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

func catRemote(addr string, from int64, follow bool, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := config.NewWithOptions(config.ConfigOptions{Subsystem: "TOOL"})
	if err != nil {
		printf(stderr, "htcondor-audit: configuration: %v\n", err)
		return 1
	}
	sec, err := htcondor.GetSecurityConfigOrDefault(ctx, cfg, commands.AUDIT_READ, "CLIENT", addr)
	if err != nil {
		printf(stderr, "htcondor-audit: security configuration: %v\n", err)
		return 1
	}
	err = audit.ReadRemote(ctx, addr, sec, audit.ReadRequest{FromSeq: from, Follow: follow}, audit.ReadCallbacks{
		Header: func(h audit.Header) error {
			if h.Gap {
				printf(stderr, "htcondor-audit: Seq %d-%d are no longer retained; starting at %d\n", h.GapFirstSeq, h.GapLastSeq, h.OldestSeq)
			}
			return nil
		},
		Line: func(raw []byte) error {
			_, err := stdout.Write(raw)
			return err
		},
	})
	if err != nil && ctx.Err() == nil {
		printf(stderr, "htcondor-audit: %v\n", err)
		return 1
	}
	return 0
}
