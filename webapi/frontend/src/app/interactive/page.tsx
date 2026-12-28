'use client';

// /interactive is the landing page for "interactive" job types — things
// the user attaches to in real time rather than batch-submits and walks
// away from:
//
//   - JupyterLab (managed via the jupytertunnel registry)
//   - VS Code and Desktop (apps: a server in a job, reached through the
//                job proxy on a Unix socket)
//   - Terminal  (vanilla-universe shell + heartbeat watchdog; the user
//                attaches via the existing /jobs/{id}/ssh WebSocket)
//
// Each section lists the user's current sessions and provides a launch
// form. Per-session detail pages live at /interactive/<kind>/[id].

import { useState } from 'react';
import {
  useMutation,
  useQuery,
  useQueryClient,
  type QueryClient,
} from '@tanstack/react-query';
import { useRouter } from 'next/navigation';
import Link from 'next/link';
import {
  api,
  ApiError,
  submitTargets,
  type AppSummary,
  type DesktopImageType,
  type InteractiveProfile,
  type InteractiveTerminalSummary,
  type JupyterInstanceSummary,
} from '@/lib/api';
import {
  interpretJobStatus,
  statusLabel,
  statusPillStyle,
  visualStatus,
  type Status,
} from '@/lib/jobStatus';
import { useJupyterReadyProbe } from '@/lib/useJupyterReadyProbe';
import {
  ResourceRequestPanel,
  DEFAULT_RESOURCE_REQUEST,
  resourceRequestToApi,
  type ResourceRequest,
} from '@/components/ResourceRequest';
import { SubmitLinesField } from '@/components/SubmitLinesField';
import { ConfirmButton } from '@/components/ConfirmButton';
import { SubmitTarget } from '@/components/SubmitTarget';
import { useKindAssignment, useMultiAP } from '@/lib/multiap';
import { useInteractiveAppOffered, useInteractiveApps } from '@/lib/interactiveApps';
import { appRoute, appStateLabel, type AppRoute } from '@/lib/apps';
import { isTransient, needsSignIn } from '@/lib/sessionLiveness';
import { ReconnectingNote, SignInNote } from '@/components/ReconnectingNote';

const DEFAULT_JUPYTER_IMAGE = 'quay.io/jupyter/scipy-notebook:latest';

export default function InteractivePage() {
  return (
    <div className="space-y-8 max-w-4xl">
      <div className="flex items-center gap-3">
        <h1 className="text-2xl font-bold text-gray-900">Interactive</h1>
        <span className="text-sm text-gray-500">
          Sessions you attach to in real time. Resources are released when
          the session ends or goes idle.
        </span>
      </div>

      <NoAppsOffered />
      <ProfilesSection />
      <JupyterSection />
      <VSCodeSection />
      <DesktopSection />
      <TerminalSection />
    </div>
  );
}

// What the page says when the site offers none of the three. Rendered
// above the sections, which hide themselves unless the caller still has
// a session in one -- so this and a leftover session can appear
// together, which is the honest picture.
function NoAppsOffered() {
  const offered = useInteractiveApps();
  if (offered === undefined || offered.length > 0) return null;
  return (
    <p className="rounded-sm border border-gray-200 bg-gray-50 p-4 text-sm text-gray-600">
      This access point does not offer interactive sessions. Work here is
      submitted as batch jobs.
    </p>
  );
}

// ----------------------------------------------------------------------
// Profiles
// ----------------------------------------------------------------------

const profileAppTitle: Record<InteractiveProfile['type'], string> = {
  jupyter: 'JupyterLab',
  vscode: 'VS Code',
  desktop: 'Desktop',
  terminal: 'Terminal',
};

// profileSummary is what a profile asks for, in a line: the server's
// defaults fill in whatever it leaves out.
function profileSummary(p: InteractiveProfile): string {
  const parts = [profileAppTitle[p.type] ?? p.type];
  if (p.cpus) parts.push(`${p.cpus} CPU${p.cpus === 1 ? '' : 's'}`);
  if (p.memory_mb) parts.push(`${Math.round((p.memory_mb / 1024) * 10) / 10} GB memory`);
  if (p.gpus) parts.push(`${p.gpus} GPU${p.gpus === 1 ? '' : 's'}`);
  return parts.join(' · ');
}

// launchProfile starts a session from a profile and answers the page
// to open: the request for its application, naming only the profile.
async function launchProfile(p: InteractiveProfile, schedd?: string): Promise<string> {
  switch (p.type) {
    case 'jupyter': {
      const resp = await api.jupyter.create({ profile: p.id }, schedd);
      return `/interactive/jupyter/${resp.instance_id}`;
    }
    case 'terminal': {
      const resp = await api.interactive.createTerminal({ profile: p.id }, schedd);
      return `/interactive/terminal/${encodeURIComponent(resp.job_id)}`;
    }
    default: {
      const app = await api.apps.create({ profile: p.id }, schedd);
      return `/interactive/${appRoute(app)}/${encodeURIComponent(app.id)}`;
    }
  }
}

// The operator's profiles: one button each, no form. Absent when the
// site defines none for this caller.
function ProfilesSection() {
  const router = useRouter();
  const queryClient = useQueryClient();
  const { data } = useQuery({
    queryKey: ['interactive', 'profiles'],
    queryFn: api.interactive.listProfiles,
  });
  const interactiveTarget = useLaunchTarget('interactive');
  const jupyterTarget = useLaunchTarget('jupyter');
  const [errorMsg, setErrorMsg] = useState<string | null>(null);
  const targetFor = (p: InteractiveProfile) =>
    p.type === 'jupyter' ? jupyterTarget : interactiveTarget;

  const launch = useMutation({
    mutationFn: (p: InteractiveProfile) => launchProfile(p, targetFor(p).schedd),
    onMutate: () => setErrorMsg(null),
    onSuccess: (path) => {
      invalidateInteractiveLists(queryClient);
      queryClient.invalidateQueries({ queryKey: ['apps'] });
      router.push(path);
    },
    onError: (err) => {
      setErrorMsg(err instanceof ApiError ? err.message : String(err));
    },
  });

  const profiles = data?.profiles ?? [];
  if (profiles.length === 0) return null;

  return (
    <SectionCard
      title="Profiles"
      hint="Sessions set up by your site, with the image and resources chosen for you."
    >
      <ul className="divide-y divide-gray-200 rounded-sm border border-gray-200 bg-white">
        {profiles.map((p) => (
          <li key={p.id} className="flex items-center justify-between gap-4 px-4 py-3">
            <div className="min-w-0">
              <div className="text-sm font-medium text-gray-900">{p.label}</div>
              {p.description && <div className="text-xs text-gray-600">{p.description}</div>}
              <div className="text-xs text-gray-500">{profileSummary(p)}</div>
            </div>
            <button
              type="button"
              onClick={() => launch.mutate(p)}
              disabled={launch.isPending || targetFor(p).blocked}
              className="shrink-0 rounded-sm bg-blue-600 px-3 py-1.5 text-sm font-medium text-white hover:bg-blue-700 disabled:opacity-50"
            >
              {launch.isPending && launch.variables?.id === p.id ? 'Launching…' : 'Launch'}
            </button>
          </li>
        ))}
      </ul>
      {errorMsg && <ErrorBanner>{errorMsg}</ErrorBanner>}
    </SectionCard>
  );
}

// ----------------------------------------------------------------------
// VS Code
// ----------------------------------------------------------------------

function VSCodeSection() {
  const offered = useInteractiveAppOffered('vscode');
  const router = useRouter();
  const queryClient = useQueryClient();

  const { data, isLoading, error } = useQuery({
    queryKey: ['apps'],
    queryFn: api.apps.list,
    refetchInterval: 5_000,
  });

  // Matches the server's applyDefaults, so the form opens showing what
  // it would submit rather than something it will silently change.
  const [resources, setResources] = useState<ResourceRequest>({
    ...DEFAULT_RESOURCE_REQUEST,
    cpus: 1,
    memoryMB: 4096,
    diskMB: 10240,
  });
  const [image, setImage] = useState('');
  const [workdir, setWorkdir] = useState('');
  const [submitLines, setSubmitLines] = useState('');
  const [displayName, setDisplayName] = useState('');
  const [errorMsg, setErrorMsg] = useState<string | null>(null);
  const target = useLaunchTarget('interactive');

  const submit = useMutation({
    mutationFn: () =>
      api.apps.create(
        {
          ...resourceRequestToApi(resources),
          image: image.trim() || undefined,
          workdir: workdir.trim() || undefined,
          submit_lines: submitLines.trim() || undefined,
          display_name: displayName.trim() || undefined,
        },
        target.schedd,
      ),
    onMutate: () => setErrorMsg(null),
    onSuccess: (app) => {
      queryClient.invalidateQueries({ queryKey: ['apps'] });
      // Straight to the session, the way launching a notebook does.
      // A launch that leaves you on the form looks like it did nothing,
      // and the waiting is the part that most needs somewhere to show.
      router.push(`/interactive/vscode/${encodeURIComponent(app.id)}`);
    },
    onError: (err) => {
      setErrorMsg(err instanceof ApiError ? err.message : String(err));
    },
  });

  // The list holds every app type; this section shows the editors.
  const apps = (data?.apps ?? []).filter((a) => appRoute(a) === 'vscode');

  // Not offered here, and nothing of this caller's still running: the
  // section has nothing left to say, so it goes rather than explaining
  // itself. It stays while a session is listed, because a session the
  // site has stopped offering is still the user's to open and to stop.
  if (offered === false && !isLoading && apps.length === 0) return null;

  return (
    <SectionCard
      title="VS Code"
      hint="Run a VS Code server inside the pool and open it in this browser. Needs a container image that provides code-server."
    >
      {isLoading && <p className="text-gray-400 text-sm">Loading sessions…</p>}
      {error && <SessionsLoadError error={error} />}
      {!isLoading && !error && apps.length === 0 && (
        <p className="text-gray-500 text-sm">No VS Code sessions.</p>
      )}
      {apps.length > 0 && <AppTable apps={apps} route="vscode" />}

      {offered === false ? (
        <p className="rounded-sm border border-gray-200 bg-gray-50 p-4 text-sm text-gray-600">
          This access point does not offer VS Code sessions. Any session
          listed above is still yours to use and to stop.
        </p>
      ) : (
        <div className="rounded-sm border border-gray-200 bg-white p-4 space-y-4 mt-3">
          <div className="text-sm font-medium text-gray-700">Launch new</div>
          <DisplayNameField value={displayName} onChange={setDisplayName} />
          <Field label="Container image (optional)">
            <input
              type="text"
              value={image}
              onChange={(e) => setImage(e.target.value)}
              className="w-full rounded-sm border border-gray-300 px-3 py-1.5 font-mono text-sm"
              placeholder="leave blank for this pool's default"
            />
            <p className="mt-1 text-xs text-gray-500">
              Ignored if your administrator has pinned an image. Extensions
              baked into an image are available in every session; ones you
              install by hand are reinstalled each time.
            </p>
          </Field>
          <Field label="Folder to open (optional)">
            <input
              type="text"
              value={workdir}
              onChange={(e) => setWorkdir(e.target.value)}
              className="w-full rounded-sm border border-gray-300 px-3 py-1.5 font-mono text-sm"
              placeholder="the job's scratch directory"
            />
          </Field>
          <ResourceRequestPanel value={resources} onChange={setResources} />
          <SubmitLinesField value={submitLines} onChange={setSubmitLines} />
          <LaunchTarget target={target} label="Access point for VS Code" />
          {errorMsg && <ErrorBanner>{errorMsg}</ErrorBanner>}
          <button
            onClick={() => submit.mutate()}
            disabled={submit.isPending || target.blocked}
            className="rounded-sm bg-brand-600 px-4 py-2 text-sm font-medium text-white hover:bg-brand-700 disabled:opacity-60"
          >
            {submit.isPending ? 'Submitting…' : 'Launch VS Code'}
          </button>
        </div>
      )}
    </SectionCard>
  );
}

function AppTable({ apps, route }: { apps: AppSummary[]; route: AppRoute }) {
  return (
    <table className="w-full text-sm">
      <thead>
        <tr className="text-left text-xs uppercase tracking-wide text-gray-500">
          <th className="py-1 font-medium">Job</th>
          <th className="py-1 font-medium">State</th>
          <th className="py-1 font-medium" />
        </tr>
      </thead>
      <tbody>
        {apps.map((app) => (
          <AppRow key={app.id} app={app} route={route} />
        ))}
      </tbody>
    </table>
  );
}

function AppRow({ app, route }: { app: AppSummary; route: AppRoute }) {
  const queryClient = useQueryClient();

  // The list does not probe whether the server is listening yet -- only
  // the single-app call does, because it costs a connection into the
  // job. So a row that the list calls "running" asks once it matters,
  // which is exactly while somebody is watching it start.
  const probe = useQuery({
    queryKey: ['apps', app.id],
    queryFn: () => api.apps.get(app.id),
    enabled: app.state === 'running',
    refetchInterval: 3_000,
  });
  const current = app.state === 'running' && probe.data ? probe.data : app;

  const remove = useMutation({
    mutationFn: () => api.apps.remove(app.id),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ['apps'] }),
  });

  return (
    <tr className="border-t border-gray-100">
      <td className="py-2 font-mono text-xs">
        {current.display_name && (
          <div className="font-sans text-sm text-gray-900">{current.display_name}</div>
        )}
        <Link
          href={`/jobs/${encodeURIComponent(current.job_id)}`}
          className="text-brand-600 hover:underline"
        >
          {current.job_id}
        </Link>
      </td>
      <td className="py-2">
        <span className="text-gray-800">{appStateLabel(current.state)}</span>
        {current.detail && (
          <span className="ml-2 text-xs text-gray-500">{current.detail}</span>
        )}
      </td>
      <td className="py-2 text-right space-x-3">
        <Link
          href={`/interactive/${route}/${encodeURIComponent(app.id)}`}
          className="text-brand-600 hover:underline"
        >
          {current.url ? 'Open' : 'Details'}
        </Link>
        <ConfirmButton
          compact
          label="End"
          confirmLabel="End"
          onConfirm={() => remove.mutate()}
          pending={remove.isPending}
        />
      </td>
    </tr>
  );
}

// ----------------------------------------------------------------------
// Desktop
// ----------------------------------------------------------------------

function DesktopSection() {
  const offered = useInteractiveAppOffered('desktop');
  const router = useRouter();
  const queryClient = useQueryClient();

  const { data, isLoading, error } = useQuery({
    queryKey: ['apps'],
    queryFn: api.apps.list,
    refetchInterval: 5_000,
  });

  // Matches the server's applyDefaults.
  const [resources, setResources] = useState<ResourceRequest>({
    ...DEFAULT_RESOURCE_REQUEST,
    cpus: 1,
    memoryMB: 4096,
    diskMB: 10240,
  });
  const [imageType, setImageType] = useState<DesktopImageType>('container');
  // One field per choice, so switching back and forth keeps what was
  // typed in each.
  const [image, setImage] = useState('');
  const [vmImage, setVMImage] = useState('');
  const [submitLines, setSubmitLines] = useState('');
  const [displayName, setDisplayName] = useState('');
  const [errorMsg, setErrorMsg] = useState<string | null>(null);
  const target = useLaunchTarget('interactive');
  const vm = imageType === 'vm';

  const submit = useMutation({
    mutationFn: () =>
      api.apps.create(
        {
          type: 'desktop',
          ...resourceRequestToApi(resources),
          image: (vm ? vmImage : image).trim() || undefined,
          image_type: vm ? 'vm' : undefined,
          submit_lines: submitLines.trim() || undefined,
          display_name: displayName.trim() || undefined,
        },
        target.schedd,
      ),
    onMutate: () => setErrorMsg(null),
    onSuccess: (app) => {
      queryClient.invalidateQueries({ queryKey: ['apps'] });
      router.push(`/interactive/desktop/${encodeURIComponent(app.id)}`);
    },
    onError: (err) => {
      setErrorMsg(err instanceof ApiError ? err.message : String(err));
    },
  });

  const apps = (data?.apps ?? []).filter((a) => appRoute(a) === 'desktop');

  // As for VS Code: gone when not offered and nothing is left to list.
  if (offered === false && !isLoading && apps.length === 0) return null;

  return (
    <SectionCard
      title="Desktop"
      hint="Run a desktop inside the pool and use it in this browser, for graphical applications such as QGIS. The container or virtual machine image decides which applications are there."
    >
      {isLoading && <p className="text-gray-400 text-sm">Loading sessions…</p>}
      {error && <SessionsLoadError error={error} />}
      {!isLoading && !error && apps.length === 0 && (
        <p className="text-gray-500 text-sm">No desktop sessions.</p>
      )}
      {apps.length > 0 && <AppTable apps={apps} route="desktop" />}

      {offered === false ? (
        <p className="rounded-sm border border-gray-200 bg-gray-50 p-4 text-sm text-gray-600">
          This access point does not offer desktop sessions. Any session
          listed above is still yours to use and to stop.
        </p>
      ) : (
        <div className="rounded-sm border border-gray-200 bg-white p-4 space-y-4 mt-3">
          <div className="text-sm font-medium text-gray-700">Launch new</div>
          <DisplayNameField value={displayName} onChange={setDisplayName} />
          <fieldset className="space-y-1">
            <legend className="text-sm font-medium text-gray-700">Runs from</legend>
            {(
              [
                ['container', 'Container image', 'A Linux desktop and its applications, from a container image.'],
                ['vm', 'Virtual machine image', 'A whole computer, from a disk image: any operating system that starts straight into a desktop.'],
              ] as const
            ).map(([value, title, help]) => (
              <label key={value} className="flex items-start gap-2 text-sm">
                <input
                  type="radio"
                  name="desktop-image-type"
                  checked={imageType === value}
                  onChange={() => setImageType(value)}
                  className="mt-1"
                />
                <span>
                  <span className="text-gray-900">{title}</span>{' '}
                  <span className="text-xs text-gray-500">{help}</span>
                </span>
              </label>
            ))}
          </fieldset>
          {vm ? (
            <Field label="Disk image">
              <input
                type="text"
                value={vmImage}
                onChange={(e) => setVMImage(e.target.value)}
                className="w-full rounded-sm border border-gray-300 px-3 py-1.5 font-mono text-sm"
                placeholder="leave blank for this pool's default, if it has one"
              />
              <p className="mt-1 text-xs text-gray-500">
                The address of a .qcow2, .img or .raw disk image, such as
                osdf:///path/to/desktop.qcow2. It must start straight into a
                desktop, already signed in. Changes made inside it are not
                kept when the session ends. Ask for enough disk below to
                hold the image.
              </p>
            </Field>
          ) : (
            <Field label="Container image">
              <input
                type="text"
                value={image}
                onChange={(e) => setImage(e.target.value)}
                className="w-full rounded-sm border border-gray-300 px-3 py-1.5 font-mono text-sm"
                placeholder="leave blank for this pool's default desktop, if it has one"
              />
              <p className="mt-1 text-xs text-gray-500">
                The image needs TurboVNC and a desktop environment such as
                Xfce.
              </p>
            </Field>
          )}
          <ResourceRequestPanel value={resources} onChange={setResources} />
          <SubmitLinesField value={submitLines} onChange={setSubmitLines} />
          <LaunchTarget target={target} label="Access point for the desktop" />
          {errorMsg && <ErrorBanner>{errorMsg}</ErrorBanner>}
          <button
            onClick={() => submit.mutate()}
            disabled={submit.isPending || target.blocked}
            className="rounded-sm bg-brand-600 px-4 py-2 text-sm font-medium text-white hover:bg-brand-700 disabled:opacity-60"
          >
            {submit.isPending ? 'Submitting…' : 'Launch desktop'}
          </button>
        </div>
      )}
    </SectionCard>
  );
}

// ----------------------------------------------------------------------
// JupyterLab
// ----------------------------------------------------------------------

function JupyterSection() {
  const offered = useInteractiveAppOffered('jupyter');
  const router = useRouter();
  const queryClient = useQueryClient();

  const { data, isLoading, error } = useQuery({
    queryKey: ['jupyter', 'instances'],
    queryFn: api.jupyter.list,
    refetchInterval: 5_000,
  });

  const [image, setImage] = useState(DEFAULT_JUPYTER_IMAGE);
  // Jupyter defaults to 2 CPU / 4 GB / 4 GB (matches the server-side
  // applyDefaults) so the form opens preconfigured for a notebook
  // instead of a 1-cpu watchdog.
  const [resources, setResources] = useState<ResourceRequest>({
    ...DEFAULT_RESOURCE_REQUEST,
    cpus: 2,
    memoryMB: 4096,
    diskMB: 4096,
  });
  const [submitLines, setSubmitLines] = useState('');
  const [displayName, setDisplayName] = useState('');
  const [errorMsg, setErrorMsg] = useState<string | null>(null);

  const target = useLaunchTarget('jupyter');

  const submit = useMutation({
    mutationFn: () =>
      api.jupyter.create(
        {
          image,
          ...resourceRequestToApi(resources),
          submit_lines: submitLines.trim() || undefined,
          display_name: displayName.trim() || undefined,
        },
        target.schedd,
      ),
    onMutate: () => setErrorMsg(null),
    onSuccess: (resp) => {
      queryClient.invalidateQueries({ queryKey: ['jupyter', 'instances'] });
      router.push(`/interactive/jupyter/${resp.instance_id}`);
    },
    onError: (err) => {
      setErrorMsg(err instanceof ApiError ? err.message : String(err));
    },
  });

  const instances = data?.instances ?? [];

  // Not offered here, and nothing of this caller's still running: the
  // section has nothing left to say, so it goes rather than explaining
  // itself. It stays while a session is listed, because a session the
  // site has stopped offering is still the user's to open and to stop.
  if (offered === false && !isLoading && instances.length === 0) return null;

  return (
    <SectionCard
      title="JupyterLab"
      hint="Run a notebook server inside the pool. macOS API hosts use vanilla universe + on-the-fly conda; Linux hosts use Docker."
    >
      {isLoading && <p className="text-gray-400 text-sm">Loading sessions…</p>}
      {error && <SessionsLoadError error={error} />}
      {!isLoading && !error && instances.length === 0 && (
        <p className="text-gray-500 text-sm">
          No JupyterLab sessions. Sessions live in API-server memory and
          reset on restart.
        </p>
      )}
      {instances.length > 0 && <JupyterTable instances={instances} />}

      {offered === false ? (
        <p className="rounded-sm border border-gray-200 bg-gray-50 p-4 text-sm text-gray-600">
          This access point does not offer JupyterLab sessions. Any session
          listed above is still yours to use and to stop.
        </p>
      ) : (
        <div className="rounded-sm border border-gray-200 bg-white p-4 space-y-4 mt-3">
          <div className="text-sm font-medium text-gray-700">Launch new</div>
          <DisplayNameField value={displayName} onChange={setDisplayName} />
          <Field label="Docker image">
            <input
              type="text"
              value={image}
              onChange={(e) => setImage(e.target.value)}
              className="w-full rounded-sm border border-gray-300 px-3 py-1.5 font-mono text-sm"
              placeholder={DEFAULT_JUPYTER_IMAGE}
            />
            <p className="mt-1 text-xs text-gray-500">
              Ignored on macOS API hosts (vanilla universe + on-the-fly
              conda env instead).
            </p>
          </Field>
          <ResourceRequestPanel value={resources} onChange={setResources} />
          <SubmitLinesField value={submitLines} onChange={setSubmitLines} />
          <LaunchTarget target={target} label="Access point for JupyterLab" />
          {errorMsg && <ErrorBanner>{errorMsg}</ErrorBanner>}
          <button
            onClick={() => submit.mutate()}
            disabled={submit.isPending || target.blocked}
            className="rounded-sm bg-brand-600 px-4 py-2 text-sm font-medium text-white hover:bg-brand-700 disabled:opacity-60"
          >
            {submit.isPending ? 'Submitting…' : 'Launch JupyterLab'}
          </button>
        </div>
      )}
    </SectionCard>
  );
}

function JupyterTable({ instances }: { instances: JupyterInstanceSummary[] }) {
  return (
    <div className="overflow-x-auto rounded-lg border border-gray-200 bg-white">
      <table className="min-w-full text-sm">
        <thead className="bg-gray-50 text-left text-xs uppercase tracking-wide text-gray-500">
          <tr>
            <th className="px-3 py-2">Instance</th>
            <th className="px-3 py-2">Job</th>
            <th className="px-3 py-2">Image</th>
            <th className="px-3 py-2">Status</th>
            <th className="px-3 py-2">Created</th>
            <th className="px-3 py-2"></th>
          </tr>
        </thead>
        <tbody className="divide-y divide-gray-100">
          {instances.map((inst) => (
            <JupyterRow key={inst.instance_id} inst={inst} />
          ))}
        </tbody>
      </table>
    </div>
  );
}

// JupyterRow is its own component so each row can host its own probe
// state via useJupyterReadyProbe. The probe runs once the helper is
// connected and flips this row's pill from "Launching" (amber) to
// "Ready" (green) the same way the detail page does — without that,
// the list and detail page disagreed on what "ready" means.
function JupyterRow({ inst }: { inst: JupyterInstanceSummary }) {
  const labReady = useJupyterReadyProbe({
    proxyPath: inst.proxy_path,
    instanceID: inst.instance_id,
    helperConnected: inst.connected === true,
  });
  // Compute the underlying job status, then upgrade to 'ready' iff the
  // probe confirms JupyterLab is serving. This mirrors the detail
  // page's logic exactly so the two views land on the same state.
  let status = jupyterRowStatus(inst);
  if (status === 'launching' && labReady) {
    status = 'ready';
  }
  return (
    <tr className="hover:bg-gray-50">
      <td className="px-3 py-2 font-mono text-xs">
        <Link
          href={`/interactive/jupyter/${inst.instance_id}`}
          className={
            inst.display_name ? 'font-sans text-sm text-brand-700 hover:underline' : 'text-brand-700 hover:underline'
          }
        >
          {inst.display_name || inst.instance_id}
        </Link>
      </td>
      <td className="px-3 py-2 font-mono text-xs text-gray-700">
        {inst.job_id ?? (inst.cluster_id ? `${inst.cluster_id}.0` : '—')}
      </td>
      <td className="px-3 py-2 font-mono text-xs text-gray-700 max-w-xs truncate">
        {inst.image ?? '—'}
      </td>
      <td className="px-3 py-2">
        <SharedStatusPill status={status} />
      </td>
      <td className="px-3 py-2 text-xs text-gray-500 whitespace-nowrap">
        {new Date(inst.created_at).toLocaleString()}
      </td>
      <td className="px-3 py-2 text-right">
        <Link
          href={`/interactive/jupyter/${inst.instance_id}`}
          className="text-xs text-gray-500 hover:text-gray-700"
        >
          Open ↗
        </Link>
      </td>
    </tr>
  );
}

// jupyterRowStatus turns a JupyterInstanceSummary into the shared
// Status used everywhere else. Synthesizes a pseudo-ad from the
// summary's job_* fields so the same interpretJobStatus path applies.
function jupyterRowStatus(inst: JupyterInstanceSummary): Status {
  const fakeAd: Record<string, unknown> = {};
  if (inst.job_status !== undefined) fakeAd.JobStatus = inst.job_status;
  if (inst.job_current_start_executing_date !== undefined)
    fakeAd.JobCurrentStartExecutingDate = inst.job_current_start_executing_date;
  if (inst.hold_reason_code !== undefined) fakeAd.HoldReasonCode = inst.hold_reason_code;
  if (inst.hold_reason !== undefined) fakeAd.HoldReason = inst.hold_reason;
  // The session's start stands in for the job's submit time, for how
  // long a spool hold has gone on.
  const created = Date.parse(inst.created_at);
  if (!Number.isNaN(created)) fakeAd.QDate = Math.floor(created / 1000);
  return interpretJobStatus({
    job: inst.job_status !== undefined ? fakeAd : undefined,
    helperConnected: inst.connected,
  });
}

// ----------------------------------------------------------------------
// Terminal
// ----------------------------------------------------------------------

function TerminalSection() {
  const offered = useInteractiveAppOffered('terminal');
  const router = useRouter();
  const queryClient = useQueryClient();

  // Server-side list. The handler enumerates the user's queue and
  // filters by the JobBatchName prefix in Go — see
  // httpserver/handlers_interactive.go. We previously tried a
  // schedd-side regexp constraint and it silently returned zero rows
  // in the macOS demo pool; doing the filtering in Go is portable.
  const termsQuery = useQuery({
    queryKey: ['interactive', 'terminals'],
    queryFn: api.interactive.listTerminals,
    refetchInterval: 5_000,
  });

  const [resources, setResources] = useState<ResourceRequest>(DEFAULT_RESOURCE_REQUEST);
  const [submitLines, setSubmitLines] = useState('');
  const [displayName, setDisplayName] = useState('');
  const [errorMsg, setErrorMsg] = useState<string | null>(null);

  const target = useLaunchTarget('interactive');

  const submit = useMutation({
    mutationFn: () =>
      api.interactive.createTerminal(
        {
          ...resourceRequestToApi(resources),
          submit_lines: submitLines.trim() || undefined,
          display_name: displayName.trim() || undefined,
        },
        target.schedd,
      ),
    onMutate: () => setErrorMsg(null),
    onSuccess: (resp) => {
      invalidateInteractiveLists(queryClient);
      router.push(`/interactive/terminal/${encodeURIComponent(resp.job_id)}`);
    },
    onError: (err) => {
      setErrorMsg(err instanceof ApiError ? err.message : String(err));
    },
  });

  const terminals = termsQuery.data?.terminals ?? [];

  // Not offered here, and nothing of this caller's still running: the
  // section has nothing left to say, so it goes rather than explaining
  // itself. It stays while a session is listed, because a session the
  // site has stopped offering is still the user's to open and to stop.
  if (offered === false && !termsQuery.isLoading && terminals.length === 0) return null;

  return (
    <SectionCard
      title="Terminal"
      hint="An interactive shell inside the pool. A terminal lasts as long as this tab stays connected and ends shortly after you close it. A named session, started from ssh or an agent, keeps running until you remove it."
    >
      {termsQuery.isLoading && (
        <p className="text-gray-400 text-sm">Loading sessions…</p>
      )}
      {termsQuery.error && <SessionsLoadError error={termsQuery.error} />}
      {!termsQuery.isLoading && !termsQuery.error && terminals.length === 0 && (
        <p className="text-gray-500 text-sm">
          No active terminal sessions.
        </p>
      )}
      {terminals.length > 0 && (
        <TerminalTable
          terminals={terminals}
          onChange={() => termsQuery.refetch()}
        />
      )}

      {offered === false ? (
        <p className="rounded-sm border border-gray-200 bg-gray-50 p-4 text-sm text-gray-600">
          This access point does not offer Terminal sessions. Any session
          listed above is still yours to use and to stop.
        </p>
      ) : (
        <div className="rounded-sm border border-gray-200 bg-white p-4 space-y-4 mt-3">
          <div className="text-sm font-medium text-gray-700">Launch new</div>
          <DisplayNameField value={displayName} onChange={setDisplayName} />
          <ResourceRequestPanel value={resources} onChange={setResources} />
          <SubmitLinesField value={submitLines} onChange={setSubmitLines} />
          <LaunchTarget target={target} label="Access point for the terminal" />
          {errorMsg && <ErrorBanner>{errorMsg}</ErrorBanner>}
          <button
            onClick={() => submit.mutate()}
            disabled={submit.isPending || target.blocked}
            className="rounded-sm bg-brand-600 px-4 py-2 text-sm font-medium text-white hover:bg-brand-700 disabled:opacity-60"
          >
            {submit.isPending ? 'Submitting…' : 'Launch terminal'}
          </button>
        </div>
      )}
    </SectionCard>
  );
}

// terminalRowStatus turns an InteractiveTerminalSummary into the
// shared Status. Same trick as jupyterRowStatus — build a pseudo-ad
// from the summary so we can run the same interpretJobStatus path.
function terminalRowStatus(t: InteractiveTerminalSummary): Status {
  const fakeAd: Record<string, unknown> = {
    JobStatus: t.job_status,
  };
  if (t.job_current_start_executing_date !== undefined)
    fakeAd.JobCurrentStartExecutingDate = t.job_current_start_executing_date;
  if (t.hold_reason_code !== undefined) fakeAd.HoldReasonCode = t.hold_reason_code;
  if (t.hold_reason !== undefined) fakeAd.HoldReason = t.hold_reason;
  const submitted = t.submitted_at ? Date.parse(t.submitted_at) : NaN;
  if (!Number.isNaN(submitted)) fakeAd.QDate = Math.floor(submitted / 1000);
  return interpretJobStatus({ job: fakeAd });
}

function TerminalTable({
  terminals,
  onChange,
}: {
  terminals: InteractiveTerminalSummary[];
  onChange: () => void;
}) {
  const queryClient = useQueryClient();

  const removeMut = useMutation({
    mutationFn: (jobID: string) => api.jobs.remove(jobID),
    onSuccess: () => {
      invalidateInteractiveLists(queryClient);
      onChange();
    },
  });

  return (
    <div className="overflow-x-auto rounded-lg border border-gray-200 bg-white">
      <table className="min-w-full text-sm">
        <thead className="bg-gray-50 text-left text-xs uppercase tracking-wide text-gray-500">
          <tr>
            <th className="px-3 py-2">Job</th>
            <th className="px-3 py-2">Session</th>
            <th className="px-3 py-2">Status</th>
            <th className="px-3 py-2">Submitted</th>
            <th className="px-3 py-2"></th>
          </tr>
        </thead>
        <tbody className="divide-y divide-gray-100">
          {terminals.map((t) => (
            <tr key={t.job_id} className="hover:bg-gray-50">
              <td className="px-3 py-2 font-mono text-xs">
                <Link
                  href={`/interactive/terminal/${encodeURIComponent(t.job_id)}`}
                  className="text-brand-700 hover:underline"
                >
                  {t.job_id}
                </Link>
              </td>
              <td className="px-3 py-2">
                {t.kind === 'session' ? (
                  <div className="space-y-0.5">
                    {t.display_name && (
                      <div className="text-sm text-gray-900">{t.display_name}</div>
                    )}
                    <div className="font-mono text-xs text-gray-700">
                      {t.name}
                    </div>
                    {t.ssh_command && (
                      <div className="font-mono text-[11px] text-gray-500 select-all">
                        {t.ssh_command}
                      </div>
                    )}
                  </div>
                ) : t.display_name ? (
                  <span className="text-sm text-gray-900">{t.display_name}</span>
                ) : (
                  <span className="text-xs text-gray-400">—</span>
                )}
              </td>
              <td className="px-3 py-2">
                {/* visualStatus remaps terminal 'executing' → 'ready'
                    so the pill is green/Ready once the SSH bridge can
                    actually attach (= the executable is running).
                    Without this, the list reports a yellow
                    "Executing" pill even though the session is fully
                    usable — inconsistent with how Jupyter's flow
                    surfaces "Ready" once usable. */}
                <SharedStatusPill status={visualStatus(terminalRowStatus(t), 'terminal')} />
              </td>
              <td className="px-3 py-2 text-xs text-gray-500 whitespace-nowrap">
                {t.submitted_at
                  ? new Date(t.submitted_at).toLocaleString()
                  : '—'}
              </td>
              <td className="px-3 py-2 text-right whitespace-nowrap">
                <Link
                  href={`/interactive/terminal/${encodeURIComponent(t.job_id)}`}
                  className="text-xs text-gray-500 hover:text-gray-700 mr-3"
                >
                  Open ↗
                </Link>
                <ConfirmButton
                  compact
                  onConfirm={() => removeMut.mutate(t.job_id)}
                  pending={
                    removeMut.isPending && removeMut.variables === t.job_id
                  }
                  title={`Remove job ${t.job_id}`}
                />
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

// ----------------------------------------------------------------------
// Shared bits
// ----------------------------------------------------------------------

// LaunchTargetState is where a launch goes, in multi-AP mode: the
// caller's assignment for the kind of work, and the access point picked
// (home unless they chose an alternate). Outside multi-AP mode schedd
// is undefined and nothing blocks a launch.
interface LaunchTargetState {
  multiAP: boolean;
  assignment?: ReturnType<typeof useKindAssignment>['data'];
  schedd?: string;
  setSchedd: (s: string) => void;
  blocked: boolean;
}

function useLaunchTarget(kind: 'interactive' | 'jupyter'): LaunchTargetState {
  const multiAP = useMultiAP();
  const { data: assignment } = useKindAssignment(kind, multiAP);
  const [chosen, setChosen] = useState('');
  if (!multiAP) return { multiAP, setSchedd: setChosen, blocked: false };
  const targets = submitTargets(assignment);
  const schedd = targets.includes(chosen) ? chosen : targets[0];
  return { multiAP, assignment, schedd, setSchedd: setChosen, blocked: !schedd };
}

function LaunchTarget({ target, label }: { target: LaunchTargetState; label: string }) {
  return (
    <SubmitTarget
      multiAP={target.multiAP}
      assignment={target.assignment}
      value={target.schedd ?? ''}
      onChange={target.setSchedd}
      label={label}
    />
  );
}

function SectionCard({
  title,
  hint,
  children,
}: {
  title: string;
  hint?: string;
  children: React.ReactNode;
}) {
  return (
    <section className="space-y-3">
      <div>
        <h2 className="text-sm font-semibold text-gray-800">{title}</h2>
        {hint && <p className="text-xs text-gray-500">{hint}</p>}
      </div>
      {children}
    </section>
  );
}

function Field({
  label,
  children,
}: {
  label: string;
  children: React.ReactNode;
}) {
  return (
    <label className="block">
      <span className="text-sm font-medium text-gray-700">{label}</span>
      <div className="mt-1">{children}</div>
    </label>
  );
}

// DisplayNameField is the optional name a launch gives its session. It
// is shown in the session list and on the session's page.
function DisplayNameField({
  value,
  onChange,
}: {
  value: string;
  onChange: (v: string) => void;
}) {
  return (
    <Field label="Name (optional)">
      <input
        type="text"
        value={value}
        onChange={(e) => onChange(e.target.value)}
        className="w-full rounded-sm border border-gray-300 px-3 py-1.5 text-sm"
        placeholder="e.g. Thesis analysis"
      />
    </Field>
  );
}

function ErrorBanner({ children }: { children: React.ReactNode }) {
  return (
    <div className="rounded-sm border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700">
      {children}
    </div>
  );
}

// SharedStatusPill renders a Status (from lib/jobStatus.ts) as a
// labeled pill. Used by both the Jupyter and Terminal list rows so
// the visual treatment matches the detail pages.
function SharedStatusPill({ status }: { status: Status }) {
  const style = statusPillStyle(status);
  return (
    <span className={style.badge}>
      {style.dot && <span className={style.dot} />}
      {statusLabel(status)}
    </span>
  );
}

// invalidateInteractiveLists nudges every cache entry the launcher /
// row actions might have stale data for. Pulled out so the same set
// is used in both Jupyter and Terminal flows.
function invalidateInteractiveLists(queryClient: QueryClient) {
  queryClient.invalidateQueries({ queryKey: ['jobs'] });
  queryClient.invalidateQueries({ queryKey: ['dashboard'] });
  queryClient.invalidateQueries({ queryKey: ['interactive', 'terminals'] });
  queryClient.invalidateQueries({ queryKey: ['jupyter', 'instances'] });
}

// A list that could not be read keeps showing what it last read; a
// failure a restarting server explains is a note, not an error.
function SessionsLoadError({ error }: { error: unknown }) {
  if (needsSignIn(error)) return <SignInNote />;
  if (isTransient(error)) return <ReconnectingNote />;
  return (
    <p className="text-red-600 text-sm">
      Could not load sessions: {error instanceof Error ? error.message : String(error)}
    </p>
  );
}
