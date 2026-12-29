package jobfile

import (
	"errors"
	"fmt"
	"strings"
)

// The commands this package builds run in the job through
// condor_ssh_to_job, whose sshd hands the command string to the
// account's login shell. That shell may be csh or tcsh, where a newline
// inside single quotes is a syntax error and '!' starts a history
// substitution even inside them, so the usual single-quoting for a
// POSIX shell is not enough.
//
// The string the login shell parses is therefore built from two parts:
//
//   - a fixed /bin/sh script in single quotes, written in this package,
//     holding no single quote, no '!', no newline and no backslash
//     followed by a backslash or a quote (the escapes fish honours in
//     single quotes);
//   - the arguments, each encoded into loginSafe characters, which mean
//     the same thing to every shell, and decoded again by the script.
//
// Nothing a caller supplies reaches the login shell in any other form.

// maxLoginCommand bounds the whole string handed to the login shell:
// Linux refuses a single argument over 128 KiB (MAX_ARG_STRLEN), and
// the string is one argument to the login shell's -c.
const maxLoginCommand = 120 * 1024

// errTooLong is returned for a command whose encoded form is over
// maxLoginCommand.
var errTooLong = errors.New("the command is too long to send this way")

// loginSafe reports whether c passes through every login shell as
// itself, unquoted, after the first character of a word.
func loginSafe(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	case c == '.', c == '/', c == '=', c == '-':
		return true
	}
	return false
}

// encodeArg encodes s as one word of loginSafe characters: an 'x' (so
// the word never starts with '-', '=' or '~', and is never empty), then
// each safe byte as itself and every other byte as '_' and three octal
// digits. decodePrelude reverses it.
func encodeArg(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 1)
	b.WriteByte('x')
	for i := 0; i < len(s); i++ {
		c := s[i]
		if loginSafe(c) {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "_%03o", c)
	}
	return b.String()
}

// decodePrelude defines dec, which sets r to the argument encodeArg
// encoded. Each '_' becomes a backslash (made with printf, so the script
// holds none of its own), giving a printf format of octal escapes and
// plain characters; the X guards trailing newlines from the command
// substitution. sed does the replacing where there is one, and a loop
// of shell builtins where there is not.
const decodePrelude = `bs=$(printf "\134"); dec() { ` +
	`if command -v sed >/dev/null 2>&1; then df=$(printf %s "$1" | sed "s/_/$bs$bs/g"); ` +
	`else de=$1; df=; while :; do case $de in *_*) df=$df${de%%_*}$bs; de=${de#*_};; *) df=$df$de; break;; esac; done; fi; ` +
	`r=$(printf "${df}X"); r=${r#x}; r=${r%X}; }; `

// loginCommand is the string to hand the login shell: /bin/sh running
// script with args as $1, $2, ..., each encoded. The script calls dec
// on each argument it reads.
func loginCommand(script string, args ...string) (string, error) {
	var b strings.Builder
	b.WriteString("/bin/sh -c '")
	b.WriteString(decodePrelude)
	b.WriteString(script)
	b.WriteString("' sh")
	for _, a := range args {
		if strings.IndexByte(a, 0) >= 0 {
			return "", errors.New("the command contains a NUL byte")
		}
		b.WriteByte(' ')
		b.WriteString(encodeArg(a))
	}
	if b.Len() > maxLoginCommand {
		return "", errTooLong
	}
	return b.String(), nil
}

// scriptIsLoginSafe reports what, if anything, keeps script from being
// single-quoted for every login shell.
func scriptIsLoginSafe(script string) error {
	for _, bad := range []string{"'", "!", "\n", "\r", `\\`, `\'`} {
		if strings.Contains(script, bad) {
			return fmt.Errorf("the script contains %q", bad)
		}
	}
	return nil
}
