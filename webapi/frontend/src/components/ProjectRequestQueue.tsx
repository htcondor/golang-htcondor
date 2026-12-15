'use client';

// ProjectRequestQueue: at the top of the Projects page, the pending access
// requests this session may approve, across projects, grouped by project.
// An administrator sees every project's; a lead the projects they lead.
// Nothing renders when there are none.
//
// An administrator approves in the approval form, which covers every
// project the request names and the Unix account. A lead, and anyone
// approving a request to join, approves in one click for the one project
// the row is under, which closes the request. Denying is an
// administrator's, and refuses the whole request.

import { useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { PROJECT_QUEUE_KEY, type QueuedProjectRequest, projectsApi } from '@/lib/projects';
import { type AccessRequest, placementAdmin } from '@/lib/placementAdmin';
import { timeAgo } from '@/lib/usage';
import { RecordsApproveForm } from '@/app/admin/placement/RecordsApproveForm';
import { Modal } from './Modal';
import { SignInDetails, SignInSummary } from './SignInDetails';

// REFRESH is how often the queue looks again, as the nav badge does.
const REFRESH = 60_000;

// accountLine is the account an approval gives: the one a join request
// names, else the one the approval would create, when known.
function accountLine(r: QueuedProjectRequest): string | null {
  if (r.kind === 'join') return r.account ? `joins with account ${r.account}` : null;
  const proposed = r.current?.account || r.suggested_account;
  return proposed ? `new account ${proposed}` : null;
}

export function ProjectRequestQueue({ admin }: { admin: boolean }) {
  const qc = useQueryClient();
  const queue = useQuery({ queryKey: PROJECT_QUEUE_KEY, queryFn: projectsApi.queue, retry: false, refetchInterval: REFRESH });
  const [error, setError] = useState<string | null>(null);
  const [denying, setDenying] = useState<QueuedProjectRequest | null>(null);
  const [approving, setApproving] = useState<AccessRequest | null>(null);
  const done = () => {
    setError(null);
    setApproving(null);
    setDenying(null);
    void qc.invalidateQueries({ queryKey: ['projects'] });
    void qc.invalidateQueries({ queryKey: ['placement', 'requests'] });
  };
  const failed = (e: Error) => {
    setApproving(null);
    setError(e.message);
    // It may have been edited or decided meanwhile.
    void qc.invalidateQueries({ queryKey: PROJECT_QUEUE_KEY });
  };
  const approve = useMutation({
    mutationFn: (r: QueuedProjectRequest) => projectsApi.approve(r.project, r.id, r.revision),
    onSuccess: done,
    onError: failed,
  });
  // The form needs what the queue leaves out: the administrators' choices.
  const open = useMutation({
    mutationFn: (r: QueuedProjectRequest) => placementAdmin.getRequest(r.id),
    onSuccess: (r) => {
      if (r.status !== 'pending') {
        failed(new Error('This request is no longer pending.'));
        return;
      }
      setError(null);
      setApproving(r);
    },
    onError: failed,
  });
  const resolve = useMutation({
    mutationFn: (id: number) => placementAdmin.resolveRequest(id),
    onSuccess: done,
    onError: failed,
  });

  const rows = queue.data?.requests ?? [];
  // An open dialog outlives its row: a refresh must not discard it.
  if (rows.length === 0 && !approving && !denying) return null;
  const groups = new Map<string, QueuedProjectRequest[]>();
  for (const r of rows) groups.set(r.project, [...(groups.get(r.project) ?? []), r]);
  const total = queue.data?.count ?? rows.length;

  return (
    <section
      id="requests"
      aria-label="Requests to approve"
      data-testid="project-request-queue"
      className="space-y-3 rounded-md border border-amber-300 bg-amber-50 p-4"
    >
      <h2 className="text-base font-semibold text-amber-900">
        {total} request{total === 1 ? '' : 's'} waiting
      </h2>
      {error && (
        <p role="alert" className="rounded-sm border border-red-200 bg-red-50 p-2 text-xs text-red-700">
          {error}
        </p>
      )}
      {[...groups].map(([project, reqs]) => (
        <div key={project} data-testid={`queue-${project}`}>
          <h3 className="mb-1 text-sm font-semibold text-gray-800">
            <span className="font-mono">{project}</span>
            <span className="ml-1 font-normal text-gray-500">({reqs.length})</span>
          </h3>
          <ul className="space-y-2">
            {reqs.map((r) => {
              const who = r.display_name || r.identity;
              const account = accountLine(r);
              const inForm = admin && r.kind !== 'join';
              const others = r.projects.filter((p) => p.toLowerCase() !== project.toLowerCase());
              return (
                <li
                  key={r.id}
                  data-testid={`queue-${project}-${r.id}`}
                  className="flex flex-wrap items-start justify-between gap-2 rounded-sm border border-gray-200 bg-white p-2 text-sm"
                >
                  <div className="min-w-0">
                    <span className="font-medium">{who}</span>
                    {r.display_name && <span className="ml-1 font-mono text-xs text-gray-500">{r.identity}</span>}
                    <span className="ml-1 text-xs text-gray-500" title={new Date(r.created_at).toLocaleString()}>
                      asked {timeAgo(r.created_at)}
                    </span>
                    <SignInSummary claims={r.sign_in} />
                    {account && <span className="block text-xs text-gray-700">{account}</span>}
                    {others.length > 0 && <span className="block text-xs text-gray-500">Also asked for {others.join(', ')}</span>}
                    {others.length > 0 && !inForm && (
                      <span className="block text-xs text-amber-700">Approving covers only {project} and closes the request.</span>
                    )}
                    {r.note && <span className="block whitespace-pre-wrap break-words text-xs text-gray-600">{r.note}</span>}
                    <SignInDetails claims={r.sign_in} />
                  </div>
                  <div className="flex shrink-0 gap-1">
                    <button
                      type="button"
                      aria-label={inForm ? `Approve ${who}` : `Approve ${who} for ${project}`}
                      disabled={approve.isPending || open.isPending}
                      onClick={() => (inForm ? open : approve).mutate(r)}
                      className="rounded-sm bg-brand-600 px-2 py-0.5 text-xs text-white disabled:opacity-50"
                    >
                      Approve
                    </button>
                    {admin && (
                      <button
                        type="button"
                        aria-label={`Deny ${who}`}
                        onClick={() => setDenying(r)}
                        className="rounded-sm border border-red-300 bg-white px-2 py-0.5 text-xs text-red-700"
                      >
                        Deny
                      </button>
                    )}
                  </div>
                </li>
              );
            })}
          </ul>
        </div>
      ))}
      {approving && (
        <RecordsApproveForm
          req={approving}
          onClose={() => setApproving(null)}
          onDone={done}
          onResolve={() => resolve.mutate(approving.id)}
          resolving={resolve.isPending}
        />
      )}
      {denying && <DenyRequest req={denying} onClose={() => setDenying(null)} onDone={done} />}
    </section>
  );
}

function DenyRequest({ req, onClose, onDone }: { req: QueuedProjectRequest; onClose: () => void; onDone: () => void }) {
  const [reason, setReason] = useState('');
  const deny = useMutation({ mutationFn: () => placementAdmin.denyRequest(req.id, reason.trim()), onSuccess: onDone });
  return (
    <Modal title="Deny request" onClose={onClose}>
      <form
        className="space-y-3"
        onSubmit={(e) => {
          e.preventDefault();
          deny.mutate();
        }}
      >
        <p className="text-sm text-gray-700">
          <span className="font-mono">{req.identity}</span>
          {req.display_name && <span className="text-gray-500"> ({req.display_name})</span>}
        </p>
        {req.projects.length > 1 && <p className="text-xs text-gray-600">Denied for every project it names: {req.projects.join(', ')}.</p>}
        <label className="block text-xs text-gray-600">
          Reason (shown to the requester)
          <textarea
            aria-label="Reason"
            className="mt-1 w-full rounded-sm border border-gray-300 px-2 py-1 text-sm"
            rows={3}
            value={reason}
            onChange={(e) => setReason(e.target.value)}
            maxLength={2048}
            required
          />
        </label>
        {deny.error && (
          <p role="alert" className="rounded-sm border border-red-200 bg-red-50 p-2 text-xs text-red-700">
            {(deny.error as Error).message}
          </p>
        )}
        <div className="flex justify-end gap-2">
          <button type="button" onClick={onClose} className="rounded-sm border border-gray-300 px-3 py-1 text-sm text-gray-700">
            Cancel
          </button>
          <button
            type="submit"
            disabled={deny.isPending || reason.trim() === ''}
            className="rounded-sm bg-red-600 px-3 py-1 text-sm font-medium text-white disabled:opacity-50"
          >
            Deny
          </button>
        </div>
      </form>
    </Modal>
  );
}
