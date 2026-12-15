'use client';

// Approve several pending requests on the records at once, each as it
// stands (an administrator's edit, else the proposal), with one
// provisional duration and comment for all. Each is approved on its own;
// one failing does not stop the others.

import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { type AccessRequest, type RecordsApproveInput, placementAdmin } from '@/lib/placementAdmin';
import { Field, Modal, inputClass } from './directoryShared';

const DAY_MS = 24 * 60 * 60 * 1000;

// How many approvals run at once.
export const BULK_CONCURRENCY = 4;

// daysUntil is how many whole days from now until iso, at least 1.
function daysUntil(iso: string, now: number): number {
  return Math.max(1, Math.round((Date.parse(iso) - now) / DAY_MS));
}

// bulkBlocker says why req cannot be approved with others as it stands,
// or null when it can.
export function bulkBlocker(req: AccessRequest): string | null {
  if (req.status !== 'pending') return 'Not pending';
  if (req.kind === 'join') return 'Asks to join a project; approve it on its own';
  const p = req.proposed;
  if (!p?.account) return 'No account suggested; approve it on its own';
  if (p.existing_account) return 'The account exists already; approve it on its own';
  if (!p.os_user) return 'No Unix account; approve it on its own';
  return null;
}

// bulkInput is the approval of req as it stands. req must have no
// bulkBlocker.
export function bulkInput(req: AccessRequest, expiresAt: string, comment: string): RecordsApproveInput {
  const cur = req.current;
  const osUser = cur?.os_user || req.proposed!.os_user;
  const input: RecordsApproveInput = {
    revision: req.revision,
    account: cur?.account || req.proposed!.account!,
    os_user: osUser,
    projects: req.projects,
    default_project: cur?.default_project || (req.projects[0] ?? ''),
    expires_at: expiresAt,
    comment: comment || (cur?.comment ?? ''),
    attach_to_existing: false,
  };
  // A Unix account named in an edit carries the edit's confirmation.
  if (cur && cur.os_user === osUser && 'os_user_verified' in cur && cur.os_user_verified === true) {
    Object.assign(input, { os_user_verified: true });
  }
  return input;
}

type RowResult = { state: 'waiting' | 'working' | 'approved' } | { state: 'failed'; message: string };

function unixLabel(req: AccessRequest): string {
  const os = req.current?.os_user || req.proposed?.os_user || '';
  return os === 'pool' ? 'generic account' : os;
}

export function BulkApproveForm({
  requests,
  onClose,
}: {
  requests: AccessRequest[];
  // approved is the ids approved, once the run ends; [] when nothing ran.
  onClose: (approved: number[]) => void;
}) {
  const qc = useQueryClient();
  const first = requests[0];
  // The provisional default and cap are the same for every request.
  const proposal = useQuery({
    queryKey: ['placement', 'requests', first?.id, 'proposal'],
    queryFn: () => placementAdmin.requestProposal(first.id),
    enabled: !!first,
  });
  const [now] = useState(() => Date.now());
  const [included, setIncluded] = useState(() => new Set(requests.map((r) => r.id)));
  const [days, setDays] = useState<number | null>(null);
  const [comment, setComment] = useState('');
  const [results, setResults] = useState<Map<number, RowResult> | null>(null);
  const [running, setRunning] = useState(false);

  const maxDays = proposal.data ? daysUntil(proposal.data.provisional_max_expires_at, now) : 0;
  const shownDays = days ?? (proposal.data ? daysUntil(proposal.data.provisional_expires_at, now) : 0);
  const chosen = requests.filter((r) => included.has(r.id));
  const finished = results !== null && !running;

  const setResult = (id: number, r: RowResult) =>
    setResults((prev) => new Map(prev ?? []).set(id, r));

  const run = async () => {
    const expiresAt = new Date(now + shownDays * DAY_MS).toISOString();
    const text = comment.trim();
    setRunning(true);
    setResults(new Map(chosen.map((r) => [r.id, { state: 'waiting' }])));
    const queue = [...chosen];
    const worker = async () => {
      for (let req = queue.shift(); req; req = queue.shift()) {
        setResult(req.id, { state: 'working' });
        try {
          await placementAdmin.approveRecordsRequest(req.id, bulkInput(req, expiresAt, text));
          setResult(req.id, { state: 'approved' });
        } catch (err) {
          setResult(req.id, { state: 'failed', message: err instanceof Error ? err.message : String(err) });
        }
      }
    };
    await Promise.all(Array.from({ length: Math.min(BULK_CONCURRENCY, queue.length) }, worker));
    setRunning(false);
    void qc.invalidateQueries({ queryKey: ['placement'] });
    void qc.invalidateQueries({ queryKey: ['admin'] });
  };

  const close = () => {
    if (running) return;
    const approved = results ? [...results].filter(([, r]) => r.state === 'approved').map(([id]) => id) : [];
    onClose(approved);
  };

  const approvedCount = results ? [...results.values()].filter((r) => r.state === 'approved').length : 0;
  const failedCount = results ? [...results.values()].filter((r) => r.state === 'failed').length : 0;

  return (
    <Modal title="Approve selected requests" onClose={close} wide>
      <form
        className="space-y-3"
        onSubmit={(e) => {
          e.preventDefault();
          if (finished) close();
          else void run();
        }}
      >
        <div className="max-h-80 overflow-y-auto rounded-sm border border-gray-200">
          <table className="min-w-full text-xs">
            <thead className="bg-gray-50 text-left text-gray-500">
              <tr>
                <th className="px-2 py-1">
                  <span className="sr-only">Include</span>
                </th>
                <th className="px-2 py-1 font-medium">Identity</th>
                <th className="px-2 py-1 font-medium">Account</th>
                <th className="px-2 py-1 font-medium">Unix account</th>
                <th className="px-2 py-1 font-medium">Projects</th>
                {results && <th className="px-2 py-1 font-medium">Result</th>}
              </tr>
            </thead>
            <tbody className="divide-y divide-gray-100">
              {requests.map((r) => {
                const res = results?.get(r.id);
                return (
                  <tr key={r.id} data-testid={`bulk-row-${r.id}`} className="align-top">
                    <td className="px-2 py-1">
                      <input
                        type="checkbox"
                        aria-label={`Include ${r.identity}`}
                        checked={included.has(r.id)}
                        disabled={results !== null}
                        onChange={(e) =>
                          setIncluded((prev) => {
                            const next = new Set(prev);
                            if (e.target.checked) next.add(r.id);
                            else next.delete(r.id);
                            return next;
                          })
                        }
                      />
                    </td>
                    <td className="px-2 py-1">
                      <span className="font-mono">{r.identity}</span>
                      {r.display_name && <span className="block text-gray-500">{r.display_name}</span>}
                    </td>
                    <td className="px-2 py-1 font-mono">{r.current?.account || r.proposed?.account}</td>
                    <td className="px-2 py-1 font-mono">{unixLabel(r)}</td>
                    <td className="px-2 py-1">{r.projects.length > 0 ? r.projects.join(', ') : '—'}</td>
                    {results && (
                      <td className="px-2 py-1">
                        {res?.state === 'approved' && <span className="text-emerald-700">Approved</span>}
                        {res?.state === 'working' && <span className="text-gray-500">Working…</span>}
                        {res?.state === 'waiting' && <span className="text-gray-400">Waiting</span>}
                        {res?.state === 'failed' && (
                          <span role="alert" className="whitespace-pre-wrap break-words text-red-700">
                            {res.message}
                          </span>
                        )}
                        {!res && <span className="text-gray-400">Skipped</span>}
                      </td>
                    )}
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
        {proposal.isLoading && <p className="text-sm text-gray-400">Loading…</p>}
        {proposal.error && (
          <p role="alert" className="text-sm text-red-600">
            {(proposal.error as Error).message}
          </p>
        )}
        {proposal.data && (
          <>
            <Field label={`Provisional access, days (at most ${maxDays})`}>
              <input
                className={inputClass}
                type="number"
                min={1}
                max={maxDays}
                value={shownDays}
                onChange={(e) => setDays(Number(e.target.value))}
                disabled={results !== null}
                required
              />
            </Field>
            <Field label="Comment (optional)">
              <input
                className={inputClass}
                value={comment}
                onChange={(e) => setComment(e.target.value)}
                disabled={results !== null}
              />
            </Field>
          </>
        )}
        {finished && (
          <p
            role="status"
            className={`rounded-sm border p-2 text-sm ${
              failedCount > 0 ? 'border-amber-200 bg-amber-50 text-amber-800' : 'border-emerald-200 bg-emerald-50 text-emerald-800'
            }`}
          >
            Approved {approvedCount} of {approvedCount + failedCount}.{failedCount > 0 && ` ${failedCount} failed.`}
          </p>
        )}
        <div className="flex justify-end gap-2 pt-2">
          {!finished && (
            <button
              type="button"
              onClick={close}
              disabled={running}
              className="rounded-sm border border-gray-300 px-3 py-1 text-sm text-gray-700 hover:bg-gray-50 disabled:opacity-50"
            >
              Cancel
            </button>
          )}
          <button
            type="submit"
            disabled={
              running || (!finished && (!proposal.data || chosen.length === 0 || shownDays < 1 || shownDays > maxDays))
            }
            className="rounded-sm bg-brand-600 px-3 py-1 text-sm font-medium text-white hover:bg-brand-700 disabled:opacity-50"
          >
            {running ? 'Working…' : finished ? 'Done' : `Approve ${chosen.length}`}
          </button>
        </div>
      </form>
    </Modal>
  );
}
