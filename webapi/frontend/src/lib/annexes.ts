// The Annexes page's logic, apart from its rendering: what state a
// cluster is in, the launch form's defaults and its checks against the
// queue's limits, and what the page tells the chat assistant.
//
// The checks mirror webapi/httpserver/annex.go (planLaunch,
// checkLaunchLimits) so a launch the server would refuse is caught
// before it is sent. The server checks again; its refusal text is shown
// as it comes.

import type {
  AnnexAllocation,
  AnnexCluster,
  AnnexClusterList,
  AnnexCustomize,
  AnnexGlidein,
  AnnexLaunchRequest,
  AnnexLimits,
  AnnexQueue,
  AnnexTestJob,
  SiteEnrollmentResult,
} from './api';
import { ApiError } from './api';
import { timeAgo } from './usage';

// annex.ValidAnnexName, annex.ValidProject, siteagent.ValidClusterName.
export const ANNEX_NAME_RE = /^[A-Za-z0-9._-]{1,64}$/;
export const PROJECT_RE = /^[A-Za-z0-9._-]{0,64}$/;
export const CLUSTER_NAME_RE = /^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$/;
// annex.ValidScratch and annex.ValidTapisSystem.
export const SCRATCH_RE = /^\/[A-Za-z0-9._/-]{1,255}$/;

// validScratch is an absolute path of SCRATCH_RE's letters with no
// empty, "." or ".." part.
export function validScratch(p: string): boolean {
  return SCRATCH_RE.test(p) && p.slice(1).split('/').every((part) => part !== '' && part !== '.' && part !== '..');
}
export const TAPIS_SYSTEM_RE = /^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$/;
// annex.ValidTarballURL: an http(s) URL of characters the glidein's
// arguments can carry.
export const TARBALL_URL_RE = /^https?:\/\/[A-Za-z0-9._~:/?#@!&()*+,;=%-]+$/;
// A device code as an agent prints it: letters and digits, perhaps with
// a dash. The server's format is configurable, so this only keeps out
// what cannot be one.
export const USER_CODE_RE = /^[A-Z0-9-]{4,32}$/;

// An agent's approval ends back on /annexes, which says what happened:
// approvalNoticeQuery is the query /annexes/approve sends it there with,
// approvalNotice the sentence /annexes reads back from it. A name that
// is not a cluster name says nothing, so a made-up link cannot put
// arbitrary words on the page.
export function approvalNoticeQuery(r: SiteEnrollmentResult): string {
  if (!r.approved || !r.cluster) return 'denied=1';
  const q = new URLSearchParams({ added: r.cluster });
  if (r.replaced) q.set('replaced', '1');
  return q.toString();
}

export function approvalNotice(
  params: URLSearchParams | null,
): { ok: boolean; text: string; cluster?: string } | null {
  if (!params) return null;
  if (params.get('denied')) return { ok: false, text: 'Denied: the agent was not signed in.' };
  const cluster = params.get('added') ?? '';
  if (!CLUSTER_NAME_RE.test(cluster)) return null;
  return {
    ok: true,
    cluster,
    text: `Cluster ${cluster} added${params.get('replaced') ? ', replacing its previous agent' : ''}. Its partitions appear below once the agent reports them.`,
  };
}

// The server's defaults (annex.DefaultHours and friends).
export const DEFAULT_NODES = 1;
export const DEFAULT_HOURS = 4;
export const DEFAULT_IDLE_MINUTES = 10;

// unavailableText is the plain message for a server that does not
// launch annexes for this session: off (503), or a server in front of
// several access points (501), whose own key cannot sign a node in.
export function unavailableText(err: unknown, multiAP?: boolean): string | null {
  if (multiAP || (err instanceof ApiError && err.status === 501)) {
    return 'Annexes are not available on this server: it serves several access points.';
  }
  if (err instanceof ApiError && err.status === 503) {
    return 'Annexes are not turned on for this access point.';
  }
  return null;
}

// --- clusters -------------------------------------------------------

export type ClusterState =
  // A launch can go ahead.
  | { kind: 'ready' }
  // A launch can go ahead, but the agent has not been seen lately, so
  // nodes wait until it is back.
  | { kind: 'agent-away'; lastSeen?: string; host?: string }
  // The agent has not reported the cluster's partitions.
  | { kind: 'no-partitions'; online: boolean; lastSeen?: string; host?: string }
  // The TACC account is not connected.
  | { kind: 'tacc-not-connected'; connectURL: string }
  // Anything else the server says stops a launch, in its words.
  | { kind: 'not-ready'; reason: string };

// clusterState reads a cluster's readiness. The server's not_ready
// text is shown as it is except where the page has something better to
// offer than words: a button to ask the agent again, the install line,
// a link to connect TACC.
export function clusterState(c: AnnexCluster): ClusterState {
  if (c.kind === 'tapis' && c.tapis && !c.tapis.connected) {
    return { kind: 'tacc-not-connected', connectURL: c.tapis.connect_url };
  }
  if (c.kind === 'agent' && c.agent) {
    const { online, last_seen: lastSeen, host, batch_system: batch, probed_at: probedAt } = c.agent;
    // A cluster that is neither Slurm nor HTCondor has no partitions to
    // wait for, nor one probed and found to have no batch system: the
    // server's reason says so.
    if (!c.ready && c.queues.length === 0 && ((!batch && !probedAt) || batch === 'slurm' || batch === 'htcondor')) {
      return { kind: 'no-partitions', online, lastSeen, host };
    }
    if (c.ready && !online) return { kind: 'agent-away', lastSeen, host };
  }
  if (!c.ready) return { kind: 'not-ready', reason: c.not_ready || 'Not ready.' };
  return { kind: 'ready' };
}

// batchSystemName is a batch system as a person reads it.
export function batchSystemName(batch?: string): string | undefined {
  switch (batch) {
    case undefined:
    case '':
      return undefined;
    case 'slurm':
      return 'Slurm';
    case 'htcondor':
      return 'HTCondor';
    case 'local':
      return 'Jobs run on the host';
  }
  return batch;
}

// batchArgsLabel is the extra-options field's name: submit lines on a
// cluster that runs HTCondor, sbatch options elsewhere.
export function batchArgsLabel(batch?: string): string {
  return batch === 'htcondor' ? 'Extra submit lines' : 'Extra sbatch options';
}

// canLaunch is whether the form offers a cluster.
export function canLaunch(c: AnnexCluster): boolean {
  return c.ready;
}

// lastSeenText says when an agent was last heard from.
export function lastSeenText(lastSeen: string | undefined, now: number = Date.now()): string {
  return lastSeen ? `last seen ${timeAgo(lastSeen, now)}` : 'not seen yet';
}

// allocationLabel is an allocation as a choice reads: its name, and the
// SUs left and its expiry when the lookup found them.
export function allocationLabel(a: AnnexAllocation): string {
  const facts: string[] = [];
  if (a.sus) facts.push(`${a.sus} SUs`);
  if (a.expires) facts.push(`expires ${a.expires}`);
  return facts.length ? `${a.name} — ${facts.join(', ')}` : a.name;
}

// LOOKUP_STALE_MS is the server's annexAccountStale: a lookup waiting or
// running longer than this is replaced by the next one asked for.
export const LOOKUP_STALE_MS = 15 * 60 * 1000;

// lookupStuck is a TACC account lookup still running past LOOKUP_STALE_MS.
export function lookupStuck(c: AnnexCluster, now: number = Date.now()): boolean {
  const l = c.tapis?.account_lookup;
  if (!l?.running || !l.submitted_at) return false;
  const at = Date.parse(l.submitted_at);
  return !Number.isNaN(at) && now - at > LOOKUP_STALE_MS;
}

// lookupFollowing is whether the page waits on a TACC cluster's account
// lookup: running and not stuck, or finished with its result still being
// read.
export function lookupFollowing(c: AnnexCluster, now: number = Date.now()): boolean {
  const l = c.tapis?.account_lookup;
  if (!l) return false;
  return (l.running && !lookupStuck(c, now)) || !!l.pending;
}

// sentence ends text with a period, once.
export function sentence(text: string): string {
  return /[.!?]$/.test(text) ? text : `${text}.`;
}

// mustChooseAllocation is a TACC cluster with several allocations: TACC
// charges none of them unless one is named.
export function mustChooseAllocation(c: AnnexCluster): boolean {
  return c.kind === 'tapis' && !c.default_account && (c.accounts?.length ?? 0) > 1;
}

// installCommand is the line a person runs on a login node.
export function installCommand(installURL: string): string {
  return `curl -fsSL ${installURL} | sh`;
}

// --- the launch form ------------------------------------------------

// LaunchForm is the form's inputs as typed: numbers stay strings until
// they are checked, so "" can mean "the default".
export interface LaunchForm {
  cluster: string;
  queue: string;
  nodes: string;
  hours: string;
  cores: string;
  gpus: string;
  idleMinutes: string;
  project: string;
  annexName: string;
  // An HTCondor tarball to run instead of the release's; "" for the
  // release's.
  tarballURL: string;
  requireTarget: boolean;
  // Run until removed, where the queue allows it: no hours, and no idle
  // limit unless one is typed.
  untilRemoved: boolean;
  // TACC only: the $SCRATCH directory and the Tapis system to copy.
  scratch: string;
  tapisSystem: string;
}

export type LaunchField = Exclude<keyof LaunchForm, 'requireTarget' | 'untilRemoved'>;
export type FieldErrors = Partial<Record<LaunchField, string>>;

// defaultQueue is the queue a launch gets when it names none.
export function defaultQueue(c: AnnexCluster): AnnexQueue | undefined {
  return (
    c.queues.find((q) => q.name === c.default_queue) ??
    c.queues.find((q) => q.default) ??
    c.queues[0]
  );
}

export function queueOf(c: AnnexCluster | undefined, name: string): AnnexQueue | undefined {
  return c?.queues.find((q) => q.name === name);
}

// nodeLimit, hourLimit and coreLimit are a queue's bounds within the
// annex's own.
export function nodeLimit(q: AnnexQueue, limits?: AnnexLimits): number {
  return limits?.max_nodes ? Math.min(q.max_nodes, limits.max_nodes) : q.max_nodes;
}

export function hourLimit(q: AnnexQueue, limits?: AnnexLimits): number {
  return limits?.max_hours ? Math.min(q.max_hours, limits.max_hours) : q.max_hours;
}

export function coreLimit(q: AnnexQueue): number | undefined {
  return q.max_cores && q.max_cores > 0 ? q.max_cores : undefined;
}

// gpuLimit is the most GPUs per glidein a launch may ask for on a queue,
// or undefined where it has none or they come with the node.
export function gpuLimit(q: AnnexQueue): number | undefined {
  return q.max_gpus && q.max_gpus > 0 && !q.whole_node ? q.max_gpus : undefined;
}

// gpuText says what GPUs a queue's nodes have: "4 GPUs (a100)".
export function gpuText(n: number, type?: string): string {
  return `${n} ${n === 1 ? 'GPU' : 'GPUs'}${type ? ` (${type})` : ''}`;
}

// formFor is the form filled with a cluster's defaults, keeping what
// was typed for the annex name only when it was typed for this cluster.
export function formFor(c: AnnexCluster, limits?: AnnexLimits): LaunchForm {
  const q = defaultQueue(c);
  return {
    cluster: c.id,
    queue: q?.name ?? '',
    nodes: String(DEFAULT_NODES),
    hours: String(q ? Math.min(DEFAULT_HOURS, hourLimit(q, limits)) : DEFAULT_HOURS),
    cores: '',
    gpus: '',
    idleMinutes: String(DEFAULT_IDLE_MINUTES),
    project: c.default_account ?? '',
    annexName: c.default_annex_name,
    tarballURL: '',
    requireTarget: false,
    untilRemoved: false,
    scratch: '',
    tapisSystem: '',
  };
}

// withQueue moves the form to another queue, bringing the hours down
// to what it allows.
export function withQueue(form: LaunchForm, c: AnnexCluster, name: string, limits?: AnnexLimits): LaunchForm {
  const q = queueOf(c, name);
  if (!q) return { ...form, queue: name };
  const hours = Number(form.hours);
  const max = hourLimit(q, limits);
  return {
    ...form,
    queue: name,
    hours: Number.isInteger(hours) && hours > max ? String(max) : form.hours,
    cores: '',
    gpus: '',
    untilRemoved: form.untilRemoved && !!q.indefinite,
  };
}

// wholeNumber reads a form field: undefined for blank, NaN for anything
// that is not a whole number.
function wholeNumber(v: string): number | undefined {
  const t = v.trim();
  if (t === '') return undefined;
  return /^\d+$/.test(t) ? Number(t) : NaN;
}

function rangeError(what: string, n: number | undefined, max: number, where?: string): string | undefined {
  if (n === undefined || Number.isNaN(n) || n < 1 || n > max) {
    return `${what}${where ? ` on ${where}` : ''}: a whole number from 1 to ${max}.`;
  }
  return undefined;
}

// withUntilRemoved turns running until removed on or off. On, an idle
// limit left at the default goes, so the glideins stay up idle too; off,
// a blank one comes back as the default.
export function withUntilRemoved(form: LaunchForm, on: boolean): LaunchForm {
  const idle = form.idleMinutes.trim();
  if (on) {
    return { ...form, untilRemoved: true, idleMinutes: idle === String(DEFAULT_IDLE_MINUTES) ? '' : form.idleMinutes };
  }
  return { ...form, untilRemoved: false, idleMinutes: idle === '' || idle === '0' ? String(DEFAULT_IDLE_MINUTES) : form.idleMinutes };
}

// validateLaunch checks the form against the cluster's queue and the
// annex's limits. With no errors, request is what to send.
export function validateLaunch(
  form: LaunchForm,
  c: AnnexCluster | undefined,
  limits?: AnnexLimits,
): { errors: FieldErrors; request?: AnnexLaunchRequest } {
  const errors: FieldErrors = {};
  if (!c) {
    errors.cluster = 'Choose a cluster.';
    return { errors };
  }
  if (!c.ready) {
    errors.cluster = `${c.title} is not ready.`;
    return { errors };
  }
  const q = queueOf(c, form.queue);
  if (!q) {
    errors.queue = 'Choose a queue.';
    return { errors };
  }
  if (q.available && q.available.toLowerCase() !== 'up') {
    errors.queue = `${q.name} is ${q.available}, not up.`;
  }
  if (q.max_hours < 1) errors.queue = `${q.name} allows less than an hour.`;

  const nodes = wholeNumber(form.nodes) ?? DEFAULT_NODES;
  const nodesErr = rangeError('Glideins', nodes, nodeLimit(q, limits), q.name);
  if (nodesErr) errors.nodes = nodesErr;

  const untilRemoved = form.untilRemoved && !!q.indefinite;
  const hours = wholeNumber(form.hours) ?? Math.min(DEFAULT_HOURS, hourLimit(q, limits));
  const hoursErr =
    q.max_hours >= 1 && !untilRemoved ? rangeError('Hours', hours, hourLimit(q, limits), q.name) : undefined;
  if (hoursErr) errors.hours = hoursErr;

  const cores = wholeNumber(form.cores);
  const maxCores = coreLimit(q);
  if (cores !== undefined) {
    if (maxCores !== undefined) {
      const coresErr = rangeError('Cores per glidein', cores, maxCores, q.name);
      if (coresErr) errors.cores = coresErr;
    } else if (Number.isNaN(cores) || cores < 1) {
      errors.cores = 'Cores per glidein: a whole number, at least 1.';
    }
  }

  // GPUs per glidein: blank or 0 is none. A whole-node queue's GPUs come
  // with the node, so the field is not offered there and not sent.
  let gpus: number | undefined;
  if (!q.whole_node) {
    gpus = wholeNumber(form.gpus);
    const maxGPUs = gpuLimit(q);
    if (gpus !== undefined && (Number.isNaN(gpus) || gpus > 0)) {
      if (maxGPUs === undefined) {
        errors.gpus = `The nodes of ${q.name} have no GPUs.`;
      } else if (Number.isNaN(gpus) || gpus > maxGPUs) {
        errors.gpus = `GPUs per glidein on ${q.name}: a whole number from 0 to ${maxGPUs}.`;
      }
    }
  }

  // Until removed, a blank idle limit (or 0) is none.
  const idle = wholeNumber(form.idleMinutes) ?? (untilRemoved ? 0 : DEFAULT_IDLE_MINUTES);
  const idleErr =
    untilRemoved && idle === 0 ? undefined : rangeError('Idle minutes', idle, limits?.max_idle_minutes || 1440);
  if (idleErr) errors.idleMinutes = idleErr;

  const annexName = form.annexName.trim() || c.default_annex_name;
  if (!ANNEX_NAME_RE.test(annexName)) {
    errors.annexName = 'Annex name: 1 to 64 letters, digits, ".", "_" or "-".';
  }

  const project = form.project.trim();
  if (!PROJECT_RE.test(project)) {
    errors.project = 'Allocation: up to 64 letters, digits, ".", "_" or "-".';
  } else if (
    project &&
    c.accounts &&
    c.accounts.length > 0 &&
    c.kind === 'agent' &&
    !c.accounts.some((a) => a.toLowerCase() === project.toLowerCase())
  ) {
    errors.project = `${c.title} lists no allocation ${project} for you.`;
  } else if (!project && mustChooseAllocation(c)) {
    errors.project = 'Choose the allocation to charge.';
  }

  const scratch = form.scratch.trim().replace(/\/+$/, '');
  const tapisSystem = form.tapisSystem.trim();
  if (c.kind === 'tapis') {
    if (scratch && !validScratch(scratch)) {
      errors.scratch = '$SCRATCH directory: an absolute path of letters, digits, ".", "_", "-" and "/", with no "." or ".." part.';
    }
    if (tapisSystem && !TAPIS_SYSTEM_RE.test(tapisSystem)) {
      errors.tapisSystem = 'Tapis system: letters, digits, ".", "_" or "-".';
    }
  }

  const tarballURL = form.tarballURL.trim();
  if (tarballURL && !TARBALL_URL_RE.test(tarballURL)) {
    errors.tarballURL = 'HTCondor tarball: an http:// or https:// URL, with no spaces or quotes.';
  }

  if (Object.keys(errors).length > 0) return { errors };
  const request: AnnexLaunchRequest = untilRemoved
    ? { cluster: c.id, queue: q.name, nodes, indefinite: true, annex_name: annexName }
    : { cluster: c.id, queue: q.name, nodes, hours, idle_minutes: idle, annex_name: annexName };
  if (untilRemoved && idle > 0) request.idle_minutes = idle;
  if (c.tapis?.connector) request.connector = c.tapis.connector;
  if (cores !== undefined) request.cores = cores;
  if (gpus) request.gpus = gpus;
  if (project) request.project = project;
  if (tarballURL) request.tarball_url = tarballURL;
  if (form.requireTarget) request.require_target = true;
  if (c.kind === 'tapis' && scratch) request.scratch = scratch;
  if (c.kind === 'tapis' && tapisSystem) request.tapis_system = tapisSystem;
  return { errors, request };
}

// newIdempotencyKey names one launch. A retry of the same launch sends
// the same key, so the server answers it rather than launching twice.
export function newIdempotencyKey(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return `annex-${crypto.randomUUID()}`;
  }
  return `annex-${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}`;
}

// --- the list -------------------------------------------------------

// glideinFinished is a node that has left the cluster: its row is
// cleared rather than stopped.
export function glideinFinished(g: AnnexGlidein): boolean {
  return g.job_status === 3 || g.job_status === 4;
}

// annexNames are the annexes the list holds, for the test job's choice.
export function annexNames(glideins: AnnexGlidein[]): { name: string; cluster: string }[] {
  const seen = new Map<string, { name: string; cluster: string }>();
  for (const g of glideins) {
    if (glideinFinished(g)) continue;
    const key = `${g.cluster} ${g.annex_name}`;
    if (!seen.has(key)) seen.set(key, { name: g.annex_name, cluster: g.cluster });
  }
  return [...seen.values()];
}

// --- customizing an annex ------------------------------------------

// CustomizeForm is an annex's customization as typed: the job
// attributes one "Name = value" per line.
export interface CustomizeForm {
  jobAttributes: string;
  batchArgs: string;
  executeConfig: string;
}

export type CustomizeField = keyof CustomizeForm;
export type CustomizeErrors = Partial<Record<CustomizeField, string>>;

export const EMPTY_CUSTOMIZE: CustomizeForm = { jobAttributes: '', batchArgs: '', executeConfig: '' };

// The server's limits (annex.MaxJobAttributes and friends).
export const MAX_JOB_ATTRIBUTES = 32;
export const MAX_ATTRIBUTE_VALUE = 1024;
export const MAX_BATCH_ARGS = 1024;
export const MAX_EXECUTE_CONFIG = 16 * 1024;
const ATTRIBUTE_NAME_RE = /^[A-Za-z_][A-Za-z0-9_]*$/;

// customizeFormOf is a saved customization as the form shows it.
export function customizeFormOf(c?: AnnexCustomize | null): CustomizeForm {
  if (!c) return { ...EMPTY_CUSTOMIZE };
  const attrs = c.job_attributes ?? {};
  return {
    jobAttributes: Object.keys(attrs)
      .sort((a, b) => a.localeCompare(b))
      .map((n) => `${n} = ${attrs[n]}`)
      .join('\n'),
    batchArgs: c.batch_args ?? '',
    executeConfig: (c.execute_config ?? '').replace(/\n$/, ''),
  };
}

// customizeEmpty is a form that adds nothing.
export function customizeEmpty(f: CustomizeForm): boolean {
  return !f.jobAttributes.trim() && !f.batchArgs.trim() && !f.executeConfig.trim();
}

// customizeRequest checks the form as far as it can without the server
// (which also checks the expressions and the options) and, with no
// errors, is what to send: every field, so it replaces what was saved.
export function customizeRequest(
  form: CustomizeForm,
  kind: string | undefined,
): { errors: CustomizeErrors; request?: AnnexCustomize } {
  const errors: CustomizeErrors = {};
  const attrs: Record<string, string> = {};
  const seen = new Map<string, string>();
  for (const [i, raw] of form.jobAttributes.split('\n').entries()) {
    const line = raw.trim();
    if (!line || line.startsWith('#')) continue;
    const eq = line.indexOf('=');
    const name = eq < 0 ? line : line.slice(0, eq).trim();
    const value = eq < 0 ? '' : line.slice(eq + 1).trim();
    let err: string | undefined;
    if (eq < 0) err = `Line ${i + 1}: write it as Name = value.`;
    else if (!ATTRIBUTE_NAME_RE.test(name)) err = `Line ${i + 1}: "${name}" is not an attribute name.`;
    else if (seen.has(name.toLowerCase())) err = `Line ${i + 1}: ${name} is already set above.`;
    else if (!value) err = `Line ${i + 1}: ${name} has no value.`;
    else if (value.length > MAX_ATTRIBUTE_VALUE) err = `Line ${i + 1}: the value is longer than ${MAX_ATTRIBUTE_VALUE} characters.`;
    if (err) {
      errors.jobAttributes = err;
      break;
    }
    seen.set(name.toLowerCase(), name);
    attrs[name] = value;
  }
  if (!errors.jobAttributes && seen.size > MAX_JOB_ATTRIBUTES) {
    errors.jobAttributes = `At most ${MAX_JOB_ATTRIBUTES} attributes.`;
  }
  const batchArgs = form.batchArgs.trim();
  if (batchArgs && kind === 'tapis') {
    errors.batchArgs = "Extra batch options are not supported on TACC's clusters.";
  } else if (batchArgs.length > MAX_BATCH_ARGS) {
    errors.batchArgs = `At most ${MAX_BATCH_ARGS} characters.`;
  }
  const executeConfig = form.executeConfig.trim() ? form.executeConfig : '';
  if (executeConfig.length > MAX_EXECUTE_CONFIG) {
    errors.executeConfig = `At most ${MAX_EXECUTE_CONFIG} characters.`;
  }
  if (Object.keys(errors).length > 0) return { errors };
  return {
    errors,
    request: { job_attributes: attrs, batch_args: kind === 'tapis' ? '' : batchArgs, execute_config: executeConfig },
  };
}

// customizeFieldOf is the form field a server refusal names.
export function customizeFieldOf(field?: string): CustomizeField | undefined {
  switch (field) {
    case 'job_attributes':
      return 'jobAttributes';
    case 'batch_args':
      return 'batchArgs';
    case 'execute_config':
      return 'executeConfig';
  }
  return undefined;
}

// customizeSummary says what a customization adds, in a few words.
export function customizeSummary(c?: AnnexCustomize | null): string {
  if (!c) return 'none';
  const parts: string[] = [];
  const n = Object.keys(c.job_attributes ?? {}).length;
  if (n) parts.push(`${n} job ${n === 1 ? 'attribute' : 'attributes'}`);
  if (c.batch_args) parts.push('extra batch options');
  if (c.execute_config) parts.push('execute-point configuration');
  return parts.length ? parts.join(', ') : 'none';
}

// savedText is what a save did.
export function savedText(queuedUpdated: number): string {
  return `Saved; ${queuedUpdated} queued ${queuedUpdated === 1 ? 'glidein' : 'glideins'} updated.`;
}

// --- the chat assistant ---------------------------------------------

// annexesChatContext is what the page shows, for the assistant. Kept in
// step with annexesPageInstructions in handlers_chat_tools.go.
export function annexesChatContext({
  clusters,
  glideins,
  test,
  unavailable,
  now = Date.now(),
}: {
  clusters?: AnnexClusterList;
  glideins?: AnnexGlidein[];
  test?: AnnexTestJob | null;
  unavailable?: string;
  now?: number;
}): string {
  if (unavailable) return `The page shows only: ${unavailable}`;
  const lines: string[] = [];
  if (!clusters) {
    lines.push('Clusters: still loading.');
  } else if (clusters.clusters.length === 0) {
    lines.push('Clusters: none.');
  } else {
    lines.push('Clusters:');
    for (const c of clusters.clusters) {
      const s = clusterState(c);
      let state: string;
      switch (s.kind) {
        case 'ready':
          state = 'ready';
          break;
        case 'agent-away':
          state = `ready, but its agent is away (${lastSeenText(s.lastSeen, now)}${s.host ? ` on ${s.host}` : ''})`;
          break;
        case 'no-partitions':
          state = `not ready: its agent has not reported partitions (agent ${s.online ? 'online' : lastSeenText(s.lastSeen, now)})`;
          break;
        case 'tacc-not-connected':
          state = 'not ready: the TACC account is not connected';
          break;
        default:
          state = `not ready: ${s.reason}`;
      }
      const allocations = c.allocations?.length
        ? c.allocations.map(allocationLabel).join('; ')
        : c.accounts?.join(', ');
      const lookup = c.tapis?.account_lookup;
      const queues = c.queues
        .map((q) => {
          let gpus = '';
          if (q.max_gpus) {
            gpus = q.whole_node
              ? `, ${gpuText(q.max_gpus, q.gpu_type)} per node${q.gpus_not_advertised ? ' not offered to jobs that request GPUs' : ''}`
              : `, ≤${q.max_gpus} GPUs per glidein${q.gpu_type ? ` (${q.gpu_type})` : ''}`;
          }
          return `${q.name} (≤${q.max_nodes} glideins, ≤${q.max_hours} h${gpus})`;
        })
        .join(', ');
      lines.push(
        `  - ${c.title} [${c.kind === 'agent' ? 'own cluster' : 'TACC'}, id ${c.id}${c.arch ? `, Arch ${c.arch}` : ''}]: ${state}.` +
          (queues ? ` Queues: ${queues}.` : '') +
          (allocations ? ` Allocations: ${allocations}.` : '') +
          (c.tapis?.scratch ? ` $SCRATCH: ${c.tapis.scratch}.` : '') +
          (lookup?.running ? ' Looking up the TACC account now.' : '') +
          (lookup?.failed ? ` The last account lookup: ${lookup.message}.` : ''),
      );
    }
  }
  for (const n of clusters?.notes ?? []) lines.push(`Note: ${n.text}`);
  if (!glideins) {
    lines.push('Annexes: still loading.');
  } else if (glideins.length === 0) {
    lines.push('Annexes: none.');
  } else {
    lines.push(`Annexes (${glideins.length} glideins, newest first):`);
    for (const g of glideins.slice(0, 30)) {
      lines.push(
        `  - job ${g.job_id}, annex ${g.annex_name} on ${g.title}${g.queue ? ` (${g.queue})` : ''}: ${g.message}` +
          (g.error && !g.message.includes(g.error) ? ` Error: ${g.error}` : '') +
          (g.joined === undefined ? '' : g.joined ? ` Joined${g.machine ? ` as ${g.machine}` : ''}.` : ' Not joined yet.'),
      );
    }
  }
  if (test) {
    lines.push(`Test job ${test.job_id} on annex ${test.annex_name}: ${test.message}.`);
    if (test.output) lines.push(`Its output:\n${test.output.slice(0, 1500)}`);
  }
  return lines.join('\n');
}
