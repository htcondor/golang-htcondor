'use client';

// Users: the access point's accounts and the requests for one. Users and
// Generic accounts are the schedd's owner records and the generic OS
// account pool (HTTP_API_ACCOUNT_DIRECTORY = records); Requests are the
// access requests, approved on whichever directory the server writes to.

import { useMemo, useState } from 'react';
import Link from 'next/link';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { api, ApiError } from '@/lib/api';
import { usersApi, type UserRow } from '@/lib/adminUsers';
import { placementAdmin } from '@/lib/placementAdmin';
import { CountBadge } from '@/components/CountBadge';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { SortableHeader, useSortState, useSortedRows } from '@/components/SortableTable';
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

type UserSortKey = 'name' | 'os_user' | 'identities' | 'state' | 'created';

const USER_COLUMNS: { key: UserSortKey; label: string }[] = [
  { key: 'name', label: 'Account' },
  { key: 'os_user', label: 'OS account' },
  { key: 'identities', label: 'Sign-in identities' },
  { key: 'state', label: 'State' },
  { key: 'created', label: 'Created' },
];

function userSortValue(r: UserRow, key: UserSortKey): string | Date | undefined {
  switch (key) {
    case 'name':
      return r.name;
    case 'os_user':
      return r.os_user;
    case 'identities':
      return (r.identities ?? []).join(', ');
    case 'state':
      return r.enabled ? 'enabled' : 'disabled';
    case 'created':
      return r.created_at ? new Date(r.created_at) : undefined;
  }
}

// The confirmation open on the Users tab.
type UserConfirm = { kind: 'suspend' | 'retire'; row: UserRow } | null;

function UsersTab() {
  const qc = useQueryClient();
  const users = useQuery({ queryKey: ['admin', 'users'], queryFn: usersApi.list, retry: false });
  const [search, setSearch] = useState('');
  const [error, setError] = useState<string | null>(null);
  const [editing, setEditing] = useState<string | null>(null);
  const [confirm, setConfirm] = useState<UserConfirm>(null);
  const [reason, setReason] = useState('');
  const [sort, setSort] = useSortState<UserSortKey>('name', 'asc');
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
  const sorted = useSortedRows(rows, sort, userSortValue);
  const closeConfirm = () => {
    setConfirm(null);
    setReason('');
  };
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
            {USER_COLUMNS.map((c) => (
              <SortableHeader key={c.key} label={c.label} sortKey={c.key} sort={sort} onSort={setSort} className="text-left font-medium" />
            ))}
            <th className="px-3 py-2">
              <span className="sr-only">Actions</span>
            </th>
          </tr>
        </thead>
        <tbody className="divide-y divide-gray-100">
          {sorted.map((r) => (
            <UserLine
              key={r.name}
              row={r}
              onSuspend={() => setConfirm({ kind: 'suspend', row: r })}
              onUnsuspend={() => act.mutate(() => usersApi.setSuspended(r.name, false))}
              onRetire={() => setConfirm({ kind: 'retire', row: r })}
              onEdit={() => setEditing(r.name)}
            />
          ))}
        </tbody>
      </table>
      {editing && (
        <EditAccount account={editing} onClose={() => setEditing(null)} onSaved={() => void qc.invalidateQueries({ queryKey: ['admin'] })} />
      )}
      {confirm?.kind === 'suspend' && (
        <ConfirmDialog
          title={`Suspend ${confirm.row.name}`}
          confirmLabel="Suspend"
          pending={act.isPending}
          onClose={closeConfirm}
          onConfirm={() => {
            const name = confirm.row.name;
            const r = reason.trim();
            act.mutate(() => usersApi.setSuspended(name, true, r || undefined));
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
      {confirm?.kind === 'retire' && (
        <ConfirmDialog
          title={`Retire ${confirm.row.name}`}
          confirmLabel="Retire"
          pending={act.isPending}
          onClose={closeConfirm}
          onConfirm={() => {
            const name = confirm.row.name;
            act.mutate(() => usersApi.retire(name));
            closeConfirm();
          }}
        >
          <p>The account&apos;s record is deleted.</p>
          {confirm.row.generic && (
            <p>
              Its generic account <span className="font-mono">{confirm.row.os_user}</span> goes into quarantine.
            </p>
          )}
        </ConfirmDialog>
      )}
    </div>
  );
}

function UserLine({
  row: r,
  onSuspend,
  onUnsuspend,
  onRetire,
  onEdit,
}: {
  row: UserRow;
  onSuspend: () => void;
  onUnsuspend: () => void;
  onRetire: () => void;
  onEdit: () => void;
}) {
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
        <button type="button" className="mr-1 rounded-sm border border-gray-300 px-2 py-0.5" onClick={r.enabled ? onSuspend : onUnsuspend}>
          {r.enabled ? 'Suspend' : 'Unsuspend'}
        </button>
        <button type="button" className="rounded-sm border border-red-300 px-2 py-0.5 text-red-700" onClick={onRetire}>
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
  if (state.error instanceof ApiError && state.error.status === 503) {
    return (
      <div className="space-y-1 text-sm" data-testid="generic-not-set-up">
        <p className="text-gray-700">Generic accounts are not set up on this access point.</p>
        <p className="text-gray-500">
          An administrator sets up the pool in the server&apos;s configuration; see{' '}
          <Link href="/docs/operator/accounts#generic-accounts" className="text-brand-700 hover:underline">
            Generic accounts
          </Link>
          .
        </p>
      </div>
    );
  }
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
