'use client';

// ProjectJoin is what an invite link shows somebody who has an account:
// that they are in the project already, their pending request to join it,
// or the form that asks.

import Link from 'next/link';
import { useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { ApiError } from '@/lib/api';
import { projectsApi, type ProjectJoinState } from '@/lib/projects';

const NOTE_MAX = 2048;

function when(iso?: string): string {
  const d = new Date(iso ?? '');
  return Number.isNaN(d.getTime()) ? '' : d.toLocaleDateString();
}

export function ProjectJoin({ project }: { project: string }) {
  const qc = useQueryClient();
  const key = ['project-join', project];
  const state = useQuery({ queryKey: key, queryFn: () => projectsApi.joinState(project), retry: false });
  const [note, setNote] = useState('');
  const set = (s: ProjectJoinState) => qc.setQueryData(key, s);
  const join = useMutation({ mutationFn: () => projectsApi.join(project, note.trim()), onSuccess: set });
  const withdraw = useMutation({ mutationFn: () => projectsApi.withdrawJoin(project), onSuccess: set });

  if (state.isLoading) return <p className="text-sm text-gray-400">Loading…</p>;
  if (state.error || !state.data) {
    const status = state.error instanceof ApiError ? state.error.status : 0;
    // Projects are not joined on this access point.
    if (status === 503) return null;
    return (
      <p role="alert" className="rounded-sm border border-amber-200 bg-amber-50 p-3 text-sm text-amber-900">
        {status === 404 ? `There is no project named ${project}.` : ((state.error as Error | null)?.message ?? 'Could not read the project.')}
      </p>
    );
  }
  const { project: name, member, request: req } = state.data;
  const error = (join.error ?? withdraw.error) as Error | null;

  let body: React.ReactNode;
  if (member) {
    body = (
      <p>
        You&rsquo;re already a member of {name}.{' '}
        <Link href="/projects" className="text-brand-700 underline">
          View projects
        </Link>
      </p>
    );
  } else if (req?.status === 'pending') {
    body = (
      <>
        <p>
          Your request to join {name} is waiting for a project lead or an administrator.
          {when(req.created_at) && <span className="text-gray-500"> Asked on {when(req.created_at)}.</span>}
        </p>
        {req.note && <p className="whitespace-pre-wrap break-words text-gray-600">{req.note}</p>}
        <button
          type="button"
          onClick={() => withdraw.mutate()}
          disabled={withdraw.isPending}
          className="rounded-sm border border-gray-300 px-3 py-1 text-gray-700 hover:bg-gray-50 disabled:opacity-50"
        >
          {withdraw.isPending ? 'Withdrawing…' : 'Withdraw request'}
        </button>
      </>
    );
  } else {
    body = (
      <form
        className="space-y-3"
        onSubmit={(e) => {
          e.preventDefault();
          join.mutate();
        }}
      >
        {req?.status === 'denied' ? (
          <p>
            Your request was denied{when(req.decided_at) && ` on ${when(req.decided_at)}`}.
            {req.reason && (
              <>
                {' '}
                <span className="font-medium text-gray-600">Reason: </span>
                <span className="whitespace-pre-wrap break-words">{req.reason}</span>
              </>
            )}
          </p>
        ) : (
          <p>Ask to join {name}. A project lead or an administrator decides.</p>
        )}
        <label className="block">
          <span className="text-xs text-gray-600">Note (optional)</span>
          <textarea
            className="mt-1 w-full rounded-sm border border-gray-300 px-2 py-1"
            rows={2}
            maxLength={NOTE_MAX}
            value={note}
            onChange={(e) => setNote(e.target.value)}
          />
        </label>
        <button
          type="submit"
          disabled={join.isPending}
          className="rounded-sm bg-brand-600 px-3 py-1 font-medium text-white hover:bg-brand-700 disabled:opacity-50"
        >
          {join.isPending ? 'Asking…' : 'Ask to join'}
        </button>
      </form>
    );
  }

  return (
    <section aria-label={`Join ${name}`} className="space-y-3 rounded-lg border border-gray-200 bg-white p-4 text-sm text-gray-700">
      <h2 className="text-lg font-semibold text-gray-900">Join {name}</h2>
      {body}
      {error && (
        <p role="alert" className="text-red-600">
          {error.message}
        </p>
      )}
    </section>
  );
}
