---
title: Submitting and watching a job
audience: user
order: 12
---

# Submitting and watching a job

The access point's REST API, from the point of view of someone running
jobs on it. The web console and the chat assistant do these same things
through the same endpoints, so what is written here is also what they
are doing on your behalf.

## Before you start

Paste this into a bash or zsh shell. It is the same on every page,
so pasting it again does no harm, and [Getting a token](tokens.md)
explains each line.

```bash
export AP=https://ap.example.edu
TOKEN_DIR=$(condor_config_val SEC_TOKEN_DIRECTORY 2>/dev/null) ||
  TOKEN_DIR=~/.condor/tokens.d
TOKEN_FILE=$TOKEN_DIR/$(printf %s "${AP#*://}" | tr : _)
apcurl() {
  curl -sS -H @<(printf 'Authorization: Bearer %s\n' "$(cat "$TOKEN_FILE")") "$@"
}
htcondor-api token fetch "$AP"
```

Commands about one job use `$CLUSTER`, its cluster id. The first
submit below sets it; for a job you already have, set it yourself, as
in `CLUSTER=412`. `jq` reads the responses.

## Submitting takes two steps

You send a submit file, and then you send the files it names.

```bash
RESPONSE=$(apcurl -H 'Content-Type: application/json' \
  -d '{"submit_file": "executable = analyze.py\ntransfer_input_files = data.csv\noutput = out.txt\nerror = err.txt\nqueue"}' \
  "$AP/api/v1/jobs")
echo "$RESPONSE"
CLUSTER=$(jq -r .cluster_id <<<"$RESPONSE")
```

```json
{"cluster_id": 412, "job_ids": ["412.0"]}
```

The job now exists and is **held**, waiting for its files. Send them as
a tar:

```bash
tar cf - analyze.py data.csv | apcurl -X PUT \
  --data-binary @- "$AP/api/v1/jobs/$CLUSTER/input"
```

It starts on its own once the upload completes. Giving a bare cluster id
rather than `$CLUSTER.0` uploads to every job in that cluster still waiting,
which is what you want when one `queue 500` submitted five hundred of
them.

The two steps exist because the access point is not your machine. The
job's files have to get there somehow, and the queue is where the job
waits while they do.

### What belongs in the tar

Not what you might assume. The set of names the job is waiting for is:

- `transfer_input_files`, **minus any URLs** in it. A URL is fetched by
  the machine that runs the job, not uploaded from here, so putting it
  in the tar does nothing.
- **the executable**, under its bare filename — `analyze.py` even if
  the submit file said `/home/you/project/analyze.py`. Unless you set
  `transfer_executable = false`, or the executable is a system path
  like `/bin/sleep`, which every execute machine already has.
- **the stdin file**, if your submit file has an `input = ...` line.

Everything goes in flat, under its bare name. The sandbox is one
directory, so `data/sample.csv` arrives as `sample.csv`.

> **The schedd accepts those names and silently drops anything else.**
> A file you put in the tar but did not name in the submit file is not
> rejected — it is discarded, the upload reports success, and the job
> runs without it. When a job fails on a missing input it had, this is
> usually why.

If you want to see the exact list rather than work it out, ask: the
upload-URL tool in the chat assistant prints it, and a job's ClassAd
carries `TransferInput`.

### When there is nothing to send

A job with no input files, no stdin file, and a system executable has an
empty sandbox. It is **released at submit** and runs without you
uploading anything — the hold never happens.

```bash
# Runs immediately. There is no second step.
apcurl -H 'Content-Type: application/json' \
  -d '{"submit_file": "executable = /bin/sleep\narguments = 60\nqueue"}' \
  "$AP/api/v1/jobs"
```

This is worth knowing in both directions. A job you expected to upload
to may already be running, and a job you expected to run may be sitting
held because its executable is yours rather than the system's.

### An HTCondor token for the job

A job that starts HTCondor somewhere else -- a pilot on an HPC system
that joins this pool -- needs a token proving it is you. The form-data
upload can add one, if the access point allows it:

```bash
apcurl \
  -F executable=@pilot.sh \
  -F 'htcondor_idtoken={"name": "idtoken", "scopes": ["READ", "ADVERTISE_STARTD", "ADVERTISE_MASTER"], "lifetime": 432000}' \
  "$AP/api/v1/jobs/$CLUSTER/input/multipart"
```

The server mints an IDTOKEN for you, valid for `lifetime` seconds and
limited to `scopes`, and puts it in the sandbox as `idtoken`, readable
by you alone. It never comes back in the response. `idtoken` has to be
in the submit file's `transfer_input_files`, like any other input. The
levels you may ask for, the longest lifetime and which groups may ask
at all are the access point's to set; a token or API key with narrower scopes than your own
cannot ask for more than it holds. See
[An IDTOKEN in a job's sandbox](../operator/auth.md#an-idtoken-in-a-jobs-sandbox).

### A job that uses the access point

Where your site has turned it on, this line in the submit file:

```
use_oauth_services = htcondor_ap
```

gives the job a token for this access point, as you, that can submit and
manage your jobs. It is in `$_CONDOR_CREDS/htcondor_ap.use`, and is
replaced there before it expires for as long as the job runs. Point
HTCondor's tools at it with:

```bash
export _CONDOR_SEC_TOKEN_DIRECTORY=$_CONDOR_CREDS
condor_q -name ap.example.edu -pool cm.example.edu
```

Submit the job through this server: `condor_submit` on the access point
refuses the line unless you already have such a token stored. Use it in
jobs you submit directly, not in the nodes of a workflow.

### Many jobs from a table

Send the rows as rows rather than writing them into the submit file:

```bash
apcurl -H 'Content-Type: application/json' -d '{
  "submit_file": "executable = analyze.py\narguments = $(sample) $(threshold)\nqueue",
  "queue_vars": ["sample", "threshold"],
  "queue_rows": [["a.csv", "0.5"], ["b.csv", "0.9"]]
}' "$AP/api/v1/jobs"
```

HTCondor splits a queue item row on whitespace **and** commas, with no
quoting, so a value containing either cannot be written into submit
text at all. Sent this way it is encoded correctly. The submit file
must not already carry its own `queue` line when you do this.

## Watching it

```bash
apcurl "$AP/api/v1/jobs/$CLUSTER.0"
```

The reply is the job's ClassAd. `JobStatus` is the number you want:

| | |
| --- | --- |
| 1 | Idle — queued, waiting for a machine |
| 2 | Running |
| 3 | Removed |
| 4 | Completed |
| 5 | Held — something needs your attention, or it is waiting for its input |
| 6 | Transferring output |
| 7 | Suspended |

Attributes that are expressions rather than values arrive as
`/Expr(...)/` strings — `request_memory` is often one, since the
submit file may write it as a rule rather than a number. Retrieving a
single job adds an `evaluated` member carrying what `RequestCpus`,
`RequestMemory`, `RequestDisk` and `RequestGPUs` each come to for that
job, so you can read the number without a ClassAd evaluator of your
own. A request that does not evaluate to a number is left out rather
than guessed at, and the raw attribute is still there either way.

You get `evaluated` when you ask for one job, not when you list with a
projection: an expression evaluated against an ad missing the attribute
it refers to would quietly answer the wrong number.

To watch many jobs, list with a constraint instead of polling each one:

```bash
apcurl --get --data-urlencode "constraint=ClusterId == $CLUSTER" \
  --data-urlencode 'projection=ClusterId,ProcId,JobStatus' \
  "$AP/api/v1/jobs"
```

Some access points also stream changes as Server-Sent Events at
`/api/v1/jobs/watch`, which saves polling entirely. It needs the access
point to be following its own queue, so not every deployment has it: if
yours does not, the endpoint says so with a 503 rather than hanging.

## Getting the output

**While it runs**, read the streams where they are being written, on
the machine running the job:

```bash
apcurl "$AP/api/v1/jobs/$CLUSTER.0/peek?stream=stdout"
```

```json
{"stdout": {"text": "...the last 64 KB...", "offset": 1048576}}
```

That is `condor_tail`: the access point asks the running job's starter
for the bytes. Pass the `offset` you were given back as `stdout_offset`
on the next call to carry on from where you stopped rather than
re-reading the end. `stream` takes `stdout`, `stderr` or `both`, and
`max_bytes` raises the 64 KB default.

**After it finishes**, read the files themselves:

```bash
apcurl "$AP/api/v1/jobs/$CLUSTER.0/stdout"
apcurl "$AP/api/v1/jobs/$CLUSTER.0/stderr"
```

These two come out of the returned output sandbox, so they are the
whole file and they are not there until the job has transferred its
output back. Asking for them mid-run is the common mistake: `peek` is
the one that works then.

The whole output sandbox:

```bash
apcurl "$AP/api/v1/jobs/$CLUSTER.0/output" | tar xf -
```

Or one file out of it, without downloading the rest:

```bash
apcurl -O "$AP/api/v1/jobs/$CLUSTER.0/files/results.json"
```

## When it goes wrong

A held job carries `HoldReason` and `HoldReasonCode` in its ad, and the
reason is usually specific enough to act on:

```bash
apcurl --get \
  --data-urlencode 'constraint=JobStatus == 5' \
  --data-urlencode 'projection=ClusterId,ProcId,HoldReason' \
  "$AP/api/v1/jobs"
```

Fix whatever it names, then release it:

```bash
apcurl -X POST "$AP/api/v1/jobs/$CLUSTER.0/release"
```

Releasing a job whose cause you have not fixed just holds it again.

A job held **for its input** is a different thing and is not a failure:
`HoldReasonCode` is 16, and it is the normal state between the two
submit steps. Completing the upload is what clears it. If you see that
code on a job you thought was running, the sandbox never arrived.

### A job that never starts

A job that is idle is not failing, so it carries no hold reason to
read. It is waiting for a slot that matches what it asked for, and the
question is which part of the request nothing can satisfy:

```bash
apcurl "$AP/api/v1/jobs/$CLUSTER.0/match-analysis"
```

This takes the job's `Requirements`, splits it into parts that can be
evaluated separately, and runs each part against every slot the
collector knows about. The answer counts, per part, how many slots it
matched — so a part matching **zero** slots is the one to look at, and
`narrowing_predicate_index` points straight at it. `full_matches` is
how many slots satisfy the whole expression; when that is zero and one
predicate's count is also zero, you have your answer without reading
the rest.

It is a real query against the pool rather than a lookup, so ask for it
when you want it rather than on a timer. The result is cached for about
thirty seconds; the first call on a large pool is the slow one.

It also answers the counterfactual. Add `?source=archive` and the
analysis runs against a job that has already finished or been removed,
using the pool as it is now — which is how you ask whether a job that
sat idle yesterday would match today.

### What is going wrong in general

When the question is not about one job:

```bash
apcurl "$AP/api/v1/issues"
```

groups what is currently wrong into problems rather than listing ads.
It clusters hold reasons and run failures by their message, which is
the grouping neither attribute gives you on its own: `HoldReasonCode`
is too coarse — a dozen codes cover everything that can go wrong — and
`HoldReason` is too fine, because one root cause appears as thousands
of distinct strings once the execute node, the sandbox path and the
output file name are substituted into it. Seeing that four hundred jobs
failed for one reason, rather than four hundred separate strings, is
usually the whole diagnosis.

## Changing your mind

```bash
# Stop it, queued or running
apcurl -X DELETE "$AP/api/v1/jobs/$CLUSTER.0"

# Hold it without losing it
apcurl -X POST "$AP/api/v1/jobs/$CLUSTER.0/hold"
```

To change an attribute of a queued job:

```bash
apcurl -X PATCH -H 'Content-Type: application/json' \
  -d '{"attributes": {"RequestMemory": 4096}}' \
  "$AP/api/v1/jobs/$CLUSTER.0"
```

Numbers and booleans mean what they look like. **A bare string does
not** — it is passed through as a ClassAd expression, so
`{"Arguments": "hello"}` sets `Arguments` to the *expression* `hello`
rather than to the text. The expression is read as `condor_qedit`
reads one: inside a quoted string, a backslash is an ordinary
character. To set a string, say so:

```json
{"attributes": {"Arguments": {"type": "string", "value": "a, b"}}}
```

The job then holds the text exactly as given, backslashes and quotes
included.

Attributes HTCondor protects, and those it will not let anyone change
after submission, are refused.

## These are your jobs only

Every endpoint here is scoped to you. Another person's job answers
**404**, not 403 — the API will not tell you whether a job you cannot
see exists. If you administer the access point there is a separate,
audited way to act across users; it is not on by default and it is not
what these endpoints do.

## Where to go next

- [Running a workflow](workflows.md) — a graph of jobs that depend on each other
- [Working with an AI assistant](assistant.md) — doing all of the above by asking
- [Shell access over SSH](ssh.md) — getting a terminal inside a running job
- [Files and jobs over SFTP](files.md) — the same work without an HTTP client
- [API surface](../developer/api.md) — the rest of the endpoints
