---
title: Running jobs on your own cluster
audience: user
order: 38
---

# Running jobs on your own cluster

Submitting HTCondor jobs from this access point to the Slurm of a cluster
where you have a login, or to the HTCondor pool of another access point,
through a site agent. Part of the [User guide](index.md).

You start a site agent on the cluster's login node once, and give the
cluster a name. From then on, a job submitted here with
`grid_resource = batch site` and that name runs in the cluster's Slurm as
you. Its files go through this access point's API server; nothing
connects in to the cluster.

## Start an agent

On the cluster's login node:

```
curl -fsSL https://ap.example.edu/agent/install.sh | sh
```

The agent prints a code and a link. Open the link while signed in to
this access point: it opens the agent's approval page, where you
approve it and name the cluster (for example `anvil`), then returns to
the **Annexes** page. That page shows the install line with this access
point's address, under **Clusters**. The approval shows the login host,
account and platform the agent reported, so you can tell it is yours.
[Site agents](../operator/site-agent.md) has the details.

On a machine with no batch system that is yours to use, the agent can
run jobs on the machine itself. `enroll` asks, before it shows the code,
when it finds none of `sbatch`, `condor_submit`, `qsub` or `bsub`;
answer `y`. To choose without being asked:

```
curl -fsSL https://ap.example.edu/agent/install.sh | sh -s -- --batch-system local
```

Each job then runs on that machine as you, in the order submitted, when
the machine has the cores, memory and GPUs it asks for. If the cluster
does have a batch system that the agent did not find, answer no, make
its commands available (`module load slurm`, or `--slurm-bin-dir`), and
enroll again.

The same agent serves several access points. Run another access point's
install line on the login node, and the agent already running there
serves that one too. On the login node:

```
htcondor-site-agent servers                  # each access point, cluster and session
htcondor-site-agent remove --server URL      # stop serving one
```

In a Kubernetes namespace you can use, the agent runs there instead, and
each job runs as a pod. Print the manifests, apply them, and enroll the
agent from inside its pod:

```
htcondor-site-agent kubernetes manifest --server https://ap.example.edu --default-image python:3.13 > agent.yaml
kubectl apply -f agent.yaml
kubectl exec -it deploy/htcondor-site-agent -- /htcondor-site-agent enroll --server https://ap.example.edu
```

Job pods must be able to reach this access point over HTTPS: each pod
fetches its own inputs and sends its own outputs.

## Submit a job

```
universe              = grid
grid_resource         = batch site
+remote_SiteServer    = "https://ap.example.edu"
+remote_SiteCluster   = "anvil"
+remote_RequestCpus   = 4
executable            = analyze.sh
arguments             = "--input data.csv"
transfer_input_files  = data.csv, https://example.org/ref.fa
output                = out.txt
error                 = err.txt
log                   = job.log
request_memory        = 4000
batch_queue           = shared
batch_project         = abc123
batch_runtime         = 3600
queue
```

| Submit command | On the cluster |
|---|---|
| `+remote_SiteServer` | The API server the cluster's agent is enrolled with: the address in its install line. Without it, the access point's first site server. |
| `+remote_SiteCluster` | Which of your clusters. Required. |
| `+remote_RequestCpus` | Cores for the job, on one node (`--cpus-per-task`). `request_cpus` does not reach the cluster: HTCondor does not pass it to a batch GAHP. |
| `request_memory` | MB of memory (`--mem`). |
| `request_gpus` | GPUs (`--gpus`). |
| `+remote_GPUModel` | GPU model, as the cluster names it (`a100`): `--gpus=a100:N`. Alone, one GPU of it. |
| `+remote_WholeNodes` | `true`: whole nodes, shared with no other job (`--exclusive`). |
| `batch_queue` | Slurm partition (`--partition`). |
| `batch_project` | Slurm account (`--account`). |
| `batch_runtime` | Seconds of walltime, as whole minutes rounded up (`--time`). |
| `batch_extra_submit_args` | More `sbatch` options, such as `--qos debug`. Each must start with `-`. Not allowed: `-M`/`--clusters`, `-a`/`--array`, `-W`/`--wait`, `-D`/`--chdir`, `-o`/`--output`, `-e`/`--error`, `-J`/`--job-name`, `-Q`/`--quiet`, `--wrap`, `--test-only`. |
| `+remote_NodeNumber`, `+remote_HostNumber`, `+remote_SMPGranularity` | Cores in all, nodes, and cores per node, for a job on more than one node. |

Without `batch_queue`, `batch_project` or `batch_runtime`, Slurm's
defaults for your account apply, including `SBATCH_*` variables set
where the agent was started.

A `PATH` in the job's `environment` comes before the node's `PATH`.

### On an HTCondor access point

When the login node is an HTCondor access point (the agent found
`condor_submit`; `--batch-system htcondor` picks it over Slurm), each job
becomes one vanilla job in that access point's own schedd:

| Submit command | In the pool's job |
|---|---|
| `+remote_RequestCpus`, `request_memory`, `request_gpus` | `request_cpus`, `request_memory`, `request_gpus`. |
| `+remote_GPUModel` | `require_gpus = regexp("<model>", DeviceName, "i")`. |
| `batch_queue` | A CPU architecture (`x86_64`, `aarch64`): `requirements = TARGET.Arch == "<queue>"`. `default`, or none, is the login node's. |
| `batch_runtime` | `allowed_execute_duration`: past it, the pool holds the job with code 47. |
| `batch_extra_submit_args` | Extra submit lines, `name = value` (below). A `requirements` line is added to the agent's own with `&&`. |
| `batch_project`, `+remote_WholeNodes`, more than one node | Refused. |

A submit file has one line per command, so the extra lines go in
`batch_extra_submit_args` with the two characters `\n` between them, as
the blahp's HTCondor backend reads it:

```
batch_extra_submit_args = +ProjectName = "x"\naccounting_group = group_x
```

Every `\n` splits, including one inside a quoted value. A value that
starts with `-` is read as `sbatch` options instead, and refused.

Not allowed in the extra lines: what the agent sets (`universe`,
`executable`, `arguments`, `arguments2`, `initialdir`, `job_iwd`,
`input`, `output`, `error`, `stdin`, `stdout`, `stderr`, `batch_name`,
`request_cpus`, `request_memory`, `request_gpus`, `require_gpus`,
`allowed_execute_duration`), what would lose the job (`log`, `queue`,
`hold`, `leave_in_queue`, `on_exit_remove`, `notification`, `cron_*`,
`deferral_*`), file transfer settings (`output_destination` and
`output_directory` too), the attributes behind all of these whether
written `+Attr`, `MY.Attr` or bare (`TransferOut`, `LeaveJobInQueue`),
`+SiteAgent*` attributes, `$` macros, `include` and other directives.
A name may appear once, `+X`, `MY.X` and `X` being one name.

The job runs in its directory on the login node's filesystem where the
execute node shares it (the same `FileSystemDomain`). Elsewhere HTCondor
copies the inputs and wrapper to the execute node and the new files
back (`should_transfer_files = IF_NEEDED`). It runs with the pool's
environment, not the login node's; `getenv = PATH, HOME` in the extra
lines brings those along. A job held by the pool is held here with the
pool's reason and code.

### On a Kubernetes namespace

When the agent runs jobs as Kubernetes pods, each job is one pod in the
agent's namespace:

| Submit command | In the pod |
|---|---|
| `+remote_k8s_image` | The image the job runs in (`python:3.13`); else `container_image` passed as `+remote_ContainerImage`, else the agent's default. It needs `sh`. |
| `+remote_RequestCpus` | A CPU request. |
| `request_memory` | A memory request and limit: past it, the job is held with code 34. |
| `request_gpus` | GPUs (`nvidia.com/gpu`). |
| `+remote_RequestDisk` | KiB of scratch space for the job's directory, as ephemeral storage. |
| `batch_runtime` | Walltime: past it, the pod is ended and the job held with code 47. |
| `batch_queue`, `batch_project`, `batch_extra_submit_args`, more than one node | Not used, or refused. |

The job runs in its own directory, `/htcondor/job`, as the image's
user. Leave its outputs readable by other users: an output the agent
cannot read holds the job, unless the agent was set up to run jobs as
its own user (`--job-user`). A job whose pod goes before its outputs are
fetched is held; `condor_release` runs it again. A job held by Kubernetes (an image that cannot be pulled, an
eviction, inputs that could not be fetched) is held here with the
reason; `condor_release` makes a new pod.

### A token for the access point

A job that talks to the access point, such as a glidein, can have the
agent keep an IDTOKEN for it in the job's directory:

```
+remote_SiteCredential       = "ap.token"
+remote_SiteCredentialLevels = "READ, ADVERTISE_STARTD"
```

The token names you and holds those authorization levels. It is in
`ap.token` in the job's working directory when the job starts, and is
replaced each time half its life is gone while the job is queued or
running. It goes when the job ends, and never comes back as an output.

- The access point decides when you submit: it must mint job IDTOKENs
  for you with those levels. If it does not, the job is held with the
  reason; with `+remote_SiteCredentialOptional = true`, it runs without
  one instead.
- Not on a cluster that sends jobs to an HTCondor pool. On one that
  runs jobs as Kubernetes pods, `ap.token` is a link to a file the pod
  mounts, which is replaced in place.
- The name may be one of your inputs; the token replaces it.
- No new token comes once the job ends, or once the access point has not
  asked for the job's status for 15 minutes.

### Files

- The executable is sent with the job. With `transfer_executable = false`
  it is a path on the cluster instead, and must be absolute.
- `transfer_input_files` lists files and directories inside the job's
  directory (`initialdir`, or the directory you submitted from). Each file
  lands at the top of the job's directory on the cluster under its own
  name, as HTCondor places inputs; a directory keeps its name, and a
  trailing `/` sends its contents instead. Files outside the job's
  directory are refused, except the executable.
- `http://` and `https://` entries are fetched by the agent on the login
  node, so the login node needs to reach them.
- `output` and `error` come back to the paths you gave. So do the files
  in `transfer_output_files`, under their own names, or where
  `transfer_output_remaps` sends them. Without `transfer_output_files`,
  every new file at the top of the job's directory comes back.
- Everything comes back inside the job's directory. An `output`,
  `error` or remap outside it is refused when you submit.
- An input or output is at most 1 GiB, unless the access point says
  otherwise.

## What comes back

When the batch job ends, the outputs are brought into the job's
directory, and only then does the job complete. The job's ad gets:

- `ExitCode`, or `ExitBySignal` and `ExitSignal`: the job's own, written
  by the wrapper that runs it, not Slurm's;
- `RemoteWallClockTime`, `RemoteUserCpu` and `RemoteSysCpu`, from
  Slurm's accounting;
- `CpusProvisioned` and `MemoryProvisioned`, what Slurm gave the job;
- `ResidentSetSize` and `ImageSize`, its peak memory in KiB, so
  `MemoryUsage` is set. The schedd rounds both; `ResidentSetSize_RAW`
  holds the exact value.

`GridJobId` is `batch site <sandbox> site/<server>/<cluster>/<key>`:
`<server>` is the API server's host and port, and the key names the
job's directory on the cluster.

## Holds

| `HoldReasonCode` | `HoldReason` starts with | Meaning |
|---|---|---|
| 47 | `Ran past its batch_runtime of N minutes` | Slurm ended the job at its walltime (`TIMEOUT`). Raise `batch_runtime`. |
| 34, subcode 102 | `Used more than the N MB it was given` | Slurm ended the job for its memory (`OUT_OF_MEMORY`). Raise `request_memory`. |
| 12 | `The job did not create`, `The job finished, but these output files are missing` | A file in `transfer_output_files` was not there when the job ended. |
| 12 | `Fetching output` | An output could not be brought back, five times. |
| 13 | (contains) `input changed after submit` | An input changed between the submit and the agent fetching it. Release the job to send the new file. |
| any | `Cluster "anvil" refused the job:` | Slurm or the agent refused the submit: a partition, account or limit it does not accept. The rest is Slurm's message. |
| any | `Creating the job on cluster "anvil": server answered 404: You have no cluster named "anvil"` | No cluster of yours has that name. |
| any | `The job does not say which cluster to run on` | `+remote_SiteCluster` is missing. |
| any | (contains) `batch_extra_submit_args: ... is not allowed` | An option the agent cannot pass on; the message says why. |
| any | `SiteServer "..." is not one of this access point's site servers` | `+remote_SiteServer` names a server the access point does not list. The message lists the ones it does. |
| any | `Input ... is outside the job's directory`, `output ... is outside the job's directory` | See Files above. |
| any | `Job removed from batch queue manually` | Someone ran `scancel` on the batch job at the site. |
| any | `The site GAHP is not set up` | The access point is missing a setting; tell its administrators. |

A batch job Slurm holds (`JobHeldUser`, `JobHeldAdmin`) is held here with
Slurm's reason. A job preempted, or whose node failed, is held with
Slurm's state and reason.

`condor_release` submits a held job again, as a new batch job: holding a
job cancels its batch job and removes its directory on the cluster.
`condor_rm` does the same.

A hold through the API server holds the batch job in Slurm instead. A
job already running is stopped and requeued held; when released, it
runs again from the start.

While the cluster's agent is away, the job keeps the state the agent
last reported. Start the agent again on the login node
(`htcondor-site-agent start`), and it picks up its jobs where they are.
