'use client';

// Projects: the schedd's project records, with their members, leads and
// the access requests naming them. Administrators see every project,
// leads the projects they lead, members theirs (read-only). What each may
// do is decided by the server at every action; this page only offers it.

import { useMemo, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { type Project, type ProjectMember, projectsApi, within } from '@/lib/projects';
import { SignInDetails, SignInSummary } from '@/components/SignInDetails';

const DAY_MS = 24 * 60 * 60 * 1000;

function when(iso?: string): string {
  return iso ? new Date(iso).toLocaleDateString() : '—';
}

export default function ProjectsPage() {
  const list = useQuery({ queryKey: ['projects'], queryFn: projectsApi.list, retry: false });
  const [search, setSearch] = useState('');
  const [selected, setSelected] = useState<string | null>(null);
  const [filter, setFilter] = useState<'all' | 'enabled' | 'disabled' | 'expiring'>('all');
  const rows = useMemo(() => {
    const q = search.trim().toLowerCase();
    return (list.data?.projects ?? []).filter((p) => {
      if (filter === 'enabled' && !p.enabled) return false;
      if (filter === 'disabled' && p.enabled) return false;
      if (filter === 'expiring' && p.expiring === 0) return false;
      if (!q) return true;
      return (
        p.name.toLowerCase().includes(q) ||
        (p.description ?? '').toLowerCase().includes(q) ||
        p.leads.some((l) => l.toLowerCase().includes(q))
      );
    });
  }, [list.data, search, filter]);

  return (
    <div className="space-y-4">
      <h1 className="text-xl font-semibold">Projects</h1>
      {list.error && <p className="text-sm text-red-600">{(list.error as Error).message}</p>}
      {list.data?.admin && <CreateProject />}
      <div className="flex flex-wrap items-center gap-2">
        <input
          aria-label="Search projects"
          placeholder="Search by name, description or lead"
          className="w-72 rounded-sm border border-gray-300 px-2 py-1 text-sm"
          value={search}
          onChange={(e) => setSearch(e.target.value)}
        />
        <select
          aria-label="Filter projects"
          className="rounded-sm border border-gray-300 px-2 py-1 text-sm"
          value={filter}
          onChange={(e) => setFilter(e.target.value as typeof filter)}
        >
          <option value="all">All</option>
          <option value="enabled">Enabled</option>
          <option value="disabled">Disabled</option>
          <option value="expiring">Members expiring</option>
        </select>
      </div>
      {list.data && rows.length === 0 && <p className="text-sm text-gray-500">No projects.</p>}
      {rows.length > 0 && (
        <table className="min-w-full text-sm">
          <thead className="bg-gray-50 text-left text-xs text-gray-500">
            <tr>
              <th className="px-3 py-2 font-medium">Name</th>
              <th className="px-3 py-2 font-medium">Description</th>
              <th className="px-3 py-2 font-medium">Members</th>
              <th className="px-3 py-2 font-medium">Leads</th>
              <th className="px-3 py-2 font-medium">State</th>
              <th className="px-3 py-2 font-medium">Running / idle</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-gray-100">
            {rows.map((p) => (
              <tr key={p.name} className="cursor-pointer hover:bg-gray-50" onClick={() => setSelected(p.name)} data-testid={`project-${p.name}`}>
                <td className="px-3 py-2 font-mono text-xs">
                  {p.name}
                  {p.invalid_name && <span className="ml-1 text-red-600">(not a valid project name)</span>}
                </td>
                <td className="px-3 py-2 text-xs text-gray-700">{p.description || '—'}</td>
                <td className="px-3 py-2 text-xs">
                  {p.members}
                  {p.expiring > 0 && <span className="ml-1 text-amber-700">({p.expiring} expiring)</span>}
                </td>
                <td className="px-3 py-2 text-xs">{p.leads.join(', ') || '—'}</td>
                <td className="px-3 py-2 text-xs">{p.enabled ? 'enabled' : `disabled${p.disable_reason ? `: ${p.disable_reason}` : ''}`}</td>
                <td className="px-3 py-2 text-xs">
                  {p.running} / {p.idle}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {selected && <ProjectDetail name={selected} onClose={() => setSelected(null)} />}
    </div>
  );
}

function CreateProject() {
  const qc = useQueryClient();
  const [name, setName] = useState('');
  const [description, setDescription] = useState('');
  const create = useMutation({
    mutationFn: () => projectsApi.create(name.trim(), description.trim()),
    onSuccess: () => {
      setName('');
      setDescription('');
      void qc.invalidateQueries({ queryKey: ['projects'] });
    },
  });
  return (
    <form
      className="flex flex-wrap items-end gap-2"
      onSubmit={(e) => {
        e.preventDefault();
        create.mutate();
      }}
    >
      <input aria-label="New project name" placeholder="New project" className="rounded-sm border border-gray-300 px-2 py-1 text-sm" value={name} onChange={(e) => setName(e.target.value)} />
      <input aria-label="New project description" placeholder="Description" className="w-72 rounded-sm border border-gray-300 px-2 py-1 text-sm" value={description} onChange={(e) => setDescription(e.target.value)} />
      <button type="submit" disabled={!name.trim() || create.isPending} className="rounded-sm bg-brand-600 px-3 py-1 text-sm text-white disabled:opacity-50">
        Create
      </button>
      {create.error && <span className="text-xs text-red-600">{(create.error as Error).message}</span>}
    </form>
  );
}

type DetailTab = 'members' | 'requests';

function ProjectDetail({ name, onClose }: { name: string; onClose: () => void }) {
  const qc = useQueryClient();
  const detail = useQuery({ queryKey: ['projects', name], queryFn: () => projectsApi.get(name) });
  const [tab, setTab] = useState<DetailTab>('members');
  const [error, setError] = useState<string | null>(null);
  const refresh = () => {
    setError(null);
    void qc.invalidateQueries({ queryKey: ['projects'] });
  };
  const run = useMutation({
    mutationFn: (f: () => Promise<unknown>) => f(),
    onSuccess: refresh,
    onError: (e) => setError((e as Error).message),
  });
  const p = detail.data;
  const manage = p?.role === 'admin' || p?.role === 'lead';
  return (
    <section aria-label={`Project ${name}`} className="space-y-3 rounded-sm border border-gray-200 p-4">
      <div className="flex items-start justify-between">
        <div>
          <h2 className="font-mono text-lg">{name}</h2>
          {p && <p className="text-sm text-gray-600">{p.description || 'No description.'}</p>}
          {p?.created_by && (
            <p className="text-xs text-gray-500" data-testid="project-created">
              Created {p.created_at ? new Date(p.created_at).toLocaleString() : ''} by {p.created_by}
            </p>
          )}
        </div>
        <button type="button" onClick={onClose} className="text-sm text-gray-500 hover:text-gray-800">
          Close
        </button>
      </div>
      {error && (
        <p role="alert" className="rounded-sm border border-red-200 bg-red-50 p-2 text-xs text-red-700">
          {error}
        </p>
      )}
      {p && manage && (
        <div className="flex flex-wrap gap-2 text-sm">
          <button
            type="button"
            className="rounded-sm border border-gray-300 px-2 py-0.5"
            onClick={() => {
              const d = window.prompt('Description', p.description ?? '');
              if (d !== null) run.mutate(() => projectsApi.update(name, { description: d }));
            }}
          >
            Edit description
          </button>
          {p.role === 'admin' && (
            <>
              <button
                type="button"
                className="rounded-sm border border-gray-300 px-2 py-0.5"
                onClick={() => run.mutate(() => projectsApi.update(name, { enabled: !p.enabled }))}
              >
                {p.enabled ? 'Disable' : 'Enable'}
              </button>
              <button
                type="button"
                className="rounded-sm border border-red-300 px-2 py-0.5 text-red-700"
                onClick={() => {
                  if (window.confirm(`Delete project ${name}?`)) run.mutate(() => projectsApi.remove(name).then(onClose));
                }}
              >
                Delete
              </button>
            </>
          )}
        </div>
      )}
      {manage && (
        <div role="tablist" className="inline-flex overflow-hidden rounded-sm border border-gray-300 text-sm">
          {(['members', 'requests'] as DetailTab[]).map((t) => (
            <button
              key={t}
              type="button"
              role="tab"
              aria-selected={tab === t}
              onClick={() => setTab(t)}
              className={`px-3 py-1 ${tab === t ? 'bg-brand-600 text-white' : 'bg-white text-gray-600'}`}
            >
              {t === 'members' ? 'Members' : 'Requests'}
            </button>
          ))}
        </div>
      )}
      {p && tab === 'members' && <Members project={p} run={(f) => run.mutate(f)} />}
      {p && manage && tab === 'requests' && <Requests project={name} onDone={refresh} onError={setError} />}
    </section>
  );
}

function Members({ project, run }: { project: Project; run: (f: () => Promise<unknown>) => void }) {
  const [account, setAccount] = useState('');
  const [days, setDays] = useState(project.role === 'lead' ? 365 : 0);
  const manage = project.role === 'admin' || project.role === 'lead';
  const members = project.member_list ?? [];
  const expiry = (d: number) => (d > 0 ? new Date(Date.now() + d * DAY_MS).toISOString() : undefined);
  return (
    <div className="space-y-2">
      {manage && (
        <form
          className="flex flex-wrap items-end gap-2 text-sm"
          onSubmit={(e) => {
            e.preventDefault();
            run(() => projectsApi.addMember(project.name, account.trim(), expiry(days)));
            setAccount('');
          }}
        >
          <input aria-label="Member account" placeholder="user@domain" className="rounded-sm border border-gray-300 px-2 py-1" value={account} onChange={(e) => setAccount(e.target.value)} />
          <label className="text-xs text-gray-600">
            Expires in days {project.role === 'admin' && '(0 for never)'}
            <input aria-label="Member expiry days" type="number" min={project.role === 'lead' ? 1 : 0} className="ml-1 w-20 rounded-sm border border-gray-300 px-1 py-1" value={days} onChange={(e) => setDays(Number(e.target.value))} />
          </label>
          <button type="submit" disabled={!account.trim()} className="rounded-sm bg-brand-600 px-3 py-1 text-white disabled:opacity-50">
            Add member
          </button>
          {project.role === 'admin' && (
            <button type="button" disabled={!account.trim()} className="rounded-sm border border-gray-300 px-3 py-1 disabled:opacity-50" onClick={() => run(() => projectsApi.appointLead(project.name, account.trim()))}>
              Appoint lead
            </button>
          )}
        </form>
      )}
      <table className="min-w-full text-sm">
        <thead className="bg-gray-50 text-left text-xs text-gray-500">
          <tr>
            <th className="px-3 py-2 font-medium">Account</th>
            <th className="px-3 py-2 font-medium">Role</th>
            {manage && <th className="px-3 py-2 font-medium">Expires</th>}
            {manage && <th className="px-3 py-2 font-medium">Account state</th>}
            {manage && <th className="px-3 py-2"><span className="sr-only">Actions</span></th>}
          </tr>
        </thead>
        <tbody className="divide-y divide-gray-100">
          {members.map((m) => (
            <MemberRow key={m.account} project={project} member={m} manage={manage} run={run} />
          ))}
        </tbody>
      </table>
    </div>
  );
}

function MemberRow({ project, member: m, manage, run }: { project: Project; member: ProjectMember; manage: boolean; run: (f: () => Promise<unknown>) => void }) {
  const isAdmin = project.role === 'admin';
  const canChange = isAdmin || m.role !== 'lead';
  return (
    <tr data-testid={`member-${m.account}`}>
      <td className="px-3 py-2 font-mono text-xs">{m.account}</td>
      <td className="px-3 py-2 text-xs">{m.role}{!m.listed && ' (not listed)'}</td>
      {manage && (
        <td className={`px-3 py-2 text-xs ${within(m.expires_at, 14) ? 'text-amber-700' : ''}`}>{when(m.expires_at)}</td>
      )}
      {manage && (
        <td className="px-3 py-2 text-xs">
          {m.account_state || '—'}
          {m.provisional_expires && (
            <span className={`block ${within(m.provisional_expires, 14) ? 'text-amber-700' : 'text-gray-500'}`}>
              provisional until {when(m.provisional_expires)}
            </span>
          )}
        </td>
      )}
      {manage && (
        <td className="whitespace-nowrap px-3 py-2 text-right text-xs">
          {canChange && (
            <button
              type="button"
              className="mr-1 rounded-sm border border-gray-300 px-2 py-0.5"
              onClick={() => {
                const d = window.prompt('New expiry, in days from now', '90');
                if (d) run(() => projectsApi.setMemberExpiry(project.name, m.account, new Date(Date.now() + Number(d) * DAY_MS).toISOString()));
              }}
            >
              Set expiry
            </button>
          )}
          {m.provisional_expires && (
            <button
              type="button"
              className="mr-1 rounded-sm border border-gray-300 px-2 py-0.5"
              onClick={() => {
                const d = window.prompt('Extend provisional access by how many days from now?', '30');
                if (d) run(() => projectsApi.extendAccess(project.name, m.account, Number(d)));
              }}
            >
              Extend access
            </button>
          )}
          {isAdmin && m.role === 'lead' && (
            <button type="button" className="mr-1 rounded-sm border border-gray-300 px-2 py-0.5" onClick={() => run(() => projectsApi.removeLead(project.name, m.account))}>
              Remove lead
            </button>
          )}
          {canChange && m.listed && (
            <button type="button" className="rounded-sm border border-red-300 px-2 py-0.5 text-red-700" onClick={() => run(() => projectsApi.removeMember(project.name, m.account))}>
              Remove
            </button>
          )}
        </td>
      )}
    </tr>
  );
}

function Requests({ project, onDone, onError }: { project: string; onDone: () => void; onError: (msg: string) => void }) {
  const qc = useQueryClient();
  const reqs = useQuery({ queryKey: ['projects', project, 'requests'], queryFn: () => projectsApi.requests(project) });
  const approve = useMutation({
    mutationFn: (id: number) => projectsApi.approve(project, id),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ['projects', project, 'requests'] });
      onDone();
    },
    onError: (e) => onError((e as Error).message),
  });
  if (reqs.isLoading) return <p className="text-sm text-gray-400">Loading…</p>;
  const rows = reqs.data ?? [];
  if (rows.length === 0) return <p className="text-sm text-gray-500">No pending requests name this project.</p>;
  return (
    <ul className="space-y-2">
      {rows.map((r) => (
        <li key={r.id} className="flex items-center justify-between rounded-sm border border-gray-200 p-2 text-sm">
          <span>
            <span className="font-mono text-xs">{r.identity}</span>
            {r.display_name && <span className="text-gray-500"> ({r.display_name})</span>}
            <SignInSummary claims={r.sign_in} />
            {r.note && <span className="block whitespace-pre-wrap text-xs text-gray-600">{r.note}</span>}
            <SignInDetails claims={r.sign_in} />
          </span>
          <button
            type="button"
            disabled={approve.isPending}
            onClick={() => approve.mutate(r.id)}
            className="rounded-sm bg-brand-600 px-2 py-0.5 text-xs text-white disabled:opacity-50"
          >
            Approve for {project}
          </button>
        </li>
      ))}
    </ul>
  );
}
