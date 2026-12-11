'use client';

// A test job: one core that only the chosen annex can run. The page
// follows it every 10 seconds while it waits or runs, and stops once it
// is done.

import { useState } from 'react';
import Link from 'next/link';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { api, ApiError, type AnnexGlidein, type AnnexTestJob } from '@/lib/api';
import { annexNames } from '@/lib/annexes';
import { ConfirmButton } from '@/components/ConfirmButton';
import { SubPanel } from './Panel';

const FOLLOW_MS = 10_000;

export function TestSection({ glideins }: { glideins: AnnexGlidein[] }) {
  const qc = useQueryClient();
  const choices = annexNames(glideins);
  const [chosen, setChosen] = useState('');
  const pick = choices.find((c) => `${c.cluster} ${c.name}` === chosen) ?? choices[0];

  const test = useQuery<AnnexTestJob | null>({
    queryKey: ['annexes', 'test'],
    queryFn: async () => {
      try {
        return await api.annexes.test();
      } catch (err) {
        if (err instanceof ApiError && err.status === 404) return null;
        throw err;
      }
    },
    refetchInterval: (q) => (q.state.data && !q.state.data.done ? FOLLOW_MS : false),
    retry: false,
  });

  const start = useMutation({
    mutationFn: () => api.annexes.startTest({ cluster: pick!.cluster, annex_name: pick!.name }),
    onSuccess: (t) => qc.setQueryData(['annexes', 'test'], t),
  });
  const remove = useMutation({
    mutationFn: (id: string) => api.annexes.remove(id),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['annexes', 'test'] }),
  });

  const t = test.data;
  const running = !!t && !t.done;
  return (
    <SubPanel
      id="test-annex"
      title="Test an annex"
      description="Runs a one-core job that only that annex can take, and shows where it ran."
    >

      {choices.length === 0 ? (
        <p className="text-sm text-gray-500">Launch an annex first.</p>
      ) : (
        <div className="flex flex-wrap items-end gap-2">
          <label className="block text-sm">
            <span className="block font-medium text-gray-800">Annex</span>
            <select
              className="mt-1 rounded-sm border border-gray-300 px-2 py-1.5 text-sm"
              value={pick ? `${pick.cluster} ${pick.name}` : ''}
              onChange={(e) => setChosen(e.target.value)}
              disabled={running}
            >
              {choices.map((c) => (
                <option key={`${c.cluster} ${c.name}`} value={`${c.cluster} ${c.name}`}>
                  {c.name} ({c.cluster.replace(/^(agent|tapis):/, '')})
                </option>
              ))}
            </select>
          </label>
          <button
            type="button"
            onClick={() => start.mutate()}
            disabled={!pick || running || start.isPending}
            className="rounded-sm border border-gray-300 bg-white px-3 py-1.5 text-sm font-medium text-gray-700 hover:bg-gray-50 disabled:opacity-60"
          >
            {start.isPending ? 'Submitting…' : 'Run test job'}
          </button>
        </div>
      )}

      {start.error && (
        <p className="rounded-sm border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700" role="alert">
          {start.error.message}
        </p>
      )}
      {test.error && (
        <p className="text-sm text-red-700" role="alert">
          {test.error.message}
        </p>
      )}

      {t && (
        <div className="space-y-2 rounded-lg border border-gray-200 bg-white p-4 text-sm" data-testid="annex-test">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <p className="text-gray-800" role="status">
              <MessageWithJobLink message={t.message} jobID={t.job_id} />
              {running ? '…' : t.output !== undefined && t.output !== '' ? ':' : '.'}
            </p>
            {running && (
              <ConfirmButton
                label="Cancel"
                title={`Cancel test job ${t.job_id}`}
                confirmLabel="Cancel test"
                cancelLabel="Keep"
                compact
                pending={remove.isPending}
                onConfirm={() => remove.mutate(t.job_id)}
              />
            )}
          </div>
          {t.done && t.output !== undefined && (
            <pre className="overflow-x-auto rounded-sm border border-gray-200 bg-gray-50 p-3 font-mono text-xs whitespace-pre-wrap text-gray-900">
              {t.output || '(no output)'}
            </pre>
          )}
        </div>
      )}
    </SubPanel>
  );
}

// MessageWithJobLink shows the server's message with the job ID in it as
// a link to the job's page, which opens the archived record once the job
// has left the queue. A message that does not name the job gets the link
// after it.
function MessageWithJobLink({ message, jobID }: { message: string; jobID: string }) {
  const link = (
    <Link href={`/jobs/${encodeURIComponent(jobID)}`} className="font-mono text-brand-700 hover:underline">
      {jobID}
    </Link>
  );
  const at = jobID ? message.indexOf(jobID) : -1;
  if (at < 0) {
    return jobID ? (
      <>
        {message} (job {link})
      </>
    ) : (
      <>{message}</>
    );
  }
  return (
    <>
      {message.slice(0, at)}
      {link}
      {message.slice(at + jobID.length)}
    </>
  );
}
