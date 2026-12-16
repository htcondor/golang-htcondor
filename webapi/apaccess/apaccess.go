// Package apaccess lets a job use the access point it was submitted from:
// condor_submit, condor_q and the rest, run inside the job, reach that
// access point's schedd as the job's owner.
//
// Two halves meet in the job's sandbox.
//
// The credential. A job asks for one by naming Service among its OAuth
// services (`use_oauth_services = htcondor_ap`, the OAuthServicesNeeded
// attribute). The API server stores an IDTOKEN for the job's owner in the
// credd under that name and replaces it before it expires; the shadow and
// starter carry it to $_CONDOR_CREDS/htcondor_ap.use, and fetch it again
// every SEC_CREDENTIAL_REFRESH seconds while the job runs. The stored
// credential is the bare token, so $_CONDOR_CREDS is itself a directory
// HTCondor's tools can read tokens from (SEC_TOKEN_DIRECTORY), and
// nothing in the job has to copy or rename a renewed one.
//
// The environment. Any job may ask for the credential; only the sessions
// this server starts are also set up to use it. Their own script runs
// SetupScript, which writes a directory holding an environment file, a
// shell start-up, and a condor_submit that spools. No other job is
// changed.
package apaccess

import (
	"regexp"
	"strings"

	htcondor "github.com/htcondor/golang-htcondor"
)

const (
	// Service is the OAuth service name a job asks for the credential by.
	Service = htcondor.AccessPointService

	// CredentialFile is the credential's name in $_CONDOR_CREDS.
	CredentialFile = Service + ".use"

	// SessionAttr marks a job whose script ran SetupScript, so whoever
	// opens a shell in it knows to open LoginCommand.
	SessionAttr = "HTCondorAPIAccessPointShell"

	// Dir is the directory SetupScript writes, in the job's scratch
	// directory. It starts with a dot, so file transfer leaves it behind.
	Dir = ".htcondor-ap"
)

// Settings say how the tools in a job find the access point.
type Settings struct {
	// Schedd is the schedd's Name, as the collector lists it.
	Schedd string
	// Collector is the access point's COLLECTOR_HOST.
	Collector string
	// UIDDomain is the access point's UID_DOMAIN; may be empty.
	UIDDomain string
}

// Valid reports whether s names both a schedd and a collector to find it
// in, on values that fit one line of a shell script.
func (s Settings) Valid() bool {
	return s.Schedd != "" && strings.TrimSpace(s.Collector) != "" &&
		!strings.ContainsAny(s.Schedd+s.Collector+s.UIDDomain, "\r\n\x00")
}

var (
	// attributeLine matches the job attribute set directly.
	attributeLine = regexp.MustCompile(`(?im)^[ \t]*(?:\+|MY\.)OAuthServicesNeeded[ \t]*=(.*)$`)
	// queueLine matches a queue statement.
	queueLine = regexp.MustCompile(`(?im)^[ \t]*queue(?:\s|$)`)
)

// splitServices reads a list of OAuth services as HTCondor does.
func splitServices(value string) []string {
	return strings.FieldsFunc(value, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\r'
	})
}

// Requested reports whether a submit file asks for the credential, by the
// submit command or by the job attribute. A file that does not parse asks
// for nothing: its submission fails, and says why.
func Requested(submitFile string) bool {
	if !strings.Contains(strings.ToLower(submitFile), Service) {
		return false
	}
	sf, err := htcondor.ParseSubmitFile(strings.NewReader(submitFile))
	if err != nil {
		return false
	}
	if ListNames(strings.Join(sf.OAuthServicesNeeded(), ",")) {
		return true
	}
	if ad, err := sf.MakeJobAd(htcondor.JobID{Cluster: 1}, nil); err == nil {
		services, _ := ad.EvaluateAttrString("OAuthServicesNeeded")
		return ListNames(services)
	}
	// A file whose ad needs its queue items to make.
	set := attributeLine.FindAllStringSubmatch(submitFile, -1)
	return len(set) > 0 && ListNames(strings.ReplaceAll(set[len(set)-1][1], `"`, ""))
}

// ListNames reports whether an OAuthServicesNeeded value includes Service.
func ListNames(services string) bool {
	for _, name := range splitServices(services) {
		if strings.EqualFold(name, Service) {
			return true
		}
	}
	return false
}

// IsCredential reports whether a credential stored for service and handle,
// which may be empty, is the one this package describes: the credd joins
// the two with an underscore.
func IsCredential(service, handle string) bool {
	if handle != "" {
		service += "_" + handle
	}
	return strings.EqualFold(service, Service)
}

// AddToSubmit makes a session's submit file ask for the credential, with
// any services it asks for already, and marks the job as set up to use it.
func AddToSubmit(submitFile string) string {
	add := "use_oauth_services = $(use_oauth_services) $(UseOAuthServices) " + Service + "\n" +
		"+" + SessionAttr + " = true\n"
	if at := queueLine.FindStringIndex(submitFile); at != nil {
		return submitFile[:at[0]] + add + submitFile[at[0]:]
	}
	return submitFile + "\n" + add
}

// AddToScript makes a session's script write the directory before it does
// anything else. With source, the script's own environment is set up too,
// for a script that starts a server whose terminals inherit it. The
// script's first line must be its #! line.
func AddToScript(script string, s Settings, source bool) string {
	shebang, rest, _ := strings.Cut(script, "\n")
	prologue := SetupScript(s)
	if source {
		prologue += sourceEnv + "\n"
	}
	return shebang + "\n" + prologue + rest
}

// The commands below run through condor_ssh_to_job_shell_setup, which
// word-splits a command and evals it: each is a single line holding
// nothing the shell would glob before the eval.
const (
	dirInJob  = `"${_CONDOR_SCRATCH_DIR:-.}/` + Dir
	sourceEnv = `if [ -r ` + dirInJob + `/env.sh" ]; then . ` + dirInJob + `/env.sh"; fi`

	// awaitLogin gives a job reached before its script has written the
	// directory some seconds to do so.
	awaitLogin = `n=0; while [ ! -r ` + dirInJob + `/login" ] && [ "$n" -lt 10 ]; do sleep 1; n=$((n+1)); done; `

	// LoginCommand starts the session's interactive shell, or a plain one
	// in a job that never wrote the directory. It is for a job marked
	// with SessionAttr, and, where the caller wants a terminal, one that
	// HasTerminal is true of.
	LoginCommand = awaitLogin +
		`if [ -r ` + dirInJob + `/login" ]; then exec /bin/sh ` + dirInJob + `/login"; fi; ` +
		`exec "${_CONDOR_SHELL:-${SHELL:-/bin/sh}}"`
)

// Command is cmd, run with the environment set up when the job has one to
// set up. It is safe in any job.
func Command(cmd string) string { return sourceEnv + "; " + cmd }

// LoginScript is the path of the login script, for a server that takes
// the command its terminals run. $_CONDOR_SCRATCH_DIR is left for the
// shell to expand.
const LoginScript = `${_CONDOR_SCRATCH_DIR:-$PWD}/` + Dir + `/login`

// SetupScript renders the fragment of /bin/sh that writes the directory.
// It is safe under set -eu, changes nothing in the calling shell, and a
// failure leaves the session as it would have been without it.
func SetupScript(s Settings) string {
	return strings.NewReplacer(
		"@DIR@", Dir,
		"@CREDENTIAL@", CredentialFile,
		"@SCHEDD@", quote(s.Schedd),
		"@COLLECTOR@", quote(s.Collector),
		"@UID_DOMAIN@", uidDomainLine(s.UIDDomain),
		// A domain no execute node has. Spooled input is on the access
		// point and nowhere else, so a job must never match a machine on
		// the grounds that it shares this one's file system.
		"@FILESYSTEM_DOMAIN@", quote("spooled."+s.Schedd),
	).Replace(setupTemplate)
}

func uidDomainLine(domain string) string {
	if domain == "" {
		return ""
	}
	return "\texport _CONDOR_UID_DOMAIN=" + quote(domain) + "\n"
}

// quote wraps s for /bin/sh.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

const setupTemplate = `# Let HTCondor's tools in this session reach the access point it came from.
(
set +e
umask 077
DEST="${_CONDOR_SCRATCH_DIR:-$PWD}/@DIR@"
# Written aside and renamed, so a shell finds all of it or none.
AP="$DEST.new"
rm -rf "$AP" "$DEST"
mkdir -p "$AP/bin" || exit 0

cat > "$AP/env.sh" <<'HTCONDOR_AP_EOF'
# Sourced by this session's shells. CONDOR_CONFIG is replaced because the
# execute node's own configuration, where there is one, describes the
# execute node. The token directory is the one the starter keeps current.
_htc_scratch="${_CONDOR_SCRATCH_DIR:-$PWD}"
_htc_creds="${_CONDOR_CREDS:-}"
if [ ! -d "$_htc_creds" ]; then _htc_creds="$_htc_scratch/.condor_creds"; fi
if [ -r "$_htc_creds/@CREDENTIAL@" ]; then
	export CONDOR_CONFIG=ONLY_ENV
	export _CONDOR_SCHEDD_HOST=@SCHEDD@
	export _CONDOR_COLLECTOR_HOST=@COLLECTOR@
@UID_DOMAIN@	export _CONDOR_FILESYSTEM_DOMAIN=@FILESYSTEM_DOMAIN@
	export _CONDOR_SEC_CLIENT_AUTHENTICATION_METHODS=IDTOKENS
	export _CONDOR_SEC_TOKEN_DIRECTORY="$_htc_creds"
	# First, not merely present: a login shell's start-up can put another
	# condor_submit ahead of it.
	case "${PATH:-}:" in
	"$_htc_scratch/@DIR@/bin:"*) ;;
	*) export PATH="$_htc_scratch/@DIR@/bin:${PATH:-/usr/local/bin:/usr/bin:/bin}" ;;
	esac
	# The starter's own tools, where nothing else on PATH has them.
	if [ -d "${_CONDOR_BIN:-}" ]; then
		case ":$PATH:" in
		*":$_CONDOR_BIN:"*) ;;
		*) export PATH="$PATH:$_CONDOR_BIN" ;;
		esac
	fi
fi
unset _htc_scratch _htc_creds
HTCONDOR_AP_EOF

cat > "$AP/bashrc" <<'HTCONDOR_AP_EOF'
# What bash reads as a login shell, and then the session's environment:
# /etc/profile sets PATH afresh on some systems.
unset BASH_ENV
if [ -r /etc/profile ]; then . /etc/profile; fi
for _htc_rc in "${HOME:-}/.bash_profile" "${HOME:-}/.bash_login" "${HOME:-}/.profile"; do
	if [ -r "$_htc_rc" ]; then . "$_htc_rc"; break; fi
done
unset _htc_rc
. "${_CONDOR_SCRATCH_DIR:-.}/@DIR@/env.sh"
HTCONDOR_AP_EOF

cat > "$AP/login" <<'HTCONDOR_AP_EOF'
#!/bin/sh
# An interactive shell in this session.
AP="${_CONDOR_SCRATCH_DIR:-.}/@DIR@"
. "$AP/env.sh"
if [ -n "${_CONDOR_SLOT_NAME:-}" ]; then echo "Welcome to ${_CONDOR_SLOT_NAME}!"; fi
if [ -n "${_CONDOR_JOB_PIDS:-}" ]; then echo "Your condor job is running with pid(s) ${_CONDOR_JOB_PIDS}."; fi
for sh in "${_CONDOR_SHELL:-}" "${SHELL:-}" /bin/bash /bin/sh; do
	if [ -n "$sh" ] && [ -x "$sh" ]; then break; fi
done
case "${sh##*/}" in
bash)
	if [ -t 0 ]; then exec "$sh" --rcfile "$AP/bashrc" -i; fi
	# Commands on standard input, as from "ssh job < script".
	BASH_ENV="$AP/bashrc"
	export BASH_ENV
	exec "$sh"
	;;
*) exec "$sh" -l ;;
esac
HTCONDOR_AP_EOF

cat > "$AP/bin/find-tool" <<'HTCONDOR_AP_EOF'
# Sourced: sets REAL to the $TOOL that is not the one in this directory.
REAL=""
here="$(cd "$(dirname "$0")" && pwd -P)"
old_ifs="$IFS"
IFS=:
for d in ${PATH:-} ${_CONDOR_BIN:-} /usr/bin /usr/local/bin; do
	if [ -z "$d" ] || [ ! -x "$d/$TOOL" ]; then continue; fi
	if [ "$(cd "$d" && pwd -P)" = "$here" ]; then continue; fi
	REAL="$d/$TOOL"
	break
done
IFS="$old_ifs"
if [ -z "$REAL" ]; then
	echo "$TOOL: HTCondor's command-line tools are not installed in this job's environment." >&2
	exit 127
fi
HTCONDOR_AP_EOF

cat > "$AP/bin/condor_submit" <<'HTCONDOR_AP_EOF'
#!/bin/sh
# condor_submit, sending the job's input files to the access point: it
# cannot read this directory, as it could one on its own disk.
TOOL=condor_submit
. "$(dirname "$0")/find-tool"
for arg in "$@"; do
	case "$arg" in
	# The caller chose the schedd, or how files get there.
	-r|-re|-rem|-remo|-remot|-remote|-s|-sp|-spo|-spoo|-spool|\
	-n|-na|-nam|-name|-p|-po|-poo|-pool|-ad|-add|-addr*)
		exec "$REAL" "$@" ;;
	esac
done
"$REAL" -spool "$@"
status=$?
if [ "$status" -eq 0 ] && [ -t 2 ]; then
	echo "Output stays on the access point until you fetch it: condor_transfer_data <cluster>" >&2
fi
exit "$status"
HTCONDOR_AP_EOF

cat > "$AP/bin/condor_submit_dag" <<'HTCONDOR_AP_EOF'
#!/bin/sh
# DAGMan runs on the access point and reads the DAG and its submit files
# there. condor_submit_dag sends none of them, so a DAG submitted from
# here would fail after it was accepted.
TOOL=condor_submit_dag
. "$(dirname "$0")/find-tool"
for arg in "$@"; do
	case "$arg" in
	-h|-help|-v|-version|-no_submit|-No_submit) exec "$REAL" "$@" ;;
	esac
done
echo "condor_submit_dag: a DAG cannot be submitted from inside a job: its files would not reach the access point." >&2
echo "condor_submit_dag: submit it on the access point, or through its web console or API." >&2
exit 1
HTCONDOR_AP_EOF

chmod 700 "$AP/login" "$AP/bin/condor_submit" "$AP/bin/condor_submit_dag" && mv "$AP" "$DEST"
) </dev/null || true
`
