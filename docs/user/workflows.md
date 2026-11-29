---
title: Running a workflow
audience: user
order: 13
---

# Running a workflow

A workflow is a graph of jobs: some wait for others, some retry, some
run a script before or after the work. HTCondor calls this a DAG, and
DAGMan is the manager job that runs it for you. You submit the whole
graph once and the access point runs it to completion.

This page is about what is different here from running `condor_submit_dag`
yourself on a submit machine. The DAG language itself is HTCondor's and
is documented in the HTCondor manual; what follows is the part this
access point decides.

## One request, not two

Submitting an ordinary job is two steps: `POST /api/v1/jobs` returns a
job held for input, and you fill its sandbox afterwards. **A workflow is
not submitted that way.** Everything the workflow will ever need — the
DAG, every node submit description, every script, every input file —
goes in a single request to `POST /api/v1/jobs/dag`.

That is not a convenience. A workflow's sandbox is spooled exactly once,
and the transfer finishing is what releases the job; the schedd refuses a
second spool for the same job. So a sandbox that is not complete at
submit time is a sandbox that never will be.

The failure is quiet, which is why it is worth knowing before you hit
it. The manager job's `transfer_input_files` is computed from the DAG at
submit time, and a file that is not in that list is **skipped** at spool
time rather than rejected. Upload it in a second request and the request
succeeds, the file is dropped, and the first node that needs it fails
far from the cause.

So: name everything in the DAG, and send it all in the one call.

## Two ways to send it

**`application/json`** is the whole workflow as text, in the same shape
`POST /api/v1/jobs` uses, which is what a shell script with a heredoc and
a `curl` wants:

```json
{
  "dag": "JOB A a.sub\nJOB B b.sub\nPARENT A CHILD B\n",
  "files": {"a.sub": "executable = ...\n", "b.sub": "executable = ...\n"}
}
```

**`multipart/form-data`** is for a workflow that needs real data with it.
It is the only shape in which a large shared input can reach a workflow
at all — and that is a property worth reaching for deliberately, not a
fallback. A workflow's spool directory is the one place a reference
database, a genome or an instrument calibration can be uploaded **once**
and then named by basename from every node job, instead of once per job.

Send a part named `executable` for any file that must be runnable and
that the DAG does not already name as a script or a node's executable.
Files the parse can attribute — a `SCRIPT PRE` target, a node's
`executable` — are staged runnable on their own; this is for the helper
one of those calls by name, which would otherwise arrive unreadable and
fail with `EACCES` in the middle of the run.

### Sizes

| limit | what it covers |
| --- | --- |
| 1 MiB | the DAG plus the text files sent with it, taken together |
| 4 MiB | a whole JSON request body |
| 100 MiB | a whole multipart request body |

The 1 MiB ceiling is on what the access point has to hold and parse. It
does **not** count an uploaded file that is binary or over 1 MiB: those
are streamed straight through to the schedd and never read here, so a
100 MiB input and a 20 KiB DAG fit comfortably in the same request.

Bulk data should not go through this call at all. Give the node jobs
HTTP, HTTPS or OSDF URLs in their own `transfer_input_files` and let the
execute machines fetch the bytes directly. Uploading is for what must
come from here.

### File names are flat

The spool directory has no subdirectories, so every name you send must
be a bare file name. A node that writes `out/result.txt` is writing
somewhere that does not exist.

## Before it runs

The DAG is parsed before anything is submitted, and a workflow that
cannot start is refused rather than accepted and left to die: a cycle, a
`PARENT` naming a node that was never declared, a `SPLICE` or `INCLUDE`
whose file was not sent. Anything more doubtful comes back as a note
alongside a successful submission rather than stopping it.

Send `"dry_run": true` to run that check and submit nothing. It reports
what would be submitted, which is the cheap way to find a typo in a graph
you have just written.

## Watching it

The response carries the manager job's id. That job is an ordinary job
and every tool that reads a job reads it, so the first answer to "how is
my workflow doing" is to look at it: DAGMan publishes its node counts
onto the manager's own ad as it goes.

The node jobs are separate jobs, and they are not found by the manager's
id. Each carries `DAGManJobId` pointing at the manager, so:

```
DAGManJobId == <cluster>
```

finds the ones still in the queue, and the same constraint against the
history finds the ones that have finished. A node that failed carries
`DAGNodeName` along with its exit code or hold reason, which is how you
tell *which* step broke without reading the whole graph.

By default the access point adds two things to your workflow so that
this works: a DOT description of the graph and a node status file. If
your workflow must run even where its spool cannot be written, turn that
off with `"instrument": false` — DAGMan **aborts** a DAG whose node
status file it cannot write, so on a full or read-only spool the
instrumentation turns a degraded run into a dead one. With it off there
is no graph and no per-node state for that workflow.

Those two files are what the batch page's **Workflow graph** panel
draws:

![A workflow graph drawn as five boxes. "prepare", 1 done, points down
to "align", marked ×4, with 2 running and 2 done. Arrows from "align"
fan out to "qc", 1 idle, and "assemble", 1 unready, and arrows from
both of those converge on "report", 1 unready. Each box carries a bar
underneath it divided by node state.](../images/workflow-graph.svg)

Nodes that run the same thing collapse into one box with a count, so a
thousand-way parameter sweep is one box rather than a thousand. A box
takes the colour of the most urgent state inside it: one failure among
a hundred finished nodes is a red box, not a grey one.

## Getting the results

**Node output comes back to the workflow's spool, not to the node jobs'
own sandboxes.** This is the one place people do not think to look: by
the time a workflow finishes, the node jobs' sandboxes are long gone and
everything they produced came back here.

Retrieve the manager job's output and you get the whole spool directory,
including DAGMan's own `.dagman.out` log — which is where to look when
the question is what DAGMan decided rather than what a node did.

Nodes hand work to each other the same way. A node's output lands in the
workflow's directory, and a downstream node picks it up by name in its
`transfer_input_files`. Declare it in the producing node's
`transfer_output_files` as well: that is what lets the pre-submit check
see who produces the file, and tell you at submit time rather than at run
time if nobody does.
