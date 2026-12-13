'use client';

// The launch form. Values are checked against the chosen queue's limits
// before anything is sent (validateLaunch); the server checks again and
// its refusal is shown as it comes.
//
// Customize holds what the annex adds to its glideins. It is filled
// with what is saved for the chosen cluster and annex name, and sent
// only once changed: the server saves it for the annex, and a launch
// that sends none uses what is saved.
//
// Each submission carries an Idempotency-Key. A retry of the same
// submission (same values) after a failure that may have launched -- a
// network error, a 5xx -- reuses the key, so the server answers 409
// rather than launching twice. A clear refusal or a success retires it.

import { useMemo, useRef, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  api,
  ApiError,
  type AnnexCluster,
  type AnnexCustomize,
  type AnnexLaunchRequest,
  type AnnexLaunchResponse,
  type AnnexLimits,
} from '@/lib/api';
import {
  allocationLabel,
  ANNEX_NAME_RE,
  coreLimit,
  customizeFieldOf,
  customizeFormOf,
  customizeRequest,
  customizeSummary,
  EMPTY_CUSTOMIZE,
  formFor,
  gpuLimit,
  gpuText,
  hourLimit,
  mustChooseAllocation,
  newIdempotencyKey,
  nodeLimit,
  queueOf,
  validateLaunch,
  withQueue,
  withUntilRemoved,
  type CustomizeErrors,
  type CustomizeField,
  type CustomizeForm,
  type FieldErrors,
  type LaunchField,
  type LaunchForm as Form,
} from '@/lib/annexes';
import { CustomizeFields } from './CustomizeFields';

const INPUT = 'mt-1 w-full rounded-sm border border-gray-300 px-2 py-1.5 text-sm';
// The allocation choice that opens a text field instead.
const ANOTHER = '\u0000another';

export function LaunchForm({
  clusters,
  limits,
}: {
  clusters: AnnexCluster[];
  limits?: AnnexLimits;
}) {
  const qc = useQueryClient();
  const first = clusters.find((c) => c.ready) ?? clusters[0];
  const [form, setForm] = useState<Form | null>(first ? formFor(first, limits) : null);
  const [errors, setErrors] = useState<FieldErrors>({});
  const [launched, setLaunched] = useState<AnnexLaunchResponse | null>(null);
  const pendingKey = useRef<{ key: string; body: string } | null>(null);

  // The cluster list may arrive after the first render, or lose the
  // chosen cluster; the form follows it.
  const current = form ? clusters.find((c) => c.id === form.cluster) : undefined;
  if (first && (!form || !current)) {
    const next = formFor(first, limits);
    setForm(next);
  }
  // On TACC's clusters an allocation the lookup did not list (one newer
  // than the lookup) may be typed.
  const [typingProject, setTypingProject] = useState(false);
  // A TACC account lookup may finish while the form is open: an
  // allocation it no longer lists gives way to its only one, unless it
  // was typed.
  const accountsKey = current ? `${current.id} ${(current.accounts ?? []).join(' ')}` : '';
  const [lastAccounts, setLastAccounts] = useState(accountsKey);
  if (accountsKey !== lastAccounts) {
    setLastAccounts(accountsKey);
    if (form && !typingProject && current?.accounts?.length && !current.accounts.includes(form.project)) {
      setForm({ ...form, project: current.default_account ?? '' });
    }
  }
  const listed = !!current?.accounts && current.accounts.length > 0;
  const typing = !listed || (current?.kind === 'tapis' && typingProject);

  // The customization saved for the cluster and annex name, filling the
  // fields until they are changed.
  const [custom, setCustom] = useState<CustomizeForm>(EMPTY_CUSTOMIZE);
  const [customDirty, setCustomDirty] = useState(false);
  const [customErrors, setCustomErrors] = useState<CustomizeErrors>({});
  const [customOpen, setCustomOpen] = useState(false);
  const annexName = form ? form.annexName.trim() || current?.default_annex_name || '' : '';
  const savedQuery = useQuery({
    queryKey: ['annexes', 'customize', current?.id ?? '', annexName],
    queryFn: () => api.annexes.customization(current!.id, annexName),
    enabled: !!current && ANNEX_NAME_RE.test(annexName),
    retry: false,
    staleTime: 30_000,
  });
  const saved = savedQuery.data;
  // A server with no application database (503) saves none: an empty
  // form is right. Otherwise the fields wait for what is saved, so an
  // edit cannot replace it unseen.
  const noStore = savedQuery.error instanceof ApiError && savedQuery.error.status === 503;
  const customReady = savedQuery.isSuccess || noStore;
  const customLoadError = savedQuery.error && !noStore ? savedQuery.error : null;
  // Another cluster or annex name starts over from what is saved for it.
  const customKey = `${current?.id ?? ''} ${annexName}`;
  const [lastCustomKey, setLastCustomKey] = useState(customKey);
  let dirty = customDirty;
  if (customKey !== lastCustomKey) {
    setLastCustomKey(customKey);
    setCustomDirty(false);
    setCustomErrors({});
    setCustom(customizeFormOf(saved));
    dirty = false;
  }
  const savedKey = saved ? `${saved.cluster} ${saved.annex_name} ${saved.updated_at ?? ''}` : '';
  const [lastSaved, setLastSaved] = useState('');
  if (savedKey !== lastSaved) {
    setLastSaved(savedKey);
    if (!dirty) setCustom(customizeFormOf(saved));
  }

  const launch = useMutation({
    mutationFn: ({ request, key }: { request: AnnexLaunchRequest; key: string }) =>
      api.annexes.launch(request, key),
    onMutate: () => setLaunched(null),
    onSuccess: (r, { request }) => {
      pendingKey.current = null;
      setLaunched(r);
      void qc.invalidateQueries({ queryKey: ['annexes', 'list'] });
      if (request.customize) {
        setCustomDirty(false);
        void qc.invalidateQueries({ queryKey: ['annexes', 'customize'] });
      }
    },
    onError: (err) => {
      // Refused outright: nothing was launched, so the next try is a new
      // submission. Anything else may have launched; keep the key.
      if (err instanceof ApiError && err.status >= 400 && err.status < 500 && !err.duplicate) {
        pendingKey.current = null;
      }
      if (err instanceof ApiError && err.duplicate) {
        void qc.invalidateQueries({ queryKey: ['annexes', 'list'] });
      }
    },
  });

  const queue = queueOf(current, form?.queue ?? '');
  const readyCount = useMemo(() => clusters.filter((c) => c.ready).length, [clusters]);

  if (!form || clusters.length === 0) {
    return <p className="text-sm text-gray-500">Add a cluster to launch an annex.</p>;
  }

  const untilRemoved = form.untilRemoved && !!queue?.indefinite;

  const set = (field: keyof Form, value: string | boolean) => {
    setForm({ ...form, [field]: value });
    if (field in errors) setErrors({ ...errors, [field]: undefined });
  };

  // A refusal of a customization field is shown at the field.
  const serverField = launch.error instanceof ApiError ? customizeFieldOf(launch.error.field) : undefined;
  const shownCustomErrors: CustomizeErrors =
    serverField && !customErrors[serverField] ? { ...customErrors, [serverField]: launch.error!.message } : customErrors;
  const setCustomField = (field: CustomizeField, value: string) => {
    setCustom({ ...custom, [field]: value });
    setCustomDirty(true);
    if (customErrors[field]) setCustomErrors({ ...customErrors, [field]: undefined });
    if (serverField === field) launch.reset();
  };

  const submit = () => {
    const { errors: errs, request } = validateLaunch(form, current, limits);
    setErrors(errs);
    let customize: AnnexCustomize | undefined;
    if (customDirty && customReady) {
      const checked = customizeRequest(custom, current?.kind);
      setCustomErrors(checked.errors);
      if (!checked.request) {
        setCustomOpen(true);
        return;
      }
      customize = checked.request;
    }
    if (!request) return;
    if (customize) request.customize = customize;
    const body = JSON.stringify(request);
    if (!pendingKey.current || pendingKey.current.body !== body) {
      pendingKey.current = { key: newIdempotencyKey(), body };
    }
    launch.mutate({ request, key: pendingKey.current.key });
  };

  const err = (f: LaunchField) =>
    errors[f] ? (
      <span className="mt-1 block text-xs text-red-700" role="alert">
        {errors[f]}
      </span>
    ) : null;

  return (
    <form
      noValidate
      aria-label="Launch an annex"
      className="space-y-4 rounded-lg border border-gray-200 bg-white p-4"
      onSubmit={(e) => {
        e.preventDefault();
        submit();
      }}
    >
      <div className="grid gap-4 sm:grid-cols-2">
        <label className="block text-sm">
          <span className="font-medium text-gray-800">Cluster</span>
          <select
            aria-label="Cluster"
            className={INPUT}
            value={form.cluster}
            onChange={(e) => {
              const c = clusters.find((x) => x.id === e.target.value);
              if (c) {
                setForm(formFor(c, limits));
                setErrors({});
                setTypingProject(false);
                setCustomDirty(false);
                setCustomErrors({});
              }
            }}
          >
            {clusters.map((c) => (
              <option key={c.id} value={c.id} disabled={!c.ready}>
                {c.title}
                {c.kind === 'tapis' ? ' (TACC)' : c.kind === 'ce' ? ' (HTCondor-CE)' : ''}
                {c.ready ? '' : ' — not ready'}
              </option>
            ))}
          </select>
          {err('cluster')}
          {readyCount === 0 && (
            <span className="mt-1 block text-xs text-gray-500">
              None of your clusters is ready; see above.
            </span>
          )}
        </label>

        <label className="block text-sm">
          <span className="font-medium text-gray-800">Queue</span>
          <select
            aria-label="Queue"
            className={INPUT}
            value={form.queue}
            disabled={!current || current.queues.length === 0}
            onChange={(e) => current && setForm(withQueue(form, current, e.target.value, limits))}
          >
            {current?.queues.map((q) => (
              <option key={q.name} value={q.name}>
                {q.label || q.name}
              </option>
            ))}
          </select>
          {queue && (
            <span className="mt-1 block text-xs text-gray-500">
              At most {nodeLimit(queue, limits)} glideins and {hourLimit(queue, limits)} hours
              {queue.indefinite ? ', or until removed' : ''}.
              {queue.cores ? ` ${queue.cores} cores per node.` : ''}
              {queue.memory_mb && !queue.memory_unrecorded
                ? ` ${Math.round(queue.memory_mb / 1024)} GB memory per node.`
                : ''}
              {queue.whole_node && queue.max_gpus
                ? ` ${gpuText(queue.max_gpus, queue.gpu_type)} per node, which come with it.`
                : ''}
              {queue.whole_node && queue.max_gpus && queue.gpus_not_advertised
                ? ' Jobs that request GPUs do not run here.'
                : ''}
            </span>
          )}
          {err('queue')}
        </label>

        <label className="block text-sm">
          <span className="font-medium text-gray-800">Glideins</span>
          <input
            aria-label="Glideins"
            className={INPUT}
            type="number"
            inputMode="numeric"
            min={1}
            max={queue ? nodeLimit(queue, limits) : undefined}
            value={form.nodes}
            onChange={(e) => set('nodes', e.target.value)}
            aria-invalid={!!errors.nodes}
          />
          {err('nodes')}
        </label>

        <div className="block text-sm">
          <label className="block">
            <span className="font-medium text-gray-800">Hours</span>
            <input
              aria-label="Hours"
              className={INPUT}
              type="number"
              inputMode="numeric"
              min={1}
              max={queue ? hourLimit(queue, limits) : undefined}
              value={untilRemoved ? '' : form.hours}
              placeholder={untilRemoved ? 'Until removed' : undefined}
              disabled={untilRemoved}
              onChange={(e) => set('hours', e.target.value)}
              aria-invalid={!!errors.hours}
            />
          </label>
          {queue?.indefinite && (
            <label className="mt-1 flex items-start gap-2">
              <input
                type="checkbox"
                className="mt-1"
                checked={form.untilRemoved}
                onChange={(e) => setForm(withUntilRemoved(form, e.target.checked))}
              />
              <span className="text-gray-800">Keep running until removed</span>
            </label>
          )}
          <span className="mt-1 block text-xs text-gray-500">
            {untilRemoved
              ? "The glideins stay up, idle or not, until you remove them. The cluster's agent renews their token for this access point where the access point allows it; without that, they lose touch with it when it expires."
              : 'How long each glidein runs, at most.'}
          </span>
          {err('hours')}
        </div>

        <label className="block text-sm">
          <span className="font-medium text-gray-800">Cores per glidein</span>
          <input
            aria-label="Cores per glidein"
            className={INPUT}
            type="number"
            inputMode="numeric"
            min={1}
            max={queue ? coreLimit(queue) : undefined}
            placeholder={
              current?.kind === 'ce'
                ? String(queue?.cores ?? 1)
                : queue?.cores
                  ? `${queue.cores} (the whole node)`
                  : 'the whole node'
            }
            value={form.cores}
            onChange={(e) => set('cores', e.target.value)}
            aria-invalid={!!errors.cores}
          />
          {err('cores')}
        </label>

        {queue && gpuLimit(queue) !== undefined && (
          <label className="block text-sm">
            <span className="font-medium text-gray-800">GPUs per glidein</span>
            <input
              aria-label="GPUs per glidein"
              className={INPUT}
              type="number"
              inputMode="numeric"
              min={0}
              max={gpuLimit(queue)}
              placeholder="None"
              value={form.gpus}
              onChange={(e) => set('gpus', e.target.value)}
              aria-invalid={!!errors.gpus}
            />
            <span className="mt-1 block text-xs text-gray-500">
              At most {gpuText(gpuLimit(queue) ?? 0, queue.gpu_type)}. Jobs that request GPUs run only on glideins
              launched with them.
            </span>
            {err('gpus')}
          </label>
        )}

        {/* A CE takes no allocation. */}
        {current?.kind !== 'ce' && (
        <label className="block text-sm">
          <span className="font-medium text-gray-800">Allocation</span>
          {!typing && current?.accounts ? (
            <select
              aria-label="Allocation"
              className={INPUT}
              value={form.project}
              onChange={(e) => {
                if (e.target.value === ANOTHER) {
                  setTypingProject(true);
                  set('project', '');
                  return;
                }
                set('project', e.target.value);
              }}
              aria-invalid={!!errors.project}
            >
              {!current.default_account && (
                <option value="">{mustChooseAllocation(current) ? 'Choose an allocation' : 'Your default'}</option>
              )}
              {current.accounts.map((a) => {
                const found = current.allocations?.find((x) => x.name === a);
                return (
                  <option key={a} value={a}>
                    {found ? allocationLabel(found) : a}
                    {current.kind === 'agent' && a === current.default_account ? ' (default)' : ''}
                  </option>
                );
              })}
              {current.kind === 'tapis' && <option value={ANOTHER}>Another allocation…</option>}
            </select>
          ) : (
            <input
              aria-label="Allocation"
              className={INPUT}
              type="text"
              autoComplete="off"
              placeholder={listed ? 'TG-ABC123456' : 'Your default'}
              value={form.project}
              onChange={(e) => set('project', e.target.value)}
              aria-invalid={!!errors.project}
            />
          )}
          {listed && typing && (
            <button
              type="button"
              className="mt-1 text-xs text-blue-700 underline hover:text-blue-900"
              onClick={() => {
                setTypingProject(false);
                set('project', current?.default_account ?? '');
              }}
            >
              Choose from your allocations
            </button>
          )}
          <span className="mt-1 block text-xs text-gray-500">
            Charged for each glidein while it runs.
            {current?.kind === 'tapis' && current.tapis?.connected && !current.tapis.account_checked_at
              ? ' Look up your allocations above to choose from them.'
              : ''}
          </span>
          {err('project')}
        </label>
        )}

        <label className="block text-sm">
          <span className="font-medium text-gray-800">Annex name</span>
          <input
            aria-label="Annex name"
            className={`${INPUT} font-mono`}
            type="text"
            autoComplete="off"
            value={form.annexName}
            placeholder={current?.default_annex_name}
            onChange={(e) => set('annexName', e.target.value)}
            aria-invalid={!!errors.annexName}
          />
          <span className="mt-1 block text-xs text-gray-500">
            A job with <code className="font-mono">+TargetAnnexName = &quot;{form.annexName.trim() || current?.default_annex_name}&quot;</code>{' '}
            runs only here.
          </span>
          {err('annexName')}
        </label>
      </div>

      <details className="text-sm">
        <summary className="cursor-pointer text-gray-700">More options</summary>
        <div className="mt-3 grid gap-4 sm:grid-cols-2">
          <label className="block">
            <span className="font-medium text-gray-800">Idle minutes</span>
            <input
            aria-label="Idle minutes"
              className={INPUT}
              type="number"
              inputMode="numeric"
              min={untilRemoved ? 0 : 1}
              max={limits?.max_idle_minutes}
              placeholder={untilRemoved ? 'Never' : undefined}
              value={form.idleMinutes}
              onChange={(e) => set('idleMinutes', e.target.value)}
              aria-invalid={!!errors.idleMinutes}
            />
            <span className="mt-1 block text-xs text-gray-500">A glidein with no job for this long leaves.</span>
            {err('idleMinutes')}
          </label>
          <label className="block sm:col-span-2">
            <span className="font-medium text-gray-800">HTCondor tarball</span>
            <input
              aria-label="HTCondor tarball"
              className={INPUT}
              type="url"
              placeholder="The current HTCondor release"
              autoComplete="off"
              value={form.tarballURL}
              onChange={(e) => set('tarballURL', e.target.value)}
              aria-invalid={!!errors.tarballURL}
            />
            <span className="mt-1 block text-xs text-gray-500">
              The URL of an HTCondor tarball for the glideins to run. Leave it empty for the current release.
            </span>
            {err('tarballURL')}
          </label>
          <label className="flex items-start gap-2 self-center">
            <input
              type="checkbox"
              className="mt-1"
              checked={form.requireTarget}
              onChange={(e) => set('requireTarget', e.target.checked)}
            />
            <span className="text-gray-800">Run only jobs that name this annex</span>
          </label>
          {current?.kind === 'tapis' && (
            <>
              <label className="block">
                <span className="font-medium text-gray-800">$SCRATCH directory</span>
                <input
                  aria-label="$SCRATCH directory"
                  className={`${INPUT} font-mono`}
                  type="text"
                  autoComplete="off"
                  placeholder={current.tapis?.scratch ?? 'Found by TACC'}
                  value={form.scratch}
                  onChange={(e) => set('scratch', e.target.value)}
                  aria-invalid={!!errors.scratch}
                />
                <span className="mt-1 block text-xs text-gray-500">
                  Only when TACC cannot find it. Run <code className="font-mono">echo $SCRATCH</code> on a login
                  node to see it.
                </span>
                {err('scratch')}
              </label>
              <label className="block">
                <span className="font-medium text-gray-800">Tapis system to copy</span>
                <input
                  aria-label="Tapis system to copy"
                  className={`${INPUT} font-mono`}
                  type="text"
                  autoComplete="off"
                  placeholder={current.tapis?.system}
                  value={form.tapisSystem}
                  onChange={(e) => set('tapisSystem', e.target.value)}
                  aria-invalid={!!errors.tapisSystem}
                />
                <span className="mt-1 block text-xs text-gray-500">
                  The public Tapis system your own on {current.title} is made from.
                </span>
                {err('tapisSystem')}
              </label>
            </>
          )}
        </div>
      </details>

      <details
        className="text-sm"
        open={customOpen || !!serverField || Object.values(customErrors).some(Boolean)}
        onToggle={(e) => setCustomOpen(e.currentTarget.open)}
      >
        <summary className="cursor-pointer text-gray-700">
          Customize
          {customDirty
            ? ' (changed; saved for this annex when you launch)'
            : saved?.updated_at
              ? ` (saved for ${saved.annex_name}: ${customizeSummary(saved)})`
              : ''}
        </summary>
        <div className="mt-3 space-y-3">
          <p className="text-xs text-gray-500">
            Settings this access point or your cluster asks of every glidein. Saved for annex{' '}
            <code className="font-mono">{annexName}</code> when you launch, and used by its later launches.
          </p>
          {savedQuery.isLoading && <p className="text-xs text-gray-500">Reading what is saved for this annex…</p>}
          {customLoadError && (
            <p className="rounded-sm border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700" role="alert">
              Could not read what is saved for annex {annexName}: {customLoadError.message}
            </p>
          )}
          <CustomizeFields
            form={custom}
            onChange={setCustomField}
            errors={shownCustomErrors}
            kind={current?.kind}
            batchSystem={current?.agent?.batch_system}
            disabled={!customReady}
          />
        </div>
      </details>

      <div className="flex flex-wrap items-center gap-3">
        <button
          type="submit"
          disabled={launch.isPending || !current?.ready}
          className="rounded-sm bg-brand-600 px-4 py-2 text-sm font-medium text-white hover:bg-brand-700 disabled:opacity-60"
        >
          {launch.isPending ? 'Launching…' : 'Launch'}
        </button>
        <span className="text-xs text-gray-500">
          {untilRemoved
            ? form.idleMinutes.trim() && form.idleMinutes.trim() !== '0'
              ? `Each glidein leaves when it has been idle for ${form.idleMinutes} minutes, or when you remove it.`
              : 'Each glidein runs until you remove it.'
            : `Each glidein leaves when it has been idle for ${form.idleMinutes || '10'} minutes or its hours are up.`}
        </span>
      </div>

      {launch.error && !serverField && <LaunchError err={launch.error} />}
      {launched && <Launched r={launched} />}
    </form>
  );
}

function LaunchError({ err }: { err: Error }) {
  if (err instanceof ApiError && err.duplicate) {
    return (
      <p className="rounded-sm border border-amber-200 bg-amber-50 px-3 py-2 text-sm text-amber-900" role="status">
        This launch was already sent{err.duplicate.job_id ? ` (job ${err.duplicate.job_id})` : ''}. Its glideins are
        listed below.
      </p>
    );
  }
  return (
    <p className="rounded-sm border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700" role="alert">
      {err.message}
    </p>
  );
}

function Launched({ r }: { r: AnnexLaunchResponse }) {
  const name = r.cluster.replace(/^(agent|tapis):/, '');
  return (
    <div className="rounded-sm border border-green-200 bg-green-50 px-3 py-2 text-sm text-green-800" role="status">
      <p>
        Launched {r.nodes} {r.nodes === 1 ? 'glidein' : 'glideins'}
        {r.gpus ? ` with ${gpuText(r.gpus)} each` : ''} of annex{' '}
        <code className="font-mono">{r.annex_name}</code> on {name}, queue {r.queue},{' '}
        {r.indefinite ? 'until removed' : `for up to ${r.hours} ${r.hours === 1 ? 'hour' : 'hours'}`} (jobs{' '}
        {r.job_ids.join(', ')}).
      </p>
      {r.customize && <p className="mt-1">With this annex&apos;s customization: {customizeSummary(r.customize)}.</p>}
      {(r.warnings ?? []).map((w) => (
        <p key={w} className="mt-1 text-amber-900">
          {w}
        </p>
      ))}
    </div>
  );
}
