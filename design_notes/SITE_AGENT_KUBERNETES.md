# Site agent on Kubernetes: jobs as pods, files straight to the access point

Status: design, 2026-12-13. Builds on [SITE_AGENT.md](SITE_AGENT.md); read that first.

## Goal

A user with access to one Kubernetes namespace runs HTCondor jobs there, and launches annexes there, the way they do on a Slurm login node: the namespace becomes one more agent cluster. The agent runs inside the namespace as a small Deployment, creates one pod per job, and stays out of the data path: each job's pod downloads its inputs from the access point and uploads its outputs to it, with a credential the agent keeps for that job alone.

## Decisions

- **Assume no ReadWriteMany storage.** The agent and the job pods share no filesystem.
- **No file traffic through the agent, and none through the Kubernetes API server.** No `pods/exec`. Pods talk to the access point over HTTPS, so job pods need egress to it; a namespace without that is not supported.
- **The agent is a control loop.** It creates pods and per-job Secrets, polls pod status, reports to the server and keeps each job's credentials fresh. It never holds a job's files.
- **Small.** No client-go: a hand-written REST client for the few calls the agent makes (pods: create, list by label, patch, delete; secrets: create, update, delete), using the in-cluster ServiceAccount token and CA. Polling with a label selector, no watches; the job manager already polls the batch system.
- **One image.** The agent's image also runs the stager (`htcondor-site-agent stage-in`, `stage-out`); a static binary on a minimal base.
- **No credential leaves the cluster.** The agent uses its ServiceAccount's projected token, which Kubernetes rotates. The user's kubeconfig is used only by the user, to apply the manifests.

## Install and enroll

`htcondor-site-agent kubernetes manifest --server <url> [--namespace <ns>] [--default-image <image>]` prints the manifests; the user applies them with their own `kubectl`, so any kubeconfig works, login plugins included:

- ServiceAccount, Role and RoleBinding: pods create/get/list/patch/delete, secrets create/get/update/delete, in the namespace only.
- A ReadWriteOnce PersistentVolumeClaim for the agent's state directory (enrollment, job records), so a restarted agent finds its jobs.
- A Deployment, one replica, `Recreate` strategy, running `htcondor-site-agent run` with `--batch-system kubernetes`.

Enrollment is the usual device flow, run in the pod: `kubectl exec -it deploy/htcondor-site-agent -- htcondor-site-agent enroll --server <url>`. The refresh token lands on the claim, as it would in the user's home directory. Until enrolled, `run` waits and says so in its log.

## A job

For each job the agent creates:

1. **A Secret** `htcondor-job-<key>-<generation>`, labelled with the agent's labels, holding:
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

## Plan

1. Server: the transfer token type in the exchange, its table (next migration number), the file endpoints accepting it, `outputs/wanted`.
2. Agent: the REST client, the `kubernetes` backend, the job manager path for jobs whose pod moves its own files, the per-job Secret and its renewal, the ended annotation.
3. `stage-in`, `stage-out`.
4. `kubernetes manifest`, the image, docs (`docs/operator/site-agent.md`, `docs/user/site-jobs.md`).
5. Tests: unit tests against a fake API server; an end-to-end test on k3s in Docker (k8s-gahp's `test/k3s` shows how).

## Open questions

- Whether a `Recreate` Deployment with a ReadWriteOnce claim is acceptable on clusters that dislike idle Deployments.
- Whether to let a job choose a namespace other than the agent's.
