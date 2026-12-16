'use client';

// Requests: access requests from people who signed in with an identity the
// placementd does not map. Approve opens the Onboard user form, pre-filled
// from the request; Deny takes a reason, which the requester sees. Among
// them are requests by existing accounts to join a project, which Approve
// adds to it. On the records, pending access requests can also be
// selected and approved together.

import { useEffect, useMemo, useRef, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  type AccessRequest,
  type AccessRequestStatus,
  type DirAccount,
  type DirAuthorization,
  type DirProject,
  type EditResponse,
  PlacementAdminError,
  placementAdmin,
} from '@/lib/placementAdmin';
import { EmailText, SignInDetails, SignInSummary } from '@/components/SignInDetails';
import { JoinBadge } from '@/components/JoinBadge';
import { ScrollableTable } from '@/components/SortableTable';
import { OnboardWizard, type OnboardInput } from './OnboardWizard';
import { EditRequestForm } from './EditRequestForm';
import { RecordsApproveForm } from './RecordsApproveForm';
import { BulkApproveForm, bulkBlocker } from './BulkApproveForm';
import { ProjectChips, ProposedAccount, RequestHistory, useProjectNames } from './RequestDetails';
import { Field, Modal, formatWhen, inputClass } from './directoryShared';

type Filter = AccessRequestStatus | 'all';

const FILTERS: { value: Filter; label: string }[] = [
  { value: 'pending', label: 'Pending' },
  { value: 'approved', label: 'Approved' },
  { value: 'denied', label: 'Denied' },
  { value: 'withdrawn', label: 'Withdrawn' },
  { value: 'all', label: 'All' },
];

// The authorizations an approval starts with, when the directory has them.
const DEFAULT_AUTHORIZATIONS = ['READ', 'WRITE'];

const STATUS_CLASS: Record<AccessRequestStatus, string> = {
  pending: 'bg-amber-100 text-amber-800',
  approving: 'bg-sky-100 text-sky-800',
  approved: 'bg-emerald-100 text-emerald-800',
  denied: 'bg-red-100 text-red-800',
  withdrawn: 'bg-gray-200 text-gray-700',
};

// approvalStart is the Onboard user form's starting values for req: its
// identity and name, the account an administrator chose in an edit or else
// the suggested one, the request's projects that are in the directory (in
// the directory's spelling), and READ and WRITE. unknownProjects are the
// request's ones the directory does not have.
export function approvalStart(
  req: AccessRequest,
  directoryProjects: string[],
  authorizations: DirAuthorization[],
): { initial: OnboardInput; unknownProjects: string[] } {
  const byLower = new Map(directoryProjects.map((p) => [p.toLowerCase(), p]));
  const projects: string[] = [];
  const unknownProjects: string[] = [];
  for (const p of req.projects) {
    const found = byLower.get(p.toLowerCase());
    if (found) {
      if (!projects.includes(found)) projects.push(found);
    } else {
      unknownProjects.push(p);
    }
  }
  const authz = DEFAULT_AUTHORIZATIONS.flatMap((want) => {
    const a = authorizations.find((x) => x.name.toUpperCase() === want);
    return a ? [a.name] : [];
  });
  return {
    initial: {
      identity: req.identity,
      displayName: req.display_name ?? '',
      account: req.current?.account || (req.suggested_account ?? ''),
      expiresAt: null,
      authorizations: authz,
      projects,
      defaultProject: byLower.get((req.current?.default_project ?? '').toLowerCase()) ?? projects[0] ?? '',
    },
    unknownProjects,
  };
}

export function Requests() {
  const qc = useQueryClient();
  const [filter, setFilter] = useState<Filter>('pending');
  const [approving, setApproving] = useState<AccessRequest | null>(null);
  const [denying, setDenying] = useState<AccessRequest | null>(null);
  const [editing, setEditing] = useState<AccessRequest | null>(null);
  const [notice, setNotice] = useState<{ tone: 'ok' | 'error'; text: string } | null>(null);
  const [selected, setSelected] = useState<Set<number>>(() => new Set());
  // The rows a bulk approval was opened with, kept while the list refreshes.
  const [bulk, setBulk] = useState<AccessRequest[] | null>(null);

  const requests = useQuery({
    queryKey: ['placement', 'requests', filter],
    queryFn: () => placementAdmin.requests(filter),
  });
  const canApprove = requests.data?.can_approve === true;
  // Approvals on the records need none of the placementd's pick lists.
  const onRecords = requests.data?.directory === 'records';
  const needLists = canApprove && !onRecords;

  // The directory's pick lists, for the approval form.
  const authz = useQuery({
    queryKey: ['placement', 'directory', 'authorizations', ''],
    queryFn: () => placementAdmin.list('authorizations'),
    enabled: needLists,
  });
  const projects = useQuery({
    queryKey: ['placement', 'directory', 'projects', ''],
    queryFn: () => placementAdmin.list('projects'),
    enabled: needLists,
  });
  const accounts = useQuery({
    queryKey: ['placement', 'directory', 'accounts', ''],
    queryFn: () => placementAdmin.list('accounts'),
    enabled: needLists,
  });
  const authzList = useMemo(() => (authz.data ?? []) as DirAuthorization[], [authz.data]);
  const projectNames = useMemo(() => ((projects.data ?? []) as DirProject[]).map((p) => p.name), [projects.data]);
  const accountList = useMemo(() => (accounts.data ?? []) as DirAccount[], [accounts.data]);
  const formReady = onRecords || (authz.isSuccess && projects.isSuccess && accounts.isSuccess);
  // The projects that exist, to mark requested ones that do not.
  const recordProjects = useProjectNames(onRecords);
  const knownProjects = useMemo(
    () => (onRecords ? recordProjects : projects.isSuccess ? new Set(projectNames.map((p) => p.toLowerCase())) : null),
    [onRecords, recordProjects, projects.isSuccess, projectNames],
  );

  const done = (text: string) => {
    setNotice({ tone: 'ok', text });
    setApproving(null);
    setDenying(null);
    setEditing(null);
    void qc.invalidateQueries({ queryKey: ['placement'] });
  };

  const resolve = useMutation({
    mutationFn: (id: number) => placementAdmin.resolveRequest(id),
    onSuccess: () => done('Request marked resolved.'),
    onError: (err) => {
      setApproving(null);
      setNotice({ tone: 'error', text: (err as Error).message });
    },
  });

  const approveJoin = useMutation({
    mutationFn: (id: number) => placementAdmin.approveJoin(id),
    onSuccess: () => done('Request approved.'),
    onError: (err) => setNotice({ tone: 'error', text: (err as Error).message }),
  });

  const rows = requests.data?.requests ?? [];
  const showProposed = rows.some((r) => r.proposed);
  // Selecting for a bulk approval: on the records, among pending rows
  // that can be approved as they stand.
  const selectable = onRecords && canApprove ? rows.filter((r) => bulkBlocker(r) === null) : [];
  const showSelect = selectable.length > 0;
  const selectedRows = selectable.filter((r) => selected.has(r.id));
  const toggle = (id: number, on: boolean) =>
    setSelected((prev) => {
      const next = new Set(prev);
      if (on) next.add(id);
      else next.delete(id);
      return next;
    });

  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div role="tablist" aria-label="Request status" className="inline-flex overflow-hidden rounded-sm border border-gray-300 text-sm">
          {FILTERS.map((f) => (
            <button
              key={f.value}
              type="button"
              role="tab"
              aria-selected={filter === f.value}
              onClick={() => {
                setFilter(f.value);
                setNotice(null);
                setSelected(new Set());
              }}
              className={`px-3 py-1.5 ${filter === f.value ? 'bg-brand-600 text-white' : 'bg-white text-gray-600 hover:bg-gray-50'}`}
            >
              {f.label}
            </button>
          ))}
        </div>
        {showSelect && (
          <button
            type="button"
            disabled={selectedRows.length === 0}
            onClick={() => {
              setNotice(null);
              setBulk(selectedRows);
            }}
            className="rounded-sm bg-brand-600 px-3 py-1.5 text-sm font-medium text-white hover:bg-brand-700 disabled:opacity-50"
          >
            Approve selected ({selectedRows.length})
          </button>
        )}
      </div>

      {requests.data && !canApprove && (
        <p className="rounded-sm border border-gray-200 bg-gray-50 p-2 text-sm text-gray-600">
          This placementd does not support directory management, so requests are read-only here.
        </p>
      )}

      {notice && (
        <div
          role={notice.tone === 'error' ? 'alert' : 'status'}
          className={`rounded-sm border p-2 text-sm ${
            notice.tone === 'error'
              ? 'border-red-200 bg-red-50 text-red-700'
              : 'border-emerald-200 bg-emerald-50 text-emerald-800'
          }`}
        >
          {notice.text}
        </div>
      )}

      {requests.isLoading && <p className="text-gray-400">Loading…</p>}
      {requests.error && (
        <p className="text-sm text-red-600">Failed to list requests: {(requests.error as Error).message}</p>
      )}
      {requests.data && rows.length === 0 && (
        <p className="text-sm text-gray-500">
          {filter === 'pending' ? 'No pending requests.' : 'No requests.'}
        </p>
      )}

      {rows.length > 0 && (
        <ScrollableTable>
          <table className="min-w-full text-sm">
            <thead className="bg-gray-50 text-left text-xs text-gray-500">
              <tr>
                {showSelect && (
                  <th className="w-8 px-3 py-2">
                    <SelectAll
                      count={selectedRows.length}
                      total={selectable.length}
                      onChange={(on) => setSelected(on ? new Set(selectable.map((r) => r.id)) : new Set())}
                    />
                  </th>
                )}
                <th className="px-3 py-2 font-medium">Identity</th>
                <th className="px-3 py-2 font-medium">Email</th>
                <th className="px-3 py-2 font-medium">Projects</th>
                {showProposed && <th className="px-3 py-2 font-medium">Proposed account</th>}
                <th className="px-3 py-2 font-medium">Note</th>
                <th className="px-3 py-2 font-medium">Requested</th>
                <th className="px-3 py-2 font-medium">Status</th>
                <th className="px-3 py-2">
                  <span className="sr-only">Actions</span>
                </th>
              </tr>
            </thead>
            <tbody className="divide-y divide-gray-100">
              {rows.map((r) => (
                <tr key={r.id} className="align-top hover:bg-gray-50" data-testid={`request-row-${r.id}`}>
                  {showSelect && (
                    <td className="px-3 py-2">
                      {r.status === 'pending' && <RowSelect req={r} checked={selected.has(r.id)} onChange={(on) => toggle(r.id, on)} />}
                    </td>
                  )}
                  <td className="px-3 py-2">
                    <span className="font-mono text-xs">{r.kind === 'join' ? r.account : r.identity}</span>
                    {r.kind === 'join' && <JoinBadge />}
                    {r.display_name && <span className="block text-xs text-gray-500">{r.display_name}</span>}
                    <SignInSummary claims={r.sign_in} />
                    <SignInDetails claims={r.sign_in} />
                  </td>
                  <td className="px-3 py-2 text-xs text-gray-700">
                    <EmailText req={r} />
                  </td>
                  <td className="px-3 py-2">
                    <ProjectChips projects={r.projects} known={r.status === 'pending' ? knownProjects : null} />
                    <RequestHistory req={r} />
                  </td>
                  {showProposed && (
                    <td className="px-3 py-2">
                      {r.proposed ? <ProposedAccount proposed={r.proposed} /> : <span className="text-xs text-gray-400">—</span>}
                    </td>
                  )}
                  <td className="max-w-xs px-3 py-2 text-xs text-gray-700">
                    <span className="whitespace-pre-wrap break-words">{r.note || '—'}</span>
                  </td>
                  <td className="whitespace-nowrap px-3 py-2 text-xs text-gray-600">{formatWhen(r.created_at)}</td>
                  <td className="px-3 py-2 text-xs">
                    <span className={`rounded-full px-2 py-0.5 font-medium ${STATUS_CLASS[r.status] ?? ''}`}>{r.status}</span>
                    {r.decided_by && (
                      <span className="mt-1 block text-gray-500">
                        by {r.decided_by}, {formatWhen(r.decided_at)}
                      </span>
                    )}
                    {r.account && r.kind !== 'join' && (
                      <span className="block text-gray-500">
                        as <span className="font-mono">{r.account}</span>
                      </span>
                    )}
                    {r.decision_note && (
                      <span className="block whitespace-pre-wrap break-words text-gray-500">{r.decision_note}</span>
                    )}
                  </td>
                  <td className="whitespace-nowrap px-3 py-2 text-right">
                    {r.status === 'pending' && r.kind !== 'join' && (
                      <div className="inline-flex items-center gap-1">
                        <button
                          type="button"
                          onClick={() => {
                            setNotice(null);
                            setEditing(r);
                          }}
                          className="rounded-sm border border-gray-300 px-2 py-0.5 text-xs text-gray-700 hover:bg-gray-50"
                        >
                          Edit
                        </button>
                      </div>
                    )}
                    {r.status === 'pending' && canApprove && (
                      <div className="ml-1 inline-flex items-center gap-1">
                        <button
                          type="button"
                          disabled={r.kind === 'join' ? approveJoin.isPending : !formReady}
                          onClick={() => {
                            setNotice(null);
                            if (r.kind === 'join') approveJoin.mutate(r.id);
                            else setApproving(r);
                          }}
                          className="rounded-sm bg-brand-600 px-2 py-0.5 text-xs font-medium text-white hover:bg-brand-700 disabled:opacity-50"
                        >
                          Approve
                        </button>
                        <button
                          type="button"
                          onClick={() => {
                            setNotice(null);
                            setDenying(r);
                          }}
                          className="rounded-sm border border-gray-300 px-2 py-0.5 text-xs text-gray-700 hover:bg-red-50 hover:text-red-700"
                        >
                          Deny
                        </button>
                      </div>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </ScrollableTable>
      )}

      {approving && onRecords && (
        <RecordsApproveForm
          req={approving}
          onClose={() => setApproving(null)}
          onDone={() => done('Request approved.')}
          onResolve={() => resolve.mutate(approving.id)}
          resolving={resolve.isPending}
        />
      )}
      {approving && !onRecords && (
        <ApproveForm
          req={approving}
          accounts={accountList}
          authorizations={authzList}
          projects={projectNames}
          onClose={() => setApproving(null)}
          onDone={() => done('Request approved.')}
          onResolve={() => resolve.mutate(approving.id)}
          resolving={resolve.isPending}
        />
      )}
      {editing && (
        <EditRequestForm
          req={editing}
          onRecords={onRecords}
          onClose={() => setEditing(null)}
          onDone={() => done('Request changed.')}
        />
      )}
      {bulk && (
        <BulkApproveForm
          requests={bulk}
          onClose={(approved) => {
            setBulk(null);
            if (approved.length > 0) {
              setSelected((prev) => new Set([...prev].filter((id) => !approved.includes(id))));
            }
          }}
        />
      )}
      {denying && <DenyForm req={denying} onClose={() => setDenying(null)} onDone={() => done('Request denied.')} />}
    </div>
  );
}

// SelectAll selects every row that can be approved together, or none.
function SelectAll({ count, total, onChange }: { count: number; total: number; onChange: (on: boolean) => void }) {
  const ref = useRef<HTMLInputElement>(null);
  useEffect(() => {
    if (ref.current) ref.current.indeterminate = count > 0 && count < total;
  }, [count, total]);
  return (
    <input
      ref={ref}
      type="checkbox"
      aria-label="Select all"
      checked={total > 0 && count === total}
      onChange={() => onChange(count < total)}
    />
  );
}

// RowSelect is a pending row's checkbox: disabled, with why, when the row
// cannot be approved with others.
function RowSelect({ req, checked, onChange }: { req: AccessRequest; checked: boolean; onChange: (on: boolean) => void }) {
  const blocker = bulkBlocker(req);
  return (
    <span title={blocker ?? undefined}>
      <input
        type="checkbox"
        aria-label={`Select ${req.identity}`}
        title={blocker ?? undefined}
        checked={blocker === null && checked}
        disabled={blocker !== null}
        onChange={(e) => onChange(e.target.checked)}
      />
    </span>
  );
}

function ApproveForm({
  req,
  accounts,
  authorizations,
  projects,
  onClose,
  onDone,
  onResolve,
  resolving,
}: {
  req: AccessRequest;
  accounts: DirAccount[];
  authorizations: DirAuthorization[];
  projects: string[];
  onClose: () => void;
  onDone: (resp: EditResponse) => void;
  onResolve: () => void;
  resolving: boolean;
}) {
  const { initial, unknownProjects } = approvalStart(req, projects, authorizations);
  return (
    <OnboardWizard
      title="Approve access request"
      submitLabel="Approve"
      accounts={accounts}
      authorizations={authorizations}
      projects={projects}
      initial={initial}
      identityLocked
      confirmAttach
      onClose={onClose}
      onDone={onDone}
      submit={(input, _existing, dryRun, comment) =>
        placementAdmin.approveRequest(
          req.id,
          {
            account: input.account,
            authorizations: input.authorizations,
            projects: input.projects,
            default_project: input.defaultProject,
            expires_at: input.expiresAt,
            display_name: input.displayName,
            comment,
            attach_to_existing: input.attachToExisting ?? false,
            revision: req.revision,
          },
          dryRun,
        )
      }
      notice={
        (req.note || unknownProjects.length > 0) && (
          <div className="space-y-1 rounded-sm border border-gray-200 bg-gray-50 p-2 text-xs text-gray-700">
            {req.note && (
              <p>
                <span className="font-medium">Note: </span>
                <span className="whitespace-pre-wrap break-words">{req.note}</span>
              </p>
            )}
            {unknownProjects.length > 0 && (
              <p>
                <span className="font-medium">Requested, not in the directory: </span>
                {unknownProjects.join(', ')}
              </p>
            )}
          </div>
        )
      }
      errorAction={(err) =>
        err instanceof PlacementAdminError && err.identityExists ? (
          <span className="mt-1 block">
            If this person already has the access they asked for,{' '}
            <button type="button" onClick={onResolve} disabled={resolving} className="font-medium underline disabled:opacity-50">
              mark the request resolved
            </button>
            .
          </span>
        ) : null
      }
    />
  );
}

function DenyForm({ req, onClose, onDone }: { req: AccessRequest; onClose: () => void; onDone: () => void }) {
  const [reason, setReason] = useState('');
  const deny = useMutation({ mutationFn: () => placementAdmin.denyRequest(req.id, reason.trim()), onSuccess: onDone });
  return (
    <Modal title={req.kind === 'join' ? 'Deny join request' : 'Deny access request'} onClose={onClose}>
      <form
        className="space-y-3"
        onSubmit={(e) => {
          e.preventDefault();
          deny.mutate();
        }}
      >
        <p className="text-sm text-gray-700">
          <span className="font-mono">{req.kind === 'join' ? req.account : req.identity}</span>
          {req.kind === 'join' && <> joining {req.projects.join(', ')}</>}
          {req.display_name && <span className="text-gray-500"> ({req.display_name})</span>}
        </p>
        <Field label="Reason (shown to the requester)">
          <textarea
            className={inputClass}
            rows={3}
            value={reason}
            onChange={(e) => setReason(e.target.value)}
            maxLength={2048}
            required
          />
        </Field>
        {deny.error && (
          <p role="alert" className="rounded-sm border border-red-200 bg-red-50 p-2 text-xs text-red-700">
            {(deny.error as Error).message}
          </p>
        )}
        <div className="flex justify-end gap-2 pt-2">
          <button
            type="button"
            onClick={onClose}
            className="rounded-sm border border-gray-300 px-3 py-1 text-sm text-gray-700 hover:bg-gray-50"
          >
            Cancel
          </button>
          <button
            type="submit"
            disabled={deny.isPending || reason.trim() === ''}
            className="rounded-sm bg-red-600 px-3 py-1 text-sm font-medium text-white hover:bg-red-700 disabled:opacity-50"
          >
            {deny.isPending ? 'Working…' : 'Deny'}
          </button>
        </div>
      </form>
    </Modal>
  );
}
