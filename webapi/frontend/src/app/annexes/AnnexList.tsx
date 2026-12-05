'use client';

// Your annexes: one row per node, newest first, with its state in the
// server's words, whether a running one has joined, and, for a failed
// one, why. Remove asks first.

import { useMutation, useQueryClient } from '@tanstack/react-query';
import { api, displayJobStatus, type AnnexGlidein } from '@/lib/api';
import { glideinFinished } from '@/lib/annexes';
import { statusPillCls } from '@/lib/statusPill';
import { timeAgo } from '@/lib/usage';
import { ConfirmButton } from '@/components/ConfirmButton';

const TH = 'px-3 py-2 text-left text-xs font-semibold uppercase tracking-wide text-gray-500';

export function AnnexList({
  glideins,
  isLoading,
  error,
  now,
}: {
  glideins?: AnnexGlidein[];
  isLoading: boolean;
  error: Error | null;
  now: number;
}) {
  const qc = useQueryClient();
  const remove = useMutation({
    mutationFn: (id: string) => api.annexes.remove(id),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['annexes', 'list'] }),
  });
  const rows = glideins ?? [];
  return (
    <section className="space-y-3" aria-labelledby="annexes-heading">
      <h2 id="annexes-heading" className="text-lg font-semibold text-gray-900">
        Your annexes
      </h2>
      {isLoading && <p className="text-sm text-gray-500">Loading…</p>}
      {error && (
        <p className="rounded-sm border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700" role="alert">
          {error.message}
        </p>
      )}
      {!isLoading && !error && rows.length === 0 && (
        <p className="rounded-lg border border-dashed border-gray-300 px-4 py-6 text-center text-sm text-gray-500">
          No annexes. Nodes you launch are listed here.
        </p>
      )}
      {rows.length > 0 && (
        <div className="overflow-x-auto rounded-lg border border-gray-200">
          <table className="min-w-full divide-y divide-gray-200 text-sm">
            <thead className="bg-gray-50">
              <tr>
                <th className={TH}>Job</th>
                <th className={TH}>Annex</th>
                <th className={TH}>Cluster</th>
                <th className={TH}>Submitted</th>
                <th className={TH}>State</th>
                <th className="px-3 py-2" />
              </tr>
            </thead>
            <tbody className="divide-y divide-gray-200 bg-white">
              {rows.map((g) => {
                // A node that ended with an error reads as failed, in the
                // pill colour the job pages use for a problem.
                const st = g.error
                  ? { key: 'held' as const, label: 'Failed' }
                  : displayJobStatus({ status: g.job_status });
                const finished = glideinFinished(g);
                return (
                  <tr key={g.job_id} data-testid={`annex-${g.job_id}`}>
                    <td className="px-3 py-2 font-mono text-xs whitespace-nowrap text-gray-700">{g.job_id}</td>
                    <td className="px-3 py-2 font-mono text-xs whitespace-nowrap text-gray-900">{g.annex_name}</td>
                    <td className="px-3 py-2 text-gray-700">
                      {g.title}
                      {g.queue && <span className="text-gray-500"> · {g.queue}</span>}
                    </td>
                    <td className="px-3 py-2 whitespace-nowrap text-gray-700">
                      {g.submitted_at ? timeAgo(g.submitted_at, now) : '—'}
                    </td>
                    <td className="px-3 py-2">
                      <div className="flex flex-wrap items-center gap-2">
                        <span className={`inline-flex rounded-full px-2 py-0.5 text-xs font-medium ${statusPillCls(st.key)}`}>
                          {st.label}
                        </span>
                        <span className="text-gray-800">{g.message}</span>
                      </div>
                      {g.error && !g.message.includes(g.error) && (
                        <div className="mt-1 text-xs text-red-700">{g.error}</div>
                      )}
                      {g.joined !== undefined && <div className="mt-1 text-xs">{joinedText(g)}</div>}
                    </td>
                    <td className="px-3 py-2 text-right">
                      <ConfirmButton
                        label={finished ? 'Clear' : 'Remove'}
                        title={`${finished ? 'Clear' : 'Remove'} node ${g.job_id}`}
                        confirmLabel={finished ? 'Clear' : 'Stop node'}
                        compact
                        pending={remove.isPending && remove.variables === g.job_id}
                        onConfirm={() => remove.mutate(g.job_id)}
                      />
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
      {remove.error && (
        <p className="rounded-sm border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700" role="alert">
          {remove.error.message}
        </p>
      )}
    </section>
  );
}

function joinedText(g: AnnexGlidein) {
  if (!g.joined) return <span className="text-gray-500">Not joined yet</span>;
  return (
    <span className="text-green-800">
      Joined{g.machine ? <> as <span className="font-mono">{g.machine}</span></> : null}
    </span>
  );
}
