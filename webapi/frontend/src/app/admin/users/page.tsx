'use client';

// Users: the access point's accounts and the requests for one. Users and
// Generic accounts are the schedd's owner records and the generic OS
// account pool (HTTP_API_ACCOUNT_DIRECTORY = records); Requests are the
// access requests, approved on whichever directory the server writes to.

import { useMemo, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { api } from '@/lib/api';
import { usersApi, type UserRow } from '@/lib/adminUsers';
import { placementAdmin } from '@/lib/placementAdmin';
import { CountBadge } from '@/components/CountBadge';
import { Requests } from '../placement/Requests';
import { EditAccount } from './EditAccount';

type Tab = 'users' | 'requests' | 'generic';

export default function UsersPage() {
  const session = useQuery({ queryKey: ['session'], queryFn: api.auth.me });
  const onRecords = session.data?.account_directory === 'records';
  const [tab, setTab] = useState<Tab>('requests');
  const shown: Tab = onRecords ? tab : 'requests';
  const pending = useQuery({ queryKey: ['placement', 'requests', 'count'], queryFn: placementAdmin.pendingRequests, retry: false });
  const tabs: { value: Tab; label: string }[] = onRecords
    ? [
        { value: 'users', label: 'Users' },
        { value: 'requests', label: 'Requests' },
        { value: 'generic', label: 'Generic accounts' },
      ]
    : [{ value: 'requests', label: 'Requests' }];
  return (
    <div className="space-y-4">
      <h1 className="text-xl font-semibold">Users</h1>
      {!onRecords && session.data && (
        <p className="text-sm text-gray-600">
          Accounts live in the placementd&apos;s directory; manage them on the Placement tokens page.
        </p>
      )}
      <div role="tablist" aria-label="Users sections" className="inline-flex overflow-hidden rounded-sm border border-gray-300 text-sm">
        {tabs.map((t) => (
          <button
            key={t.value}
            type="button"
            role="tab"
            aria-selected={shown === t.value}
            onClick={() => setTab(t.value)}
            className={`px-3 py-1.5 ${shown === t.value ? 'bg-brand-600 text-white' : 'bg-white text-gray-600 hover:bg-gray-50'}`}
          >
            {t.label}
            {t.value === 'requests' && <CountBadge count={pending.data} label="pending access requests" />}
          </button>
        ))}
      </div>
      {shown === 'users' && <UsersTab />}
      {shown === 'requests' && <Requests />}
      {shown === 'generic' && <GenericTab />}
    </div>
  );
}

function UsersTab() {
  const qc = useQueryClient();
  const users = useQuery({ queryKey: ['admin', 'users'], queryFn: usersApi.list, retry: false });
  const [search, setSearch] = useState('');
  const [error, setError] = useState<string | null>(null);
  const [editing, setEditing] = useState<string | null>(null);
  const act = useMutation({
    mutationFn: (f: () => Promise<unknown>) => f(),
    onSuccess: () => {
      setError(null);
      void qc.invalidateQueries({ queryKey: ['admin'] });
    },
    onError: (e) => setError((e as Error).message),
  });
  const rows = useMemo(() => {
    const q = search.trim().toLowerCase();
    return (users.data ?? []).filter(
      (r) =>
        !q ||
        r.name.toLowerCase().includes(q) ||
        (r.os_user ?? '').toLowerCase().includes(q) ||
        (r.identities ?? []).some((i) => i.toLowerCase().includes(q)),
    );
  }, [users.data, search]);
  if (users.error) return <p className="text-sm text-red-600">{(users.error as Error).message}</p>;
  return (
    <div className="space-y-2">
      <input
        aria-label="Search users"
        placeholder="Search by account, OS account or identity"
        className="w-80 rounded-sm border border-gray-300 px-2 py-1 text-sm"
        value={search}
        onChange={(e) => setSearch(e.target.value)}
      />
      {error && (
        <p role="alert" className="rounded-sm border border-red-200 bg-red-50 p-2 text-xs text-red-700">
          {error}
        </p>
      )}
      <table className="min-w-full text-sm">
        <thead className="bg-gray-50 text-left text-xs text-gray-500">
          <tr>
            <th className="px-3 py-2 font-medium">Account</th>
            <th className="px-3 py-2 font-medium">OS account</th>
            <th className="px-3 py-2 font-medium">Sign-in identities</th>
            <th className="px-3 py-2 font-medium">State</th>
            <th className="px-3 py-2 font-medium">Created</th>
            <th className="px-3 py-2">
              <span className="sr-only">Actions</span>
            </th>
          </tr>
        </thead>
        <tbody className="divide-y divide-gray-100">
          {rows.map((r) => (
            <UserLine key={r.name} row={r} act={(f) => act.mutate(f)} onEdit={() => setEditing(r.name)} />
          ))}
        </tbody>
      </table>
      {editing && (
        <EditAccount account={editing} onClose={() => setEditing(null)} onSaved={() => void qc.invalidateQueries({ queryKey: ['admin'] })} />
      )}
    </div>
  );
}

function UserLine({ row: r, act, onEdit }: { row: UserRow; act: (f: () => Promise<unknown>) => void; onEdit: () => void }) {
  return (
    <tr data-testid={`user-${r.name}`}>
      <td className="px-3 py-2 font-mono text-xs">{r.name}</td>
      <td className="px-3 py-2 font-mono text-xs">
        {r.os_user || '—'}
        {r.generic && <span className="ml-1 font-sans text-gray-500">(generic)</span>}
      </td>
      <td className="px-3 py-2 text-xs">{(r.identities ?? []).join(', ') || '—'}</td>
      <td className="px-3 py-2 text-xs">
        {r.enabled ? 'enabled' : `disabled${r.disable_reason ? `: ${r.disable_reason}` : ''}`}
        {r.provisional_expires && (
          <span className="block text-gray-500">provisional until {new Date(r.provisional_expires).toLocaleDateString()}</span>
        )}
      </td>
      <td className="px-3 py-2 text-xs text-gray-600" data-testid={`user-created-${r.name}`}>
        {r.created_by ? (
          <>
            {r.created_at && new Date(r.created_at).toLocaleDateString()} by {r.created_by}
            {r.approved_by && <span className="block text-gray-500">approved by {r.approved_by}</span>}
          </>
        ) : (
          '—'
        )}
      </td>
      <td className="whitespace-nowrap px-3 py-2 text-right text-xs">
        <button type="button" className="mr-1 rounded-sm border border-gray-300 px-2 py-0.5" onClick={onEdit}>
          Edit
        </button>
        <button
          type="button"
          className="mr-1 rounded-sm border border-gray-300 px-2 py-0.5"
          onClick={() => act(() => usersApi.setSuspended(r.name, r.enabled))}
        >
          {r.enabled ? 'Suspend' : 'Unsuspend'}
        </button>
        <button
          type="button"
          className="rounded-sm border border-red-300 px-2 py-0.5 text-red-700"
          onClick={() => {
            if (
              window.confirm(
                `Retire ${r.name}? Its record is deleted${r.generic ? ' and its generic account goes into quarantine' : ''}.`,
              )
            )
              act(() => usersApi.retire(r.name));
          }}
        >
          Retire
        </button>
      </td>
    </tr>
  );
}

function GenericTab() {
  const qc = useQueryClient();
  const state = useQuery({ queryKey: ['admin', 'generic'], queryFn: usersApi.genericAccounts, retry: false });
  const clean = useMutation({
    mutationFn: (osUser: string) => usersApi.markCleaned(osUser),
    onSuccess: () => void qc.invalidateQueries({ queryKey: ['admin', 'generic'] }),
  });
  if (state.error) return <p className="text-sm text-red-600">{(state.error as Error).message}</p>;
  if (!state.data) return <p className="text-sm text-gray-400">Loading…</p>;
  const { pool, quarantine } = state.data;
  return (
    <div className="space-y-3 text-sm">
      <p>
        {pool.free} of {pool.size} generic accounts are free; {pool.quarantined} are in quarantine.
        {pool.overlap ? ` ${pool.overlap} names are left out because the schedd's AP_GENERIC_OS_USERS holds them.` : ''}
      </p>
      {quarantine.length > 0 && (
        <table className="min-w-full text-sm">
          <thead className="bg-gray-50 text-left text-xs text-gray-500">
            <tr>
              <th className="px-3 py-2 font-medium">Generic account</th>
              <th className="px-3 py-2 font-medium">Last held by</th>
              <th className="px-3 py-2 font-medium">Retired</th>
              <th className="px-3 py-2">
                <span className="sr-only">Actions</span>
              </th>
            </tr>
          </thead>
          <tbody className="divide-y divide-gray-100">
            {quarantine.map((q) => (
              <tr key={q.os_user}>
                <td className="px-3 py-2 font-mono text-xs">{q.os_user}</td>
                <td className="px-3 py-2 font-mono text-xs">{q.account}</td>
                <td className="px-3 py-2 text-xs">
                  {new Date(q.retired_at).toLocaleDateString()}
                  {q.retired_by && ` by ${q.retired_by}`}
                </td>
                <td className="px-3 py-2 text-right text-xs">
                  <button type="button" className="rounded-sm border border-gray-300 px-2 py-0.5" onClick={() => clean.mutate(q.os_user)}>
                    Mark cleaned
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </div>
  );
}
