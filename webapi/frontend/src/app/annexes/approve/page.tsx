'use client';

// /annexes/approve is where a site agent's code is approved: what the
// agent reported, and the name to give the cluster.
//
// The agent prints the server's device verification link; for an
// agent's code the server redirects that link here with ?user_code=
// (siteAgentApproveRedirect in siteagent_handlers.go). A code typed
// into the server's device page lands here the same way.
//
// Approving or denying goes back to /annexes, which says what happened
// (approvalNotice). The enrollment is read once and never refetched:
// each read spends a rate-limit attempt, as on the SSH approval page.

import { useState, type ReactNode } from 'react';
import Link from 'next/link';
import { useRouter, useSearchParams } from 'next/navigation';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { api, ApiError, type SiteEnrollment, type SiteEnrollmentResult } from '@/lib/api';
import { approvalNoticeQuery, CLUSTER_NAME_RE, USER_CODE_RE } from '@/lib/annexes';

export default function ApproveAgentPage() {
  const params = useSearchParams();
  const router = useRouter();
  const code = (params?.get('user_code') ?? '').trim().toUpperCase();
  // A malformed code is not looked up: each lookup spends an attempt.
  if (!USER_CODE_RE.test(code)) {
    return (
      <Card>
        <h1 className="text-xl font-bold text-gray-900">Approve a site agent</h1>
        <p className="mt-2 text-sm text-gray-600">
          This page needs the code the agent printed. Open the link the agent printed, or run
          the install line again for a new one.
        </p>
        <BackLink />
      </Card>
    );
  }
  return <Approve key={code} code={code} onDone={(r) => router.replace(`/annexes?${approvalNoticeQuery(r)}`)} />;
}

function Card({ children }: { children: ReactNode }) {
  return <div className="max-w-xl space-y-4 rounded-xl border border-gray-200 bg-white p-6">{children}</div>;
}

function BackLink() {
  return (
    <Link href="/annexes" className="inline-block text-sm text-brand-700 underline">
      Back to Annexes
    </Link>
  );
}

function Approve({ code, onDone }: { code: string; onDone: (r: SiteEnrollmentResult) => void }) {
  const { data, isLoading, error } = useQuery({
    queryKey: ['clusters', 'enrollment', code],
    queryFn: () => api.clusters.enrollment(code),
    refetchOnWindowFocus: false,
    refetchInterval: false,
    staleTime: Infinity,
    retry: false,
  });
  if (isLoading) {
    return (
      <Card>
        <p className="text-sm text-gray-500">Looking up code {code}…</p>
      </Card>
    );
  }
  if (error || !data) {
    return (
      <Card>
        <h1 className="text-xl font-bold text-gray-900">Approve a site agent</h1>
        <p className="rounded-sm border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700" role="alert">
          {error instanceof ApiError && error.status === 404
            ? `No agent is waiting with code ${code}. Codes last 10 minutes: run the install line again for a new one.`
            : errorText(error)}
        </p>
        <BackLink />
      </Card>
    );
  }
  return (
    <Card>
      <h1 className="text-xl font-bold text-gray-900">Approve a site agent</h1>
      <Decide enrollment={data} onDone={onDone} />
    </Card>
  );
}

function Decide({ enrollment: e, onDone }: { enrollment: SiteEnrollment; onDone: (r: SiteEnrollmentResult) => void }) {
  const qc = useQueryClient();
  const [name, setName] = useState(e.report.suggested_cluster ?? '');
  const trimmed = name.trim();
  const nameOK = CLUSTER_NAME_RE.test(trimmed);
  const decide = useMutation({
    mutationFn: (action: 'approve' | 'deny') =>
      api.clusters.decide(e.user_code, action === 'approve' ? { action, cluster: trimmed } : { action }),
    onSuccess: (r) => {
      void qc.invalidateQueries({ queryKey: ['annexes', 'clusters'] });
      onDone(r);
    },
  });
  const p = e.report.platform;
  const replacing = e.existing && trimmed === e.report.suggested_cluster;
  return (
    <form
      className="space-y-3 text-sm"
      aria-label="Approve the agent"
      onSubmit={(ev) => {
        ev.preventDefault();
        if (nameOK) decide.mutate('approve');
      }}
    >
      <div className="rounded-sm border border-gray-200 bg-gray-50 p-3">
        <div className="text-xs uppercase tracking-wide text-gray-500">Code shown by the agent</div>
        <div className="mt-1 font-mono text-xl font-bold tracking-widest text-brand-700">{e.user_code}</div>
        <p className="mt-1 text-xs text-gray-600">
          Approve only if this matches the code the agent printed, and the login node and
          account below are yours.
        </p>
      </div>
      <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1">
        <dt className="text-gray-500">Login node</dt>
        <dd className="font-mono text-gray-900">{p.host}</dd>
        <dt className="text-gray-500">Account</dt>
        <dd className="font-mono text-gray-900">{p.user}</dd>
        <dt className="text-gray-500">Platform</dt>
        <dd className="text-gray-900">
          {p.os}/{p.arch}
          {p.distro ? `, ${p.distro}` : ''}
        </dd>
        <dt className="text-gray-500">Batch system</dt>
        <dd className="text-gray-900">{p.batch_system || 'none found'}</dd>
      </dl>
      <label className="block">
        <span className="block font-medium text-gray-800">Cluster name</span>
        <input
          type="text"
          value={name}
          maxLength={32}
          autoComplete="off"
          onChange={(ev) => setName(ev.target.value)}
          aria-invalid={!nameOK}
          className="mt-1 w-56 rounded-sm border border-gray-300 px-2 py-1 font-mono"
        />
        <span className="mt-1 block text-xs text-gray-500">
          Lowercase letters, digits and dashes. Jobs name the cluster by it.
        </span>
      </label>
      {replacing && (
        <p className="text-amber-800">
          You already have a cluster named {trimmed}: approving replaces its agent with this one.
        </p>
      )}
      {decide.error && (
        <p className="rounded-sm border border-red-200 bg-red-50 px-3 py-2 text-red-700" role="alert">
          {errorText(decide.error)}
        </p>
      )}
      <div className="flex flex-wrap items-center gap-2">
        <button
          type="submit"
          disabled={!nameOK || decide.isPending}
          className="rounded-sm bg-brand-600 px-4 py-2 font-medium text-white hover:bg-brand-700 disabled:opacity-60"
        >
          {decide.isPending && decide.variables === 'approve' ? 'Approving…' : 'Approve'}
        </button>
        <button
          type="button"
          disabled={decide.isPending}
          onClick={() => decide.mutate('deny')}
          className="rounded-sm border border-gray-300 bg-white px-4 py-2 font-medium text-gray-700 hover:bg-gray-50 disabled:opacity-60"
        >
          Deny
        </button>
        <Link href="/annexes" className="text-xs text-gray-500 underline">
          Not now
        </Link>
      </div>
    </form>
  );
}

function errorText(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}
