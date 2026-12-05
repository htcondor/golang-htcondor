'use client';

// /annexes: clusters where the person has an allocation -- their own,
// served by a site agent, and TACC's, through their TACC account -- and
// the annexes they launch there: nodes started as their batch jobs that
// join this access point for their jobs only.
//
// Four parts: the clusters with what each lacks, adding a cluster (the
// install line and the approval of the agent's code), the launch form,
// and the annexes with a test job.
//
// Refreshing: the annex list every 30 s while the tab is visible (React
// Query pauses it in the background), the clusters on focus, every 10 s
// while a TACC account lookup runs (until the server would replace it)
// and every 60 s while an agent has yet to report, and a test job every
// 10 s until it is done. Nothing faster: a node takes minutes to start.
//
// The page also approves agents for people who have site agents but not
// annexes (HTTP_API_SITE_AGENT on, HTTP_API_ANNEX off): the device
// verification link sends an agent's code here either way.

import { useEffect, useState } from 'react';
import { useRouter, useSearchParams } from 'next/navigation';
import { useQuery } from '@tanstack/react-query';
import { api, type AnnexClusterList, type AnnexGlideinList } from '@/lib/api';
import { annexesChatContext, clusterState, lookupFollowing, unavailableText } from '@/lib/annexes';
import { useNowTick } from '@/lib/useNowTick';
import { ChatPanel } from '@/components/ChatPanel';
import { ClustersSection } from './ClustersSection';
import { AddCluster } from './AddCluster';
import { LaunchForm } from './LaunchForm';
import { AnnexList } from './AnnexList';
import { TestSection } from './TestSection';

const LIST_MS = 30_000;
const CLUSTERS_WAITING_MS = 60_000;
const LOOKUP_MS = 10_000;

export default function AnnexesPage() {
  const params = useSearchParams();
  const router = useRouter();
  const [code, setCode] = useState(() => (params?.get('user_code') ?? '').trim().toUpperCase());
  // The link may change while the page is open (a second agent's link
  // pasted into the same tab).
  const linked = (params?.get('user_code') ?? '').trim().toUpperCase();
  const [lastLinked, setLastLinked] = useState(linked);
  if (linked !== lastLinked) {
    setLastLinked(linked);
    if (linked) setCode(linked);
  }

  const { data: session } = useQuery({ queryKey: ['session'], queryFn: api.auth.me });
  const sessionKnown = !!session;
  // Absent means off: every server that has the page says so when on.
  const offered = !!session?.annexes;
  const installURL = session?.site_agent_install_url;

  const clusters = useQuery<AnnexClusterList, Error>({
    queryKey: ['annexes', 'clusters'],
    queryFn: api.annexes.clusters,
    enabled: offered,
    retry: false,
    refetchInterval: (q) =>
      q.state.data?.clusters.some((c) => lookupFollowing(c))
        ? LOOKUP_MS
        : q.state.data?.clusters.some((c) => clusterState(c).kind === 'no-partitions')
          ? CLUSTERS_WAITING_MS
          : false,
  });
  const list = useQuery<AnnexGlideinList, Error>({
    queryKey: ['annexes', 'list'],
    queryFn: api.annexes.list,
    enabled: offered,
    retry: false,
    refetchInterval: LIST_MS,
  });

  const { data: chatInfo } = useQuery({
    queryKey: ['chat-info'],
    queryFn: api.chat.info,
    staleTime: Infinity,
    retry: false,
  });

  // Once handled, the code leaves the address bar, so a reload does not
  // look it up again.
  useEffect(() => {
    if (!code && linked) router.replace('/annexes');
  }, [code, linked, router]);

  const unavailable = sessionKnown
    ? offered
      ? unavailableText(clusters.error) ?? unavailableText(list.error)
      : unavailableText(null, session?.multi_ap) ?? 'Annexes are not turned on for this access point.'
    : null;

  // "3m ago" stays roughly right between refreshes.
  const now = useNowTick(30_000) * 1000;

  const pageContext = annexesChatContext({
    clusters: clusters.data,
    glideins: list.data?.glideins,
    unavailable: unavailable ?? undefined,
    now,
  });

  return (
    <div className="max-w-5xl space-y-6">
      <div>
        <h1 className="text-2xl font-bold text-gray-900">Annexes</h1>
        <p className="mt-1 text-sm text-gray-500">
          Nodes of a cluster where you have an allocation, added to this access point for your
          jobs only. Each node is charged to your allocation while it runs.
        </p>
      </div>

      <ChatPanel
        visible={!!chatInfo?.enabled && sessionKnown}
        page="annexes"
        pageContext={pageContext}
        hooks={{}}
        confirmableTools={[]}
        headerLabel="Annexes assistant"
        togglerLabel="Ask about annexes"
        pageHelp={`Ask things like "why has my annex not started?" or "which queue suits a short test?".`}
      />

      {unavailable && (
        <p className="rounded-lg border border-gray-200 bg-gray-50 px-4 py-6 text-sm text-gray-700" data-testid="annexes-unavailable">
          {unavailable}
        </p>
      )}

      {offered && !unavailable && (
        <ClustersSection
          data={clusters.data}
          isLoading={clusters.isLoading}
          error={clusters.error}
          installURL={installURL}
          now={now}
        />
      )}

      {installURL && (
        <>
          <hr className="border-gray-200" />
          <AddCluster installURL={installURL} code={code} onCode={setCode} />
        </>
      )}

      {offered && !unavailable && (
        <>
          <hr className="border-gray-200" />
          <section className="space-y-3" aria-labelledby="launch-heading">
            <h2 id="launch-heading" className="text-lg font-semibold text-gray-900">
              Launch
            </h2>
            {clusters.data && <LaunchForm clusters={clusters.data.clusters} limits={clusters.data.limits} />}
          </section>
          <hr className="border-gray-200" />
          <AnnexList glideins={list.data?.glideins} isLoading={list.isLoading} error={list.error} now={now} />
          <TestSection glideins={list.data?.glideins ?? []} />
        </>
      )}
    </div>
  );
}
