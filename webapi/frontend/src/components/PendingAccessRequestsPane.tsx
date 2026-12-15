'use client';

// PendingAccessRequestsPane: on the dashboard, the access requests waiting
// for a decision. Administrators see every pending request; a project lead
// (on the records) those naming a project they lead. Nothing renders when
// none is waiting, or when the session may decide none.

import Link from 'next/link';
import { useQueries, useQuery } from '@tanstack/react-query';
import type { Session } from '@/lib/api';
import { placementAdmin } from '@/lib/placementAdmin';
import { projectsApi } from '@/lib/projects';
import { timeAgo } from '@/lib/usage';

// SHOWN is how many requests the pane names; the rest are counted.
const SHOWN = 5;

// REFRESH is how often the pane looks again.
const REFRESH = 60_000;

interface Waiting {
  id: number;
  who: string;
  created_at: string;
  projects: string[];
}

export function PendingAccessRequestsPane({ session }: { session: Session }) {
  const admin = !!session.is_admin && !session.placement_disabled;
  const leadOf = !admin && session.account_directory === 'records' ? (session.project_lead_of ?? []) : [];

  // The count is cheap; the list only once there is something in it.
  const count = useQuery({
    queryKey: ['placement', 'requests', 'count'],
    queryFn: placementAdmin.pendingRequests,
    enabled: admin,
    retry: false,
    refetchInterval: REFRESH,
  });
  const list = useQuery({
    queryKey: ['placement', 'requests', 'pending'],
    queryFn: () => placementAdmin.requests('pending'),
    enabled: admin && (count.data ?? 0) > 0,
    retry: false,
    refetchInterval: REFRESH,
  });
  const led = useQueries({
    queries: leadOf.map((p) => ({
      queryKey: ['projects', p, 'requests'],
      queryFn: () => projectsApi.requests(p),
      retry: false,
      refetchInterval: REFRESH,
    })),
  });

  let waiting: Waiting[] = [];
  let total = 0;
  let href = '/admin/users';
  if (admin) {
    total = count.data ?? 0;
    waiting = (list.data?.requests ?? []).map((r) => ({
      id: r.id,
      who: r.display_name || r.identity,
      created_at: r.created_at,
      projects: r.projects,
    }));
  } else {
    const byID = new Map<number, Waiting>();
    for (const q of led) {
      for (const r of q.data ?? []) {
        if (!byID.has(r.id)) {
          byID.set(r.id, { id: r.id, who: r.display_name || r.identity, created_at: r.created_at, projects: r.projects });
        }
      }
    }
    waiting = [...byID.values()].sort((a, b) => Date.parse(b.created_at) - Date.parse(a.created_at));
    total = waiting.length;
    href = '/projects';
  }
  if (total === 0) return null;

  const shown = waiting.slice(0, SHOWN);
  const more = total - shown.length;
  return (
    <section
      aria-label="Access requests waiting"
      className="rounded-md border border-amber-300 bg-amber-50 p-4"
      data-testid="pending-access-requests"
    >
      <div className="flex flex-wrap items-baseline justify-between gap-2">
        <h2 className="text-base font-semibold text-amber-900">
          {total} access request{total === 1 ? '' : 's'} waiting
        </h2>
        <Link href={href} className="text-sm font-medium text-brand-700 hover:underline">
          Review {total === 1 ? 'it' : 'them'} →
        </Link>
      </div>
      {shown.length > 0 && (
        <ul className="mt-2 space-y-0.5 text-sm text-gray-800">
          {shown.map((w) => (
            <li key={w.id}>
              <span className="font-medium">{w.who}</span>
              <span className="text-gray-500">
                {' '}
                asked {timeAgo(w.created_at)}
                {w.projects.length > 0 && <> for {w.projects.join(', ')}</>}
              </span>
            </li>
          ))}
        </ul>
      )}
      {more > 0 && shown.length > 0 && <p className="mt-1 text-xs text-gray-600">and {more} more</p>}
    </section>
  );
}
