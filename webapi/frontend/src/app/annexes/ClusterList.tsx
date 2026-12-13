'use client';

// The clusters a person can launch on (the list in the Clusters panel), both kinds in one list, each with
// what is missing when it is not ready and the one thing to do about it.
//
// The server's not_ready text is written for API callers (it names the
// probe endpoint), so the cases the page can act on get their own words
// and a control: "Check again" queues a probe, an away agent gets the
// install line, an unconnected TACC account gets the Connect link. Any
// other reason is shown as the server gives it.

import Link from 'next/link';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { api, ApiError, type AnnexCluster, type AnnexClusterList } from '@/lib/api';
import { batchSystemName, clusterState, installCommand, lastSeenText, type ClusterState } from '@/lib/annexes';
import { ConfirmButton } from '@/components/ConfirmButton';
import { CopyLine } from '@/components/CopyLine';
import { TaccAccount } from './TaccAccount';

const PILL = 'inline-flex rounded-full px-2 py-0.5 text-xs font-medium';

export function ClusterList({
  data,
  isLoading,
  error,
  installURL,
  now,
}: {
  data?: AnnexClusterList;
  isLoading: boolean;
  error: Error | null;
  installURL?: string;
  now: number;
}) {
  const clusters = data?.clusters ?? [];
  return (
    <div className="space-y-3">
      {isLoading && <p className="text-sm text-gray-500">Loading…</p>}
      {error && (
        <p className="rounded-sm border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700" role="alert">
          {error.message}
        </p>
      )}

      {!isLoading && !error && clusters.length === 0 && (
        <p className="rounded-lg border border-dashed border-gray-300 px-4 py-6 text-center text-sm text-gray-500">
          No clusters yet.{installURL ? ' Add one below.' : ''}
        </p>
      )}

      {clusters.length > 0 && (
        <ul className="space-y-2">
          {clusters.map((c) => (
            <ClusterRow key={c.id} cluster={c} installURL={installURL} now={now} />
          ))}
        </ul>
      )}

      {/* Why a kind of cluster is missing, when the server says. Not that
          site agents are off: the text names a setting, and means nothing
          to someone who was never offered one. */}
      {(data?.notes ?? [])
        .filter((n) => n.code !== 'site_agents_off')
        .map((n) => (
          <p key={n.code} className="text-xs text-gray-500">
            {n.text}
          </p>
        ))}
    </div>
  );
}

function ClusterRow({ cluster: c, installURL, now }: { cluster: AnnexCluster; installURL?: string; now: number }) {
  const state = clusterState(c);
  return (
    <li
      className="rounded-lg border border-gray-200 bg-white p-4"
      data-testid={`cluster-${c.id}`}
      aria-label={c.title}
    >
      <div className="flex flex-wrap items-start justify-between gap-2">
        <div className="min-w-0">
          <div className="flex flex-wrap items-center gap-2">
            <span className="font-medium text-gray-900">{c.title}</span>
            <span className="text-xs text-gray-500">{clusterKindLabel(c.kind)}</span>
            <StatePill state={state} />
          </div>
          <ClusterFacts cluster={c} now={now} />
        </div>
        <ClusterActions cluster={c} state={state} />
      </div>
      <Guidance cluster={c} state={state} installURL={installURL} />
      {c.kind === 'tapis' && <TaccAccount cluster={c} now={now} />}
    </li>
  );
}

function clusterKindLabel(kind: AnnexCluster['kind']): string {
  switch (kind) {
    case 'agent':
      return 'Your cluster';
    case 'ce':
      return 'HTCondor-CE';
  }
  return 'TACC';
}

function StatePill({ state }: { state: ClusterState }) {
  switch (state.kind) {
    case 'ready':
      return <span className={`${PILL} bg-green-100 text-green-800`}>Ready</span>;
    case 'agent-away':
      return <span className={`${PILL} bg-amber-100 text-amber-900`}>Agent away</span>;
    case 'tacc-not-connected':
      return <span className={`${PILL} bg-gray-100 text-gray-600`}>Not connected</span>;
    default:
      return <span className={`${PILL} bg-gray-100 text-gray-600`}>Not ready</span>;
  }
}

function ClusterFacts({ cluster: c, now }: { cluster: AnnexCluster; now: number }) {
  const facts: string[] = [];
  if (c.agent) {
    facts.push(
      c.agent.online
        ? `Agent online${c.agent.host ? ` on ${c.agent.host}` : ''}`
        : `Agent ${lastSeenText(c.agent.last_seen, now)}${c.agent.host ? ` on ${c.agent.host}` : ''}`,
    );
  }
  if (c.ce) facts.push(c.ce.collector);
  const batch = batchSystemName(c.agent?.batch_system);
  if (batch) facts.push(batch === 'HTCondor' ? 'HTCondor pool' : batch);
  if (c.queues.length > 0) facts.push(`${c.queues.length} ${c.queues.length === 1 ? 'queue' : 'queues'}`);
  // TACC's are listed with what the lookup found.
  if (c.kind === 'agent' && c.accounts && c.accounts.length > 0) facts.push(`allocations ${c.accounts.join(', ')}`);
  if (c.arch) facts.push(c.arch);
  if (facts.length === 0) return null;
  return <div className="mt-1 text-xs text-gray-500">{facts.join(' · ')}</div>;
}

function ClusterActions({ cluster: c, state }: { cluster: AnnexCluster; state: ClusterState }) {
  const qc = useQueryClient();
  const probe = useMutation({
    mutationFn: () => api.clusters.probe(c.name),
  });
  const remove = useMutation({
    mutationFn: () => api.clusters.remove(c.name),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['annexes', 'clusters'] }),
  });
  // A CE is the operator's: nothing to ask or remove here.
  if (c.kind === 'ce') return null;
  if (c.kind === 'tapis') {
    if (state.kind !== 'tacc-not-connected') return null;
    return (
      // A link, not a button: connecting ends at TACC's own page.
      <a
        href={state.connectURL}
        className="rounded-sm bg-brand-600 px-3 py-1 text-xs font-medium text-white hover:bg-brand-700"
      >
        Connect TACC
      </a>
    );
  }
  return (
    <div className="flex flex-col items-end gap-1">
      <div className="flex items-center gap-2">
        {state.kind === 'no-partitions' && state.online && (
          <button
            type="button"
            onClick={() => probe.mutate()}
            disabled={probe.isPending || probe.isSuccess}
            className="rounded-sm border border-gray-300 bg-white px-2 py-0.5 text-xs text-gray-700 hover:bg-gray-50 disabled:opacity-60"
          >
            {probe.isPending ? 'Asking…' : probe.isSuccess ? 'Asked' : 'Check again'}
          </button>
        )}
        <ConfirmButton
          label="Remove"
          title={`Remove cluster ${c.name}`}
          confirmLabel="Remove cluster"
          compact
          pending={remove.isPending}
          onConfirm={() => remove.mutate()}
        />
      </div>
      {probe.isSuccess && (
        <span className="text-xs text-gray-500">The agent will report again shortly.</span>
      )}
      {(probe.error || remove.error) && (
        <span className="text-xs text-red-700" role="alert">
          {errorText(probe.error ?? remove.error)}
        </span>
      )}
    </div>
  );
}

function Guidance({
  cluster: c,
  state,
  installURL,
}: {
  cluster: AnnexCluster;
  state: ClusterState;
  installURL?: string;
}) {
  switch (state.kind) {
    case 'ready':
      return null;
    case 'tacc-not-connected':
      return (
        <p className="mt-2 text-sm text-gray-700">
          Your TACC account is not connected to this access point. Connect it once; it is
          listed with your other accounts on{' '}
          <Link href="/connectors" className="text-blue-700 underline hover:text-blue-900">
            Connectors
          </Link>
          .
        </p>
      );
    case 'not-ready':
      return <p className="mt-2 text-sm text-gray-700">{state.reason}</p>;
    case 'no-partitions':
      if (state.online) {
        return (
          <p className="mt-2 text-sm text-gray-700">
            {c.agent?.batch_system === 'htcondor'
              ? 'The agent has not reported the slots of this cluster\'s HTCondor pool yet.'
              : 'The agent has not reported this cluster\'s partitions yet.'}
          </p>
        );
      }
      return <AgentAway cluster={c} host={state.host} lastSeen={state.lastSeen} installURL={installURL} />;
    case 'agent-away':
      return <AgentAway cluster={c} host={state.host} lastSeen={state.lastSeen} installURL={installURL} away />;
  }
}

// AgentAway says how to bring an agent back: start it where it is
// installed, or install it again, which signs it in afresh.
function AgentAway({
  cluster: c,
  host,
  lastSeen,
  installURL,
  away,
}: {
  cluster: AnnexCluster;
  host?: string;
  lastSeen?: string;
  installURL?: string;
  away?: boolean;
}) {
  return (
    <div className="mt-2 space-y-2 text-sm text-gray-700">
      <p>
        {lastSeen ? (
          <>{away && 'Glideins you launch wait until the agent is back. '}Start it again on </>
        ) : (
          'Waiting for the agent to connect. If it does not, start it on '
        )}
        {host ?? 'the login node'} with{' '}
        <code className="font-mono text-xs">htcondor-site-agent start</code>
        {installURL ? ', or install it again:' : '.'}
      </p>
      {installURL && (
        <>
          <CopyLine text={installCommand(installURL)} />
          <p className="text-xs text-gray-500">
            Installing again prints a new link: approve the agent there as cluster{' '}
            <code className="font-mono">{c.name}</code>.
          </p>
        </>
      )}
    </div>
  );
}

function errorText(err: unknown): string {
  return err instanceof ApiError || err instanceof Error ? err.message : String(err);
}
