'use client';

// /annexes: clusters where the person has an allocation -- their own,
// served by a site agent, and TACC's, through their TACC account -- and
// the annexes they launch there: nodes started as their batch jobs that
// join this access point for their jobs only.
//
// Three panels: Clusters (each with what it lacks, then adding one of
// your own), Launch, and Your annexes (then customizing one, and a test
// job on one). An agent's code is approved on /annexes/approve, which
// comes back here saying what happened.

// Refreshing: the annex list every 30 s while the tab is visible (React
// Query pauses it in the background), the clusters on focus, every 10 s
// while a TACC account lookup runs (until the server would replace it)
// and every 60 s while an agent has yet to report, and a test job every
// 10 s until it is done. Nothing faster: a node takes minutes to start.
//
// The Clusters panel still offers the install line to people who have
// site agents but not annexes (HTTP_API_SITE_AGENT on, HTTP_API_ANNEX
// off).

import { useEffect, useState } from 'react';
import { useRouter, useSearchParams } from 'next/navigation';
import { useQuery } from '@tanstack/react-query';
import { api, type AnnexClusterList, type AnnexGlideinList } from '@/lib/api';
import { annexesChatContext, approvalNotice, clusterState, lookupFollowing, unavailableText } from '@/lib/annexes';
import { useNowTick } from '@/lib/useNowTick';
import { ChatPanel } from '@/components/ChatPanel';
import { ClusterList } from './ClusterList';
import { AddCluster } from './AddCluster';
import { LaunchForm } from './LaunchForm';
import { AnnexList } from './AnnexList';
import { TestSection } from './TestSection';
import { CustomizeSection } from './CustomizeSection';
import { Panel } from './Panel';

const LIST_MS = 30_000;
const CLUSTERS_WAITING_MS = 60_000;
const LOOKUP_MS = 10_000;
// Just after an approval, the agent signs in within seconds: look for
// it often, for a while.
const APPROVED_MS = 3_000;
const APPROVED_FOR_MS = 120_000;

export default function AnnexesPage() {
  const params = useSearchParams();
  const router = useRouter();
  // What an approval on /annexes/approve did, read once: the query
  // then leaves the address bar, so a reload does not say it again.
  const [notice] = useState(() => approvalNotice(params));
  const [noticeAt] = useState(() => Date.now());
  const noticeInURL = !!params && (params.has('added') || params.has('denied'));
  useEffect(() => {
    if (noticeInURL) router.replace('/annexes');
  }, [noticeInURL, router]);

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
    refetchInterval: (q) => {
      const cs = q.state.data?.clusters ?? [];
      const approved = notice?.cluster;
      if (approved && Date.now() - noticeAt < APPROVED_FOR_MS && !cs.some((c) => c.name === approved && c.agent?.last_seen)) {
        return APPROVED_MS;
      }
      const states = cs.map(clusterState);
      if (cs.some((c) => lookupFollowing(c)) || states.some((s) => s.kind === 'no-partitions' && s.online)) {
        return LOOKUP_MS;
      }
      return states.some((s) => s.kind === 'no-partitions') ? CLUSTERS_WAITING_MS : false;
    },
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
          Glideins on a cluster where you have an allocation, added to this access point for your
          jobs only. Each glidein is charged to your allocation while it runs.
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

      {notice && (
        <p
          className={`rounded-sm border px-3 py-2 text-sm ${notice.ok ? 'border-green-200 bg-green-50 text-green-800' : 'border-gray-200 bg-gray-50 text-gray-700'}`}
          role="status"
        >
          {notice.text}
        </p>
      )}

      {((offered && !unavailable) || installURL) && (
        <Panel
          id="clusters"
          title="Clusters"
          description={
            offered && !unavailable
              ? "Clusters where you can start glideins: your own, through an agent on the login node, and TACC's, through your TACC account."
              : undefined
          }
        >
          {offered && !unavailable && (
            <ClusterList
              data={clusters.data}
              isLoading={clusters.isLoading}
              error={clusters.error}
              installURL={installURL}
              now={now}
            />
          )}
          {installURL && <AddCluster installURL={installURL} />}
        </Panel>
      )}

      {offered && !unavailable && (
        <>
          <Panel id="launch" title="Launch">
            {clusters.data && <LaunchForm clusters={clusters.data.clusters} limits={clusters.data.limits} />}
          </Panel>
          <Panel id="annexes" title="Your annexes">
            <AnnexList glideins={list.data?.glideins} isLoading={list.isLoading} error={list.error} now={now} />
            <CustomizeSection
              glideins={list.data?.glideins ?? []}
              batchSystems={Object.fromEntries(
                (clusters.data?.clusters ?? []).map((c) => [c.id, c.agent?.batch_system]),
              )}
            />
            <TestSection glideins={list.data?.glideins ?? []} />
          </Panel>
        </>
      )}
    </div>
  );
}
