---
title: Running a workflow
audience: user
order: 13
---

# Running a workflow

A workflow is a graph of jobs: some wait for others, some retry, some
run a script before or after the work. HTCondor calls this a DAG, and
DAGMan is the manager job that runs it for you. You submit the graph
once and the access point runs it to completion.

This page takes one workflow from a directory of files to a finished
result: writing it, checking it, submitting it, watching it, collecting
the output, and restarting it after a node fails. It assumes
[Submitting and watching a job](jobs.md), because a workflow is built
out of ordinary jobs.

The DAG language is HTCondor's own and the
[HTCondor manual](https://htcondor.readthedocs.io/en/latest/automated-workflows/)
documents it. What belongs to this access point is a single endpoint,
`POST /api/v1/jobs/dag`, which takes the whole workflow in one request.

Every command below is a step of the same worked example.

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

Commands about a submitted workflow use `$CLUSTER`, the cluster id of
its DAGMan manager job. [Submit it](#submit-it) sets it; for a workflow
you already submitted, set it yourself, as in `CLUSTER=412`. `jq` does
the quoting — a DAG and a submit description are multi-line files, and
writing them into JSON by hand is where the mistakes come from.

## The workflow

Eight nodes: one preparation step, four alignments that can run at the
same time, two independent steps that both need all four, and a report
that needs both of those.

```
# assembly.dag
JOB prepare  prepare.sub
JOB align0   align.sub
JOB align1   align.sub
JOB align2   align.sub
JOB align3   align.sub
JOB qc       qc.sub
JOB assemble assemble.sub
JOB report   report.sub

VARS align0 shard="0"
VARS align1 shard="1"
VARS align2 shard="2"
VARS align3 shard="3"

PARENT prepare CHILD align0 align1 align2 align3
PARENT align0 align1 align2 align3 CHILD qc assemble
PARENT qc assemble CHILD report

RETRY align0 2
RETRY align1 2
RETRY align2 2
RETRY align3 2
```

The four `align` nodes share one submit description and differ only in
the variable [`VARS`](https://htcondor.readthedocs.io/en/latest/automated-workflows/dagman-advance-functionality.html#dagman-vars)
gives each of them:

```
# align.sub
executable            = align.sh
arguments             = --shard $(shard) --index index.bin
transfer_input_files  = index.bin, https://data.example.org/reads.$(shard).fq
transfer_output_files = aligned.$(shard).bam
output                = align.$(shard).out
error                 = align.$(shard).err
queue
```

Three kinds of input appear in that submit file, and each reaches the
node a different way:

- **`index.bin` is produced by an earlier node.** `prepare.sub` declares
  it in `transfer_output_files`, so it comes back to the workflow's
  directory and the `align` nodes pick it up from there by name. Declare
  what a node produces even when HTCondor would return it anyway: that
  declaration is what lets the check below see who makes the file.
- **The reads are fetched by the machine that runs the job**, from a URL
  in `transfer_input_files`. Nothing about them passes through the
  access point.
- **The executable and the submit descriptions come from you**, in the
  submit request.

The other submit files follow the same shape. `prepare.sub` takes the
reference by URL and declares `index.bin` as its output;
`report.sub` takes `qc.txt` and `assembly.fa` and writes
`report.html`.

> **Every name is a bare file name.** The workflow's directory on the
> access point is flat, so a node that writes `out/result.txt` is
> writing somewhere that does not exist, and two files whose basenames
> collide are one file.

## Check it before you submit it

`dry_run` parses the DAG, resolves every file reference and submits
nothing:

```bash
cd assembly/

# files: {"name": "contents", ...} for everything in the directory
files=$(for f in *.sub *.sh; do
          jq -n --arg name "$f" --rawfile body "$f" '{($name): $body}'
        done | jq -s add)

apcurl -H 'Content-Type: application/json' \
  -d "$(jq -n --rawfile dag assembly.dag --argjson files "$files" \
        '{dry_run: true, dag_name: "assembly.dag", dag: $dag, files: $files}')" \
  "$AP/api/v1/jobs/dag"
```

```json
{
  "dry_run": true,
  "dag_name": "assembly.dag",
  "fatal": false,
  "input_files": ["align.sh", "align.sub", "assemble.sh", "assemble.sub",
                  "assembly.dag", "prepare.sh", "prepare.sub", "qc.sh",
                  "qc.sub", "report.sh", "report.sub"],
  "notes": [],
  "submit_file": "executable = /usr/bin/condor_dagman\n..."
}
```

`input_files` is the whole sandbox: the DAG, and every file sent with
it. `fatal` is the verdict, and a dry run reports every error it finds
rather than stopping at the first, since the first one hides the rest.

`notes` is what the check noticed but will not refuse over, and the
useful one is about files. A node that reads a file no ancestor
declares in `transfer_output_files` is reported here — the usual cause
is a missing `PARENT` line, which otherwise shows up as a node failing
on a file that exists perfectly well somewhere else in the graph.
`deferred` lists names the DAG mentions that are expected to appear
later, such as a sub-DAG an earlier node writes.

A workflow that could not start at all is refused outright rather than
accepted and left to die: a cycle, a `PARENT` naming a node that was
never declared, a `SPLICE` or `INCLUDE` whose file was not sent. The
refusal carries `findings`, each with the line of your DAG it is about.

## Submit it

The same request without `dry_run`:

Run it from the workflow's directory. The first command is the one
from [Check it before you submit it](#check-it-before-you-submit-it),
which builds `$files`:

```bash
files=$(for f in *.sub *.sh; do
          jq -n --arg name "$f" --rawfile body "$f" '{($name): $body}'
        done | jq -s add)

RESPONSE=$(apcurl -H 'Content-Type: application/json' \
  -d "$(jq -n --rawfile dag assembly.dag --argjson files "$files" \
        '{dag_name: "assembly.dag", batch_name: "assembly-run7",
          dag: $dag, files: $files}')" \
  "$AP/api/v1/jobs/dag")
echo "$RESPONSE"
CLUSTER=$(jq -r .cluster_id <<<"$RESPONSE")
```

```json
{
  "cluster_id": 412,
  "job_id": "412.0",
  "dag_name": "assembly.dag",
  "input_files": ["align.sh", "align.sub", "..."],
  "node_constraint": "DAGManJobId == 412",
  "dagman_log": "assembly.dagman.out",
  "dot_file": "assembly.dot",
  "status_file": "assembly.status",
  "links": {
    "job":    "/api/v1/jobs/412.0",
    "watch":  "/api/v1/jobs/412.0/watch",
    "dag":    "/api/v1/jobs/412.0/dag",
    "nodes":  "/api/v1/jobs?constraint=DAGManJobId+%3D%3D+412",
    "output": "/api/v1/jobs/412.0/output"
  }
}
```

`$CLUSTER.0`, here `412.0`, is the DAGMan manager job. It is an
ordinary job and every tool that reads a job reads it. The node jobs
are separate jobs in their own clusters and are **not** found by the
manager's id, which is what `node_constraint` is for; `links` has the
same thing already assembled.

### Why it all goes in one request

Submitting an ordinary job is two steps, and a workflow is one. The
reason is that the manager job's `transfer_input_files` is computed from
the DAG when you submit — it is exactly the `input_files` the response
reported — and the schedd transfers that list and nothing else. A later
upload is not refused; the names that are not on the list are dropped.
So the file would simply be absent when a node asked for it, and the
first thing to go wrong would be a node failure some minutes away from
the cause.

Name everything in the DAG and send it in the one call. Anything that
cannot be there at submit time has to arrive the other way, as the reads
do: a URL in the node's own `transfer_input_files`, fetched by the
machine that runs it.

### Files that are not text

JSON carries text. Suppose `align` were a compiled binary rather than a
script, and the reference had to come from your machine rather than
from a URL — neither can be a JSON string. Send the workflow as
`multipart/form-data` instead, with the same field names:

```bash
apcurl -X POST \
  -F "dag=<assembly.dag" \
  -F "dag_name=assembly.dag" \
  -F "align.sub=@align.sub" \
  -F "executable=@align" \
  -F "reference.fasta=@/data/reference.fasta" \
  "$AP/api/v1/jobs/dag"
```

A part is staged under its **filename**, not its field name, and parts
small enough to be text are read and checked exactly as the `files` map
is. Everything else is streamed straight to the schedd without being
held in memory, which is why a 100 MiB input and a 20 KiB DAG fit in the
same request.

The field name `executable` is the one that means something: it forces
mode 0755. Files the parse can attribute — a node's `executable`, a
`SCRIPT PRE` target — are made runnable on their own whatever field they
arrived under. Use `executable` for the helper that one of those calls
by name, which would otherwise arrive unreadable and fail with `EACCES`
in the middle of the run.

This is also the only way a large shared input reaches a workflow at
all, and it is worth reaching for deliberately. The workflow's directory
is the one place a file can be uploaded **once** and then named by
basename from every node, instead of once per node.

Bulk data that exists somewhere else should still not go through this
call. Give the nodes HTTP, HTTPS or OSDF URLs and let the execute
machines fetch the bytes directly.

## Watch it

### How far along is it

DAGMan publishes its node counts onto the manager job's own ad, so the
first answer is an ordinary job query:

```bash
apcurl "$AP/api/v1/jobs/$CLUSTER.0" |
  jq '{JobStatus, DAG_NodesTotal, DAG_NodesDone, DAG_NodesQueued,
       DAG_NodesFailed, DAG_NodesFutile}'
```

`DAG_NodesFutile` counts nodes that can never run because an ancestor
failed. There is also `DAG_NodesReady`, `DAG_NodesUnready`,
`DAG_NodesPrerun` and `DAG_NodesPostrun` if you want the whole picture.

### Which node is where

The node jobs each carry `DAGManJobId` pointing at the manager, which is
the constraint the submit response handed you:

```bash
apcurl --get \
  --data-urlencode "constraint=DAGManJobId == $CLUSTER" \
  --data-urlencode 'projection=ClusterId,ProcId,DAGNodeName,JobStatus,HoldReason' \
  "$AP/api/v1/jobs"
```

That finds the nodes still in the queue. The same constraint against
`/api/v1/jobs/archive` finds the ones that have finished, with their
exit codes. `DAGNodeName` is what tells you *which* step broke without
reading the whole graph.

### The graph itself

```bash
apcurl "$AP/api/v1/jobs/$CLUSTER.0/dag"
```

returns the workflow's structure and a per-node state overlay in one
document: every node and edge, each node's state, and `groups`, which
are the nodes that run the same thing collapsed together with a count.

Both halves come out of what DAGMan writes into the workflow's
directory as it runs. [`DOT`](https://htcondor.readthedocs.io/en/latest/automated-workflows/dagman-advance-functionality.html#visualizing-dags-with-dot)
writes the structure once at startup, as a
[Graphviz DOT](https://graphviz.org/doc/info/lang.html) file, and
[`NODE_STATUS_FILE`](https://htcondor.readthedocs.io/en/latest/automated-workflows/dagman-information-files.html#node-status-file)
rewrites the per-node state every thirty seconds. This access point adds
both commands to your DAG for you.

Reading them costs a sandbox transfer, so the result is cached and
`?refresh=1` is what re-fetches it; `fetched_at` says how old the answer
is.

If a workflow must run where its directory cannot be written, turn the
instrumentation off with `"instrument": false` — DAGMan **aborts** a DAG
whose node status file it cannot write, so on a full or read-only spool
the instrumentation turns a degraded run into a dead one. With it off
there is no graph and no per-node state for that workflow, and this
endpoint says so.

### In the console

The three requests above are three separate answers. The console's
batch page is all of them at once — the counters, every job in the
workflow with its state, the hold reason behind any that are stuck, and
a drawing of the same `/dag` document. It is at `/batches/<cluster>`, and
the cluster is any one in the workflow, so a node job's id finds it too.

The drawing answers the question the other two cannot: **where** in the
workflow the problem is. A list of node jobs tells you four are idle. It
does not tell you they are all in the layer under a node that has not
finished, which is the fact that decides whether you wait or intervene.

![A workflow graph drawn as five boxes. "prepare", 1 done, points down
to "align", marked ×4, with 2 running and 2 done. Arrows from "align"
fan out to "qc", 1 idle, and "assemble", 1 unready, and arrows from
both of those converge on "report", 1 unready. Each box carries a bar
underneath it divided by node state.](../images/workflow-graph.svg)

Two things about the drawing are worth knowing before you read one.
Nodes that run the same thing are collapsed into a single box with a
count — the four `align` nodes are the box marked ×4 — which is what
keeps a thousand-way parameter sweep to one box rather than a thousand.
And a box takes the colour of the most urgent state inside it, so one
failure among a hundred finished nodes is a red box, not a grey one.

Selecting a box lists the nodes inside it with their states and job
ids, which is the step from "this part of the graph is wrong" to the
node job to go and read.

## Collect the results

**Node output comes back to the workflow's directory, not to the node
jobs' own sandboxes.** By the time a workflow finishes the node jobs
have left the queue and their sandboxes are gone; everything they
produced came back here.

So the results are the manager job's output:

```bash
apcurl "$AP/api/v1/jobs/$CLUSTER.0/output" | tar xf -
```

That is the whole directory — every node's output and stdout and
stderr, and DAGMan's own `assembly.dagman.out`, which is where to look
when the question is what DAGMan decided rather than what a node did.
One file at a time, without downloading the rest:

```bash
apcurl -O "$AP/api/v1/jobs/$CLUSTER.0/files/report.html"
```

There is no hurry. A workflow submitted this way stays in the queue,
holding its directory, for ten days after it finishes, so the manager
job is still there to ask.

## When a node fails

DAGMan runs everything it still can, then stops. The manager job
finishes with `DAG_NodesFailed` above zero, and the reason is in the
node's own job rather than in DAGMan's:

```bash
apcurl --get \
  --data-urlencode "constraint=DAGManJobId == $CLUSTER" \
  --data-urlencode 'projection=DAGNodeName,ExitCode,HoldReason' \
  "$AP/api/v1/jobs/archive"
```

It also writes a [rescue DAG](https://htcondor.readthedocs.io/en/latest/automated-workflows/dagman-completion.html#the-rescue-dag)
into the workflow's directory, named after the DAG file —
`assembly.dag.rescue001` — recording the nodes that already succeeded. DAGMan finds that file by name, so resuming is a new
submission with the same `dag_name` and the rescue file sent along with
everything else:

Fix the cause first, in the workflow's directory: a rescue DAG
resubmitted unchanged fails in the same place. Then, from that
directory:

```bash
apcurl -O "$AP/api/v1/jobs/$CLUSTER.0/files/assembly.dag.rescue001"

files=$(for f in *.sub *.sh; do
          jq -n --arg name "$f" --rawfile body "$f" '{($name): $body}'
        done | jq -s add)

RESPONSE=$(apcurl -H 'Content-Type: application/json' \
  -d "$(jq -n --rawfile dag assembly.dag \
              --rawfile rescue assembly.dag.rescue001 \
              --argjson files "$files" \
        '{dag_name: "assembly.dag", dag: $dag,
          files: ($files + {"assembly.dag.rescue001": $rescue})}')" \
  "$AP/api/v1/jobs/dag")
echo "$RESPONSE"
CLUSTER=$(jq -r .cluster_id <<<"$RESPONSE")
```

`files=` is rebuilt so the fix is what gets sent. The new workflow is a
new manager job with a new cluster id, which the last line puts in
`$CLUSTER`, and it skips the nodes the rescue file marks as done.

## Limits

| limit | what it covers |
| --- | --- |
| 1 MiB | the DAG plus the text files sent with it, taken together |
| 4 MiB | a whole JSON request body |
| 100 MiB | a whole multipart request body |

The 1 MiB ceiling is on what the access point has to hold and parse. It
does **not** count an uploaded file that is binary or over 1 MiB: those
are streamed through and never read here.

## Where to go next

- [Submitting and watching a job](jobs.md) — the node jobs, individually
- [Working with an AI assistant](assistant.md) — the same work by asking
- [Files and jobs over SFTP](files.md) — moving the inputs and outputs
- [API surface](../developer/api.md) — the rest of the endpoints
