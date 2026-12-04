'use client';

// Adding one of your own clusters: the install line to run on its login
// node, and the approval of the code the agent then prints.
//
// The agent prints the server's device verification link; for an
// agent's code the server redirects that link here with ?user_code=, so
// the approval opens by itself (siteAgentApproveRedirect in
// siteagent_handlers.go). Typing the code in does the same.
//
// The enrollment is read once and never refetched: each read spends a
// rate-limit attempt, as on the SSH approval page.

import { useEffect, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { api, ApiError, type SiteEnrollment, type SiteEnrollmentResult } from '@/lib/api';
import { CLUSTER_NAME_RE, installCommand, USER_CODE_RE } from '@/lib/annexes';
import { CopyLine } from './CopyLine';

export function AddCluster({
  installURL,
  code,
  onCode,
}: {
  installURL: string;
  // The code to approve, from the link the agent printed or typed here.
  code: string;
  onCode: (code: string) => void;
}) {
  const [result, setResult] = useState<SiteEnrollmentResult | null>(null);
  // Arriving from the agent's link, the approval is what the person came
  // for: bring it into view rather than leave it below the clusters.
  useEffect(() => {
    if (code) document.getElementById('add-cluster')?.scrollIntoView?.({ block: 'start' });
  }, [code]);
  return (
    <section className="space-y-3" aria-labelledby="add-cluster-heading" id="add-cluster">
      <div>
        <h2 id="add-cluster-heading" className="text-lg font-semibold text-gray-900">
          Add a cluster
        </h2>
        <p className="mt-1 text-sm text-gray-500">
          Any Slurm cluster where you can log in. On its login node, run:
        </p>
      </div>
      <CopyLine text={installCommand(installURL)} />
      <p className="text-sm text-gray-700">
        This installs the agent in <code className="font-mono text-xs">~/.local/bin</code> and
        prints a code. Approve the code here and name the cluster. The agent then keeps running
        on the login node and connects out to this access point; nothing connects in to the
        cluster.
      </p>

      {result && <Outcome result={result} />}

      {code ? (
        <Approve
          key={code}
          code={code}
          onDone={(r) => {
            setResult(r);
            onCode('');
          }}
          onCancel={() => onCode('')}
        />
      ) : (
        <EnterCode onCode={onCode} />
      )}
    </section>
  );
}

function EnterCode({ onCode }: { onCode: (code: string) => void }) {
  const [value, setValue] = useState('');
  const normalized = value.trim().toUpperCase();
  const valid = USER_CODE_RE.test(normalized);
  return (
    <form
      className="flex flex-wrap items-end gap-2"
      onSubmit={(e) => {
        e.preventDefault();
        if (valid) onCode(normalized);
      }}
    >
      <label className="block text-sm">
        <span className="block font-medium text-gray-800">Code from the agent</span>
        <input
          type="text"
          value={value}
          maxLength={32}
          placeholder="XXXX-XXXX"
          autoComplete="off"
          onChange={(e) => setValue(e.target.value)}
          className="mt-1 w-40 rounded-sm border border-gray-300 px-2 py-1 font-mono uppercase"
        />
      </label>
      <button
        type="submit"
        disabled={!valid}
        className="rounded-sm border border-gray-300 bg-white px-3 py-1.5 text-sm font-medium text-gray-700 hover:bg-gray-50 disabled:opacity-50"
      >
        Continue
      </button>
    </form>
  );
}

function Approve({
  code,
  onDone,
  onCancel,
}: {
  code: string;
  onDone: (r: SiteEnrollmentResult) => void;
  onCancel: () => void;
}) {
  const { data, isLoading, error } = useQuery({
    queryKey: ['clusters', 'enrollment', code],
    queryFn: () => api.clusters.enrollment(code),
    refetchOnWindowFocus: false,
    refetchInterval: false,
    staleTime: Infinity,
    retry: false,
  });
  if (isLoading) return <p className="text-sm text-gray-500">Looking up code {code}…</p>;
  if (error || !data) {
    return (
      <div className="space-y-2 rounded-lg border border-red-200 bg-red-50 p-4 text-sm text-red-700" role="alert">
        <p>
          {error instanceof ApiError && error.status === 404
            ? `No agent is waiting with code ${code}. Codes last 10 minutes: run the install line again for a new one.`
            : errorText(error)}
        </p>
        <button type="button" onClick={onCancel} className="text-xs text-red-800 underline">
          Enter another code
        </button>
      </div>
    );
  }
  return <Decide enrollment={data} onDone={onDone} onCancel={onCancel} />;
}

function Decide({
  enrollment: e,
  onDone,
  onCancel,
}: {
  enrollment: SiteEnrollment;
  onDone: (r: SiteEnrollmentResult) => void;
  onCancel: () => void;
}) {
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
      className="space-y-3 rounded-lg border border-gray-200 bg-white p-4 text-sm"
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
        <button type="button" onClick={onCancel} className="text-xs text-gray-500 underline">
          Not now
        </button>
      </div>
    </form>
  );
}

function Outcome({ result }: { result: SiteEnrollmentResult }) {
  if (!result.approved) {
    return (
      <p className="rounded-sm border border-gray-200 bg-gray-50 px-3 py-2 text-sm text-gray-700" role="status">
        Denied: the agent was not signed in.
      </p>
    );
  }
  return (
    <p className="rounded-sm border border-green-200 bg-green-50 px-3 py-2 text-sm text-green-800" role="status">
      Cluster {result.cluster} added{result.replaced ? ', replacing its previous agent' : ''}. Its
      partitions appear above once the agent reports them.
    </p>
  );
}

function errorText(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}
