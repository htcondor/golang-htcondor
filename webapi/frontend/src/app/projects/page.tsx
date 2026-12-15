'use client';

// Projects: the schedd's project records, with their members, leads and
// the access requests naming them. Administrators see every project,
// leads the projects they lead, members theirs (read-only). What each may
// do is decided by the server at every action; this page only offers it.
//
// Click a row to open the project in place, under its row, the way the
// jobs page opens a batch.

import { Fragment, useMemo, useState } from 'react';
import Link from 'next/link';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  type Project,
  type ProjectMember,
  type ProjectRequest,
  type UsageCounts,
  projectJobsConstraint,
  projectsApi,
  within,
} from '@/lib/projects';
import { jobsDrilldown } from '@/lib/drilldown';
import { SortableHeader, useSortState, useSortedRows } from '@/components/SortableTable';
import { DisclosureCaret } from '@/components/DisclosureCaret';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { ProjectRequestQueue } from '@/components/ProjectRequestQueue';
import { SignInDetails, SignInSummary } from '@/components/SignInDetails';
import { JoinBadge } from '@/components/JoinBadge';
import { ProjectInviteDialog } from '@/components/ProjectInviteDialog';
import { invitableProjectName } from '@/lib/projectInvite';

const DAY_MS = 24 * 60 * 60 * 1000;

function when(iso?: string): string {
  return iso ? new Date(iso).toLocaleDateString() : '—';
}

type ProjectSortKey = 'name' | 'description' | 'members' | 'requests' | 'leads' | 'state' | 'running' | 'idle' | 'held';

const COLUMNS: { key: ProjectSortKey; label: string; numeric?: boolean }[] = [
  { key: 'name', label: 'Name' },
  { key: 'description', label: 'Description' },
  { key: 'members', label: 'Members', numeric: true },
  { key: 'requests', label: 'Requests', numeric: true },
  { key: 'leads', label: 'Leads' },
  { key: 'state', label: 'State' },
  { key: 'running', label: 'Running', numeric: true },
  { key: 'idle', label: 'Idle', numeric: true },
  { key: 'held', label: 'Held', numeric: true },
];

function sortValue(p: Project, key: ProjectSortKey): string | number | undefined {
  switch (key) {
    case 'name':
      return p.name;
    case 'description':
      return p.description;
    case 'members':
      return p.members;
    case 'requests':
      return p.pending_requests ?? 0;
    case 'leads':
      return p.leads.join(', ');
    case 'state':
      return p.enabled ? 'enabled' : 'disabled';
    case 'running':
      return p.running;
    case 'idle':
      return p.idle;
    case 'held':
      return p.held ?? 0;
  }
}

export default function ProjectsPage() {
  const list = useQuery({ queryKey: ['projects'], queryFn: projectsApi.list, retry: false });
  const [search, setSearch] = useState('');
  const [open, setOpen] = useState<string | null>(null);
  const [filter, setFilter] = useState<'all' | 'enabled' | 'disabled' | 'expiring' | 'requests'>('all');
  const [sort, setSort] = useSortState<ProjectSortKey>('name', 'asc');
  const rows = useMemo(() => {
    const q = search.trim().toLowerCase();
    return (list.data?.projects ?? []).filter((p) => {
      if (filter === 'enabled' && !p.enabled) return false;
      if (filter === 'disabled' && p.enabled) return false;
      if (filter === 'expiring' && p.expiring === 0) return false;
      if (filter === 'requests' && !p.pending_requests) return false;
      if (!q) return true;
      return (
        p.name.toLowerCase().includes(q) ||
        (p.description ?? '').toLowerCase().includes(q) ||
        p.leads.some((l) => l.toLowerCase().includes(q))
      );
    });
  }, [list.data, search, filter]);
  const sorted = useSortedRows(rows, sort, sortValue);
  // Requests are for whoever approves them: an administrator or a lead.
  const approver = !!list.data?.projects.some((p) => p.role !== 'member');
  const columns = approver ? COLUMNS : COLUMNS.filter((c) => c.key !== 'requests');

  return (
    <div className="space-y-4">
      <h1 className="text-xl font-semibold">Projects</h1>
      {list.error && <p className="text-sm text-red-600">{(list.error as Error).message}</p>}
      {list.data && <ProjectRequestQueue admin={list.data.admin} />}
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
          {approver && <option value="requests">With requests</option>}
        </select>
      </div>
      {list.data && rows.length === 0 && <p className="text-sm text-gray-500">No projects.</p>}
      {rows.length > 0 && (
        <table className="min-w-full text-sm">
          <thead className="bg-gray-50 text-left text-xs text-gray-500">
            <tr>
              <th className="w-6 px-3 py-2">
                <span className="sr-only">Open</span>
              </th>
              {columns.map((c) => (
                <SortableHeader
                  key={c.key}
                  label={c.label}
                  sortKey={c.key}
                  sort={sort}
                  onSort={setSort}
                  className={`font-medium ${c.numeric ? 'text-right' : 'text-left'}`}
                />
              ))}
            </tr>
          </thead>
          <tbody className="divide-y divide-gray-100">
            {sorted.map((p) => {
              const expanded = open === p.name;
              return (
                <Fragment key={p.name}>
                  <tr
                    className="cursor-pointer hover:bg-gray-50"
                    onClick={() => setOpen(expanded ? null : p.name)}
                    aria-expanded={expanded}
                    data-testid={`project-${p.name}`}
                  >
                    <td className="px-3 py-2 text-center text-gray-400">
                      <DisclosureCaret expanded={expanded} />
                    </td>
                    <td className="px-3 py-2 font-mono text-xs">
                      {p.name}
                      {p.invalid_name && <span className="ml-1 text-red-600">(not a valid project name)</span>}
                    </td>
                    <td className="px-3 py-2 text-xs text-gray-700">{p.description || '—'}</td>
                    <td className="px-3 py-2 text-right text-xs">
                      {p.members}
                      {p.expiring > 0 && <span className="ml-1 text-amber-700">({p.expiring} expiring)</span>}
                    </td>
                    {approver && (
                      <td className="px-3 py-2 text-right text-xs tabular-nums" data-testid={`requests-${p.name}`}>
                        {p.pending_requests ? <span className="font-semibold text-amber-700">{p.pending_requests}</span> : 0}
                      </td>
                    )}
                    <td className="px-3 py-2 text-xs">{p.leads.join(', ') || '—'}</td>
                    <td className="px-3 py-2 text-xs">
                      {p.enabled ? 'enabled' : `disabled${p.disable_reason ? `: ${p.disable_reason}` : ''}`}
                    </td>
                    <td className="px-3 py-2 text-right text-xs tabular-nums">{p.running}</td>
                    <td className="px-3 py-2 text-right text-xs tabular-nums">{p.idle}</td>
                    <td className="px-3 py-2 text-right text-xs tabular-nums">{p.held ?? 0}</td>
                  </tr>
                  {expanded && (
                    <tr>
                      <td className="bg-gray-50 px-3 py-2" />
                      <td colSpan={columns.length} className="bg-gray-50 p-0">
                        <ProjectCard name={p.name} onClose={() => setOpen(null)} />
                      </td>
                    </tr>
                  )}
                </Fragment>
              );
            })}
          </tbody>
        </table>
      )}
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

// The dialog open over the card: confirming a disable or a delete, or the
// invite link.
type CardConfirm = 'disable' | 'delete' | 'invite' | null;

function ProjectCard({ name, onClose }: { name: string; onClose: () => void }) {
  const qc = useQueryClient();
  const detail = useQuery({ queryKey: ['projects', name], queryFn: () => projectsApi.get(name) });
  const [tab, setTab] = useState<DetailTab>('members');
  const [error, setError] = useState<string | null>(null);
  const [editing, setEditing] = useState(false);
  const [description, setDescription] = useState('');
  const [confirm, setConfirm] = useState<CardConfirm>(null);
  const [reason, setReason] = useState('');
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
  const closeConfirm = () => {
    setConfirm(null);
    setReason('');
  };
  return (
    <section aria-label={`Project ${name}`} className="space-y-3 p-4">
      <div className="flex items-start justify-between gap-4">
        <div className="min-w-0 space-y-1">
          {p && !editing && <p className="text-sm text-gray-700">{p.description || 'No description.'}</p>}
          {p && editing && (
            <form
              className="flex flex-wrap items-center gap-2"
              onSubmit={(e) => {
                e.preventDefault();
                run.mutate(() => projectsApi.update(name, { description }).then(() => setEditing(false)));
              }}
            >
              <input
                aria-label="Project description"
                autoFocus
                className="w-96 max-w-full rounded-sm border border-gray-300 px-2 py-1 text-sm"
                value={description}
                onChange={(e) => setDescription(e.target.value)}
              />
              <button type="submit" disabled={run.isPending} className="rounded-sm bg-brand-600 px-3 py-1 text-sm text-white disabled:opacity-50">
                Save
              </button>
              <button type="button" className="rounded-sm border border-gray-300 px-3 py-1 text-sm" onClick={() => setEditing(false)}>
                Cancel
              </button>
            </form>
          )}
          {p?.created_by && (
            <p className="text-xs text-gray-500" data-testid="project-created">
              Created {p.created_at ? new Date(p.created_at).toLocaleString() : ''} by {p.created_by}
            </p>
          )}
          <p className="text-sm">
            <Link href={jobsDrilldown(projectJobsConstraint(name), `jobs in project ${name}`)} className="text-brand-700 hover:underline">
              View jobs
            </Link>
          </p>
        </div>
        <button type="button" onClick={onClose} className="shrink-0 text-sm text-gray-500 hover:text-gray-800">
          Close
        </button>
      </div>
      {p && <UsageSummary project={p} />}
      {error && (
        <p role="alert" className="rounded-sm border border-red-200 bg-red-50 p-2 text-xs text-red-700">
          {error}
        </p>
      )}
      {p && manage && (
        <div className="flex flex-wrap gap-2 text-sm">
          {!editing && (
            <button
              type="button"
              className="rounded-sm border border-gray-300 bg-white px-2 py-0.5"
              onClick={() => {
                setDescription(p.description ?? '');
                setEditing(true);
              }}
            >
              Edit description
            </button>
          )}
          {invitableProjectName(name) && (
            <button type="button" className="rounded-sm border border-gray-300 bg-white px-2 py-0.5" onClick={() => setConfirm('invite')}>
              Invite link
            </button>
          )}
          {p.role === 'admin' && (
            <>
              <button
                type="button"
                className="rounded-sm border border-gray-300 bg-white px-2 py-0.5"
                onClick={() => (p.enabled ? setConfirm('disable') : run.mutate(() => projectsApi.update(name, { enabled: true })))}
              >
                {p.enabled ? 'Disable' : 'Enable'}
              </button>
              <button type="button" className="rounded-sm border border-red-300 bg-white px-2 py-0.5 text-red-700" onClick={() => setConfirm('delete')}>
                Delete
              </button>
            </>
          )}
        </div>
      )}
      {confirm === 'disable' && (
        <ConfirmDialog
          title={`Disable project ${name}`}
          confirmLabel="Disable"
          pending={run.isPending}
          onClose={closeConfirm}
          onConfirm={() => {
            const r = reason.trim();
            run.mutate(() => projectsApi.update(name, r ? { enabled: false, disable_reason: r } : { enabled: false }));
            closeConfirm();
          }}
        >
          <label className="block text-xs text-gray-600">
            Reason (optional)
            <input
              aria-label="Reason"
              className="mt-1 w-full rounded-sm border border-gray-300 px-2 py-1 text-sm"
              value={reason}
              onChange={(e) => setReason(e.target.value)}
            />
          </label>
        </ConfirmDialog>
      )}
      {confirm === 'invite' && <ProjectInviteDialog project={name} onClose={closeConfirm} />}
      {confirm === 'delete' && (
        <ConfirmDialog
          title={`Delete project ${name}`}
          confirmLabel="Delete"
          pending={run.isPending}
          onClose={closeConfirm}
          onConfirm={() => {
            run.mutate(() => projectsApi.remove(name).then(onClose));
            closeConfirm();
          }}
        >
          <p>The project and its member list are deleted. If jobs still name it, it is disabled instead.</p>
        </ConfirmDialog>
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

function hours(seconds: number): string {
  const h = seconds / 3600;
  return h >= 10 ? Math.round(h).toLocaleString() : h.toFixed(1);
}

const USAGE_ROWS: { key: keyof UsageCounts; label: string; ifNonZero?: boolean }[] = [
  { key: 'slot_seconds', label: 'Slot hours' },
  { key: 'launched', label: 'Jobs started' },
  { key: 'held', label: 'Jobs held' },
  { key: 'failed_to_start', label: 'Failed to start', ifNonZero: true },
  { key: 'requeued', label: 'Requeued', ifNonZero: true },
];

function usageValue(c: UsageCounts, key: keyof UsageCounts): string {
  return key === 'slot_seconds' ? hours(c.slot_seconds) : c[key].toLocaleString();
}

// UsageSummary is the project's jobs now and the schedd's usage counters.
function UsageSummary({ project: p }: { project: Project }) {
  const u = p.usage;
  const past = !!u && u.days > 0;
  return (
    <div className="space-y-2 text-sm" data-testid="project-usage">
      <p className="text-gray-700">
        {p.running} running, {p.idle} idle, {p.held ?? 0} held
      </p>
      {!u ? (
        <p className="text-xs text-gray-500">No recent usage.</p>
      ) : (
        <table className="text-xs">
          <thead className="text-left text-gray-500">
            <tr>
              <th className="py-1 pr-4 font-medium">
                <span className="sr-only">Usage</span>
              </th>
              <th className="py-1 pr-4 text-right font-medium">Last 24 hours</th>
              {past && (
                <th className="py-1 pr-4 text-right font-medium">
                  Previous {u.days} {u.days === 1 ? 'day' : 'days'}
                </th>
              )}
            </tr>
          </thead>
          <tbody>
            {USAGE_ROWS.filter((r) => !r.ifNonZero || u.last_day[r.key] > 0 || (past && u.past_days[r.key] > 0)).map((r) => (
              <tr key={r.key}>
                <th scope="row" className="py-0.5 pr-4 text-left font-normal text-gray-600">
                  {r.label}
                </th>
                <td className="py-0.5 pr-4 text-right tabular-nums">{usageValue(u.last_day, r.key)}</td>
                {past && <td className="py-0.5 pr-4 text-right tabular-nums">{usageValue(u.past_days, r.key)}</td>}
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </div>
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
            <button type="button" disabled={!account.trim()} className="rounded-sm border border-gray-300 bg-white px-3 py-1 disabled:opacity-50" onClick={() => run(() => projectsApi.appointLead(project.name, account.trim()))}>
              Appoint lead
            </button>
          )}
        </form>
      )}
      <table className="min-w-full bg-white text-sm">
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

// The member action that takes a number of days, open in the row.
type DaysAction = { kind: 'expiry' | 'extend'; days: string } | null;

function MemberRow({ project, member: m, manage, run }: { project: Project; member: ProjectMember; manage: boolean; run: (f: () => Promise<unknown>) => void }) {
  const isAdmin = project.role === 'admin';
  const canChange = isAdmin || m.role !== 'lead';
  const [action, setAction] = useState<DaysAction>(null);
  const submit = () => {
    if (!action) return;
    const d = Number(action.days);
    if (!Number.isFinite(d) || d <= 0) return;
    if (action.kind === 'expiry') {
      run(() => projectsApi.setMemberExpiry(project.name, m.account, new Date(Date.now() + d * DAY_MS).toISOString()));
    } else {
      run(() => projectsApi.extendAccess(project.name, m.account, d));
    }
    setAction(null);
  };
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
          {action ? (
            <form
              className="inline-flex items-center gap-1"
              onSubmit={(e) => {
                e.preventDefault();
                submit();
              }}
            >
              <label className="text-gray-600">
                {action.kind === 'expiry' ? 'Expires in days' : 'Extend by days'}
                <input
                  aria-label={action.kind === 'expiry' ? 'Expires in days' : 'Extend by days'}
                  type="number"
                  min={1}
                  autoFocus
                  className="ml-1 w-16 rounded-sm border border-gray-300 px-1 py-0.5"
                  value={action.days}
                  onChange={(e) => setAction({ ...action, days: e.target.value })}
                />
              </label>
              <button type="submit" disabled={!(Number(action.days) > 0)} className="rounded-sm bg-brand-600 px-2 py-0.5 text-white disabled:opacity-50">
                Save
              </button>
              <button type="button" className="rounded-sm border border-gray-300 px-2 py-0.5" onClick={() => setAction(null)}>
                Cancel
              </button>
            </form>
          ) : (
            <>
              {canChange && (
                <button type="button" className="mr-1 rounded-sm border border-gray-300 px-2 py-0.5" onClick={() => setAction({ kind: 'expiry', days: '90' })}>
                  Set expiry
                </button>
              )}
              {m.provisional_expires && (
                <button type="button" className="mr-1 rounded-sm border border-gray-300 px-2 py-0.5" onClick={() => setAction({ kind: 'extend', days: '30' })}>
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
            </>
          )}
        </td>
      )}
    </tr>
  );
}

function Requests({ project, onDone, onError }: { project: string; onDone: () => void; onError: (msg: string) => void }) {
  const qc = useQueryClient();
  const reqs = useQuery({ queryKey: ['projects', project, 'requests'], queryFn: () => projectsApi.requests(project) });
  const [denying, setDenying] = useState<ProjectRequest | null>(null);
  const [reason, setReason] = useState('');
  const refresh = () => {
    void qc.invalidateQueries({ queryKey: ['projects', project, 'requests'] });
    onDone();
  };
  const approve = useMutation({
    mutationFn: (id: number) => projectsApi.approve(project, id),
    onSuccess: refresh,
    onError: (e) => onError((e as Error).message),
  });
  const deny = useMutation({
    mutationFn: (id: number) => projectsApi.deny(project, id, reason.trim()),
    onSuccess: () => {
      setDenying(null);
      setReason('');
      refresh();
    },
  });
  if (reqs.isLoading) return <p className="text-sm text-gray-400">Loading…</p>;
  const rows = reqs.data ?? [];
  if (rows.length === 0) return <p className="text-sm text-gray-500">No pending requests name this project.</p>;
  return (
    <>
      <ul className="space-y-2">
        {rows.map((r) => {
          const join = r.kind === 'join';
          return (
            <li
              key={r.id}
              data-testid={`project-request-${r.id}`}
              className="flex items-center justify-between rounded-sm border border-gray-200 bg-white p-2 text-sm"
            >
              <span>
                <span className="font-mono text-xs">{join ? r.account : r.identity}</span>
                {r.display_name && <span className="text-gray-500"> ({r.display_name})</span>}
                {join && <JoinBadge />}
                <SignInSummary claims={r.sign_in} />
                {r.note && <span className="block whitespace-pre-wrap text-xs text-gray-600">{r.note}</span>}
                <SignInDetails claims={r.sign_in} />
              </span>
              <span className="flex shrink-0 gap-1">
                <button
                  type="button"
                  disabled={approve.isPending}
                  onClick={() => approve.mutate(r.id)}
                  className="rounded-sm bg-brand-600 px-2 py-0.5 text-xs text-white disabled:opacity-50"
                >
                  {join ? 'Approve' : `Approve for ${project}`}
                </button>
                {join && (
                  <button
                    type="button"
                    onClick={() => setDenying(r)}
                    className="rounded-sm border border-gray-300 px-2 py-0.5 text-xs text-gray-700 hover:bg-red-50 hover:text-red-700"
                  >
                    Deny
                  </button>
                )}
              </span>
            </li>
          );
        })}
      </ul>
      {denying && (
        <ConfirmDialog
          title={`Deny ${denying.account} joining ${project}`}
          confirmLabel="Deny"
          pending={deny.isPending}
          error={(deny.error as Error | null)?.message}
          onClose={() => {
            setDenying(null);
            deny.reset();
          }}
          onConfirm={() => deny.mutate(denying.id)}
        >
          <label className="block">
            Reason (shown to the requester)
            <textarea
              className="mt-1 w-full rounded-sm border border-gray-300 px-2 py-1"
              rows={2}
              maxLength={2048}
              required
              value={reason}
              onChange={(e) => setReason(e.target.value)}
            />
          </label>
        </ConfirmDialog>
      )}
    </>
  );
}
