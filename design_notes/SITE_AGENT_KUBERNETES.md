# Site agent on Kubernetes: jobs as pods, files straight to the access point

Status: implemented, 2026-12-13; "As built" lists where the code differs from the design. Builds on [SITE_AGENT.md](SITE_AGENT.md); read that first.

## Goal

A user with access to one Kubernetes namespace runs HTCondor jobs there, and launches annexes there, the way they do on a Slurm login node: the namespace becomes one more agent cluster. The agent runs inside the namespace as a small Deployment, creates one pod per job, and stays out of the data path: each job's pod downloads its inputs from the access point and uploads its outputs to it, with a credential the agent keeps for that job alone.

## Decisions

- **Assume no ReadWriteMany storage.** The agent and the job pods share no filesystem.
- **No file traffic through the agent, and none through the Kubernetes API server.** No `pods/exec`. Pods talk to the access point over HTTPS, so job pods need egress to it; a namespace without that is not supported.
- **The agent is a control loop.** It creates pods and per-job Secrets, polls pod status, reports to the server and keeps each job's credentials fresh. It never holds a job's files.
- **Small.** No client-go: a hand-written REST client for the few calls the agent makes (pods: create, get, list by label, patch, delete; secrets: create, get, list by label, update, delete), using the in-cluster ServiceAccount token and CA. Polling with a label selector, no watches; the job manager already polls the batch system.
- **One image.** The agent's image also runs the stager (`htcondor-site-agent stage-in`, `stage-out`); a static binary on a minimal base.
- **No credential leaves the cluster.** The agent uses its ServiceAccount's projected token, which Kubernetes rotates. The user's kubeconfig is used only by the user, to apply the manifests.

## Install and enroll

`htcondor-site-agent kubernetes manifest --server <url> [--namespace <ns>] [--default-image <image>]` prints the manifests; the user applies them with their own `kubectl`, so any kubeconfig works, login plugins included:

- ServiceAccount, Role and RoleBinding: pods create/get/list/patch/delete, secrets create/get/list/update/delete, in the namespace only.
- A ReadWriteOnce PersistentVolumeClaim for the agent's state directory (enrollment, job records), so a restarted agent finds its jobs.
- A Deployment, one replica, `Recreate` strategy, running `htcondor-site-agent run` with `--batch-system kubernetes`.

Enrollment is the usual device flow, run in the pod: `kubectl exec -it deploy/htcondor-site-agent -- htcondor-site-agent enroll --server <url>`. The refresh token lands on the claim, as it would in the user's home directory. Until enrolled, `run` waits and says so in its log.

## A job

For each job the agent creates:

1. **A Secret** `htcondor-job-<hash>-<generation>` (a job key is no DNS name; the hash is of the server and key), labelled with the agent's labels, holding:
   - `transfer-token`: the job's transfer token (below);
   - `manifest.json`: the input manifest (file numbers, sizes, SHA-256, relative paths, URL inputs) and the declared outputs;
   - the job's IDTOKEN, under the credential's file name, when the job asked for one (`Credential` in the job description).
2. **A pod**, `restartPolicy: Never`, with an `emptyDir` as the job's directory:
   - init container `stage-in` (agent image): reads the manifest and the transfer token, fetches each input from the relay and each URL input, checks sizes and digests, and lays them out under the job directory.
   - container `job` (the job's image): runs the job in the job directory. It mounts only the credential key of the Secret, never the transfer token; the credential appears at its requested name in the job directory through a symlink into the Secret volume, so a renewed token is seen without a restart.
   - container `stage-out` (agent image, an ordinary container, not a native sidecar, which the kubelet would stop when `job` exits): mounts the transfer token, the manifest, the job directory and a Downward API volume of the pod's annotations. It waits until the agent marks the job ended, then serves the outputs the access point asks for until the agent deletes the pod.

Resources come from the job description: CPUs, memory, GPUs (`nvidia.com/gpu` unless configured), disk as ephemeral storage. The image is the job's `k8s_image` (as k8s-gahp names it) or the install's `--default-image`.

### Ending

The agent reads the end from the pod's status: the `job` container's terminated state, exit code and reason (`OOMKilled` included; an OOM kill takes the whole container, so nothing inside it can report). It then:

1. patches the pod annotation `htcondor.org/job-ended` with the exit status;
2. reports the job's end to the server as today.

The kubelet updates the Downward API volume, and `stage-out` starts asking for output requests (below). When the server says the job is final, or the job is removed, the agent deletes the pod and the Secret.

## The transfer token

The agent gets it by the token exchange it already uses for job IDTOKENs: its access token as `actor_token`, `<key>.<generation>` as the `subject_token` (`SiteJobTokenType`), its `session_id`, and a new `requested_token_type`, `urn:htcondor:params:oauth:token-type:site-job-transfer`.

- Issued under the same conditions as a job IDTOKEN: the job is submitting, queued or running (or ended with outputs still wanted), for its current generation, and the agent holds the cluster's lease.
- Opaque, random, stored hashed with the job and generation, one hour, renewed by the agent at half-life into the Secret. Revoked when the job's generation changes or the job is final.
- Good only on that job's file endpoints below; refused everywhere else.

## Server

The relay in SITE_AGENT.md ("Streaming through the server") is unchanged on the GAHP's side. On the cluster's side, the transfer token is accepted in place of the agent's token and session, for its own job only:

- **Inputs.** `stage-in` calls `GET /api/v1/agent/jobs/{key}/inputs/{n}` as the agent does now; the server asks the GAHP through its long-poll and streams the file through.
- **Outputs.** Today the server hands a `job.send_output` task to the agent. For a job whose files go through its pod, which the server knows once the agent has asked for a transfer token, it hands the request to the pod instead: `stage-out` long-polls `GET /api/v1/agent/jobs/{key}/outputs/wanted` (new; transfer token only) and answers each with `PUT /api/v1/agent/jobs/{key}/outputs/{n}?transfer={id}`, as the agent does now. `stage-out` polls only after the job has ended, so a running pod holds no connection.

The agent's input cache does not apply: each pod fetches its inputs.

## Limits

- Job pods need HTTPS egress to the access point. Namespaces without it are not supported; exec staging through the API server is not offered.
- A transfer goes through the access point's API server, as every site-agent transfer does today.
- Anyone who can read Secrets in the namespace can use a job's transfer token until it expires; it reaches only that job's files. The namespace is the user's own.
- One agent per namespace. Multi-node jobs, `batch_queue` and hold/release of a running pod are not supported.
- A finished job's pod keeps its CPU, memory and GPU requests until the access point has fetched its outputs and the job is cleaned up.
- The agent's Role covers every pod and Secret in the namespace; a pod it creates may name any ServiceAccount there. The namespace should be the agent's alone.

## As built

Where the code differs from the design above, or settles what it left open:

- **Names and labels.** Pod and Secret are `htcondor-job-<hash>-<generation>`, the hash the first 20 hex digits of SHA-256 over the server URL and the job key. Labels: `app.kubernetes.io/managed-by=htcondor-site-agent`, `htcondor.org/server` (a hash of the server URL, so one agent serving several servers tells their jobs apart), `htcondor.org/job`, `htcondor.org/generation`. The Role also lists Secrets: renewal finds every job's Secret by label, and cleanup removes every generation's.
- **The output list.** The design did not say who lists a finished job's outputs; the agent cannot. `stage-out` posts the list (`POST /api/v1/agent/jobs/{key}/outputs`, transfer token, the first list per generation counts). The agent's end report carries `outputs_from_pod`; the server answers `waiting` for the job until the list is in, and the agent sends the report again each cycle. Declared outputs missing from the list hold the job (12), as the agent's own listing does. If `stage-out` stops before listing, or no list comes within 15 minutes, the agent holds the job itself (12).
- **Exit status.** The `job` container runs `sh ./.htcondor_job.sh` and copies the wrapper's `.htcondor_exit_status` into `/dev/termination-log`; the agent reads it from the container's terminated state.
- **Walltime.** A pod's `activeDeadlineSeconds` would count stage-in and stage-out too, so the pod gets none at creation. Once the `job` container has run past its walltime, the agent sets a deadline that has already passed, and the kubelet ends the pod (`DeadlineExceeded`, held with 47).
- **Other ends.** `OOMKilled` is held with 34/102. A failed `stage-in` is held with 13 and its termination message; an image that cannot be pulled, an eviction, or a pod deleted at the site is held with the reason; `condor_release` makes a new generation's pod, and the agent deletes the earlier generations' pods and Secrets first. A pod deleted after a cancel is the cancel's.
- **The credential.** Key `credential` in the Secret, mounted only in `job`, `optional`, with mode 0444; `stage-in` links `<name>` in the job directory to it. The agent takes the key out of the Secret when the job ends.
- **The job directory.** The stagers run as non-root with a restricted security context; the job runs as its image's user. `stage-in` makes the directories it writes 0777 and the files 0666 (0777 for executables), so any user in the pod can use them. An output `stage-out` cannot read (permission, or not a regular file) is listed as unreadable and holds the job with that reason, never dropped. `--job-user` (on `run` and `kubernetes manifest`) runs the job and the stagers as one user, with `fsGroup`.
- **After the end.** The ended mark is made again each cycle until it succeeds, and the 15-minute wait for the list counts from it. A finished job is watched until its clean-up: if its pod is gone or its `stage-out` stopped first, the agent reports `outputs_lost` and the server holds the finished job (12). A restarted agent finds such pods again by their ended mark.
- **Ownership.** The agent adopts or writes a pod or Secret by name only if it carries the agent's labels for that job, server and generation, and the job key annotation.
- **Transfer tokens and the access point.** As for a job's credential, a transfer token is issued only while the access point has asked after the job in the last 15 minutes (`site_jobs.gahp_seen_at`, or its creation). A job's tokens are deleted when it is completed, cancelled, removed or cleaned up.
- **Renewal.** The transfer token is renewed for every Secret of the server's jobs still there, not only for the jobs the agent tracks: a finished job's pod serves its outputs after the agent has let the job go. A refusal is not asked again for 15 minutes.
- **Using a transfer token.** The lease is checked at issue, not at each use. Inputs are relayed to a pod while its job is being submitted, queued or running; outputs while it is finished. The server registers a pod job's output transfer and wakes the pod's long-poll; it never queues a `job.send_output` task for it.
- **The image.** `Dockerfile.site-agent`: a static build on distroless, `ghcr.io/htcondor/golang-htcondor/site-agent`, tagged as the server's image. `kubernetes manifest --image` overrides it.
- **Enrolling in the pod.** `run --batch-system kubernetes` keeps the batch choice in the state directory, so `enroll` run by `kubectl exec` in the same pod sends jobs to Kubernetes without asking.
- **Not done.** Hold and release of a running pod are refused. No pod template or patch per job; the job pod has no security context of the site's choosing. `k8s_image` reaches the agent as `BatchDirectives.Image`, and `RequestDisk` as `DiskMB`.

## Plan

All done:

1. Server: the transfer token type in the exchange, its tables (migration 0055), the file endpoints accepting it, `outputs/wanted`, the output list.
2. Agent: the REST client (`siteagent/kube`), the `kubernetes` backend, the job manager path for jobs whose pod moves its own files, the per-job Secret and its renewal, the ended annotation.
3. `stage-in`, `stage-out`.
4. `kubernetes manifest`, the image, docs (`docs/operator/site-agent.md`, `docs/user/site-jobs.md`).
5. Tests: unit tests against a fake API server (`siteagent/kube/kubetest`); an end-to-end test with the real server and a fake kubelet; one on k3s in Docker (`hack/site-agent-k3s.sh`, `TestSiteAgentKubernetesOnK3s`), skipped unless a cluster is given.

## Open questions

- Whether a `Recreate` Deployment with a ReadWriteOnce claim is acceptable on clusters that dislike idle Deployments.
- Whether to let a job choose a namespace other than the agent's.
