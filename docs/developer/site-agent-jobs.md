---
title: Remote jobs through a site agent
audience: developer
order: 25
---

# Remote jobs through a site agent

The endpoints the GAHP calls to run a job on a cluster that a
[site agent](../operator/site-agent.md) serves, walked through with
`curl`. Part of the [API surface](api.md). The server keeps each job's
state and relays its files; it stores none of the files.

Every request here is made as the job's owner: the GAHP presents an
IDTOKEN from the schedd, a script an OAuth2 token. A job of another user
answers 404. Ids are `site/<cluster>/<key>`; a key is 8 to 64 letters,
digits, `-` or `_`, and the same key and description always name the
same job.

```
TOKEN=...                     # your bearer token
API=https://ap.example.edu/api/v1
```

## 1. Create the job

The description is the job, normalized: the wrapper script the batch
job runs, the inputs with their sizes and SHA-256 digests, which outputs
to bring back, and what to ask Slurm for. The wrapper runs the job,
writes its exit code to `.htcondor_exit_status`, and exits 0. It starts
in the job's directory (the agent submits with `--chdir`); `$0` is
Slurm's copy of the script in its spool directory, not the job's.

```
curl -s -X PUT "$API/clusters/anvil/jobs/hello-world-1?wait=60s" \
  -H @<(printf 'Authorization: Bearer %s\n' "$TOKEN") -H 'Content-Type: application/json' -d '{
  "wrapper": "#!/bin/sh\n./hello.sh </dev/null >_condor_stdout 2>_condor_stderr\necho $? > .htcondor_exit_status\nexit 0\n",
  "inputs": [
    {"name": "hello.sh", "size": 98, "sha256": "4c1d…", "mode": 493},
    {"name": "data/input.txt", "size": 11, "sha256": "9b2e…"},
    {"name": "ref.fa", "url": "https://example.org/ref.fa"}
  ],
  "outputs": {"stdout": "_condor_stdout", "stderr": "_condor_stderr", "files": ["output.txt"]},
  "batch": {"queue": "normal", "project": "abc123", "cpus_per_node": 1, "memory_mb": 1000, "walltime_minutes": 10}
}'
```

`?wait=` (up to 60 seconds) waits for the agent's submit, which fetches
the inputs first, so send them meanwhile (step 2). The answer is `201`
for a new job, `200` for one that existed with this description, `409`
for a key already used with another:

```json
{"id": "site/anvil/hello-world-1", "cluster": "anvil", "key": "hello-world-1",
 "state": "queued", "created_at": "2026-12-03T21:51:59Z", "updated_at": "2026-12-03T21:51:59Z",
 "ad": {"JobStatus": 1, "BatchJobId": "1001"}}
```

A submit the agent or Slurm refuses is `"state": "refused"`, with
`JobStatus` 5 and the reason in `HoldReason`. A `url` input the agent
cannot fetch is refused this way, with `HoldReasonCode` 13.

## 2. Send the inputs the agent asks for

While it submits, the agent asks the server for each input it does not
have in its cache, and the server tells you through one long-poll. It
fetches `url` inputs itself.

```
curl -s -X POST "$API/clusters/transfers/wanted" \
  -H @<(printf 'Authorization: Bearer %s\n' "$TOKEN") -H 'Content-Type: application/json' -d '{"wait_seconds": 60}'
```

```json
{"transfers": [{"transfer": "6f0c…", "cluster": "anvil", "key": "hello-world-1", "n": 0,
  "name": "hello.sh", "size": 98, "sha256": "4c1d…", "expires": "2026-12-03T21:53:59Z"}]}
```

Send each one that is in the job's own manifest, naming the transfer:

```
curl -s -X PUT "$API/clusters/anvil/jobs/hello-world-1/inputs/0?transfer=6f0c…" \
  -H @<(printf 'Authorization: Bearer %s\n' "$TOKEN") -H 'Content-Type: application/octet-stream' \
  --data-binary @hello.sh
```

`204` means the agent has the whole file. The body goes straight to the
agent; the server checks its size and digest on the way and stores none
of it. A transfer that breaks, or is not sent within 120 seconds, is
asked for again in a later poll.

## 3. Watch it

```
curl -s "$API/clusters/anvil/jobs/hello-world-1" -H @<(printf 'Authorization: Bearer %s\n' "$TOKEN")
```

or up to 1,000 jobs at once:

```
curl -s -X POST "$API/clusters/jobs/status" -H @<(printf 'Authorization: Bearer %s\n' "$TOKEN") \
  -H 'Content-Type: application/json' -d '{"ids": ["site/anvil/hello-world-1"]}'
```

`ad` carries the attributes the GAHP reports to the gridmanager, by
their HTCondor names. `JobStatus` is 1 while queued, 2 while running,
5 when held (by Slurm, or because Slurm ended the job for its walltime,
`HoldReasonCode` 47, or its memory, 34/102), 3 when cancelled at the
site. When the batch job has ended, the state is `finished` and the job
lists its outputs; `JobStatus` stays 2 until they are fetched:

```json
{"id": "site/anvil/hello-world-1", "state": "finished",
 "ad": {"JobStatus": 2, "BatchJobId": "1001", "ExitCode": 3, "ExitBySignal": false,
        "RemoteWallClockTime": 1, "RemoteUserCpu": 1.25, "RemoteSysCpu": 0.5,
        "CpusProvisioned": 1, "MemoryProvisioned": 1000, "ResidentSetSize": 51200, "ImageSize": 51200,
        "WorkerNode": "c001"},
 "outputs": [
   {"n": 0, "name": "_condor_stdout", "size": 40, "sha256": "…"},
   {"n": 1, "name": "_condor_stderr", "size": 10, "sha256": "…"},
   {"n": 2, "name": "output.txt", "size": 11, "sha256": "…"}]}
```

## 4. Fetch the outputs

```
curl -s "$API/clusters/anvil/jobs/hello-world-1/outputs/2" -H @<(printf 'Authorization: Bearer %s\n' "$TOKEN") -o output.txt
```

The server asks the agent for the file and streams it through, with its
size in `Content-Length` and its digest in `X-Content-Sha256`. A body
that ends short is a failed transfer: ask again. `504` means the agent
did not start sending within 120 seconds. Once every output has been
read through, the job is `completed` and `JobStatus` is 4.

## 5. Clean up, or cancel

```
curl -s -X DELETE "$API/clusters/anvil/jobs/hello-world-1?wait=60s" -H @<(printf 'Authorization: Bearer %s\n' "$TOKEN")
```

For a job that has ended this removes its directory on the cluster
(`cleaning`, then `cleaned`). For an active one it cancels the batch job
first. `POST …/hold` and `POST …/release` hold and release it in Slurm;
a running job is stopped and requeued held (`scontrol requeuehold`), and
runs again from the start when released. Releasing a job Slurm ended, or
a refused one, submits it again.

A job whose agent has been silent for `HTTP_API_SITE_AGENT_HOLD_AFTER`
(24 hours) is `held` with `HoldReasonCode` 40 and a reason saying when
the agent was last seen. `POST …/release`, or the agent's return, puts
it back as it was.

## Limits

Each user may have 10,000 active jobs
(`HTTP_API_SITE_AGENT_MAX_ACTIVE_JOBS`) and create 20 a second, in
bursts of 200. A description is at most 256 KiB, an input at most
`HTTP_API_SITE_AGENT_MAX_INPUT_BYTES` (1 GiB), and a user's transfers
under way at most 16 (512 in all). Two `wanted` polls may wait at once
per user. Over a limit is 429 with `Retry-After`.
