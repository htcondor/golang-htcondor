'use client';

// Access: where an onboarding session lands -- somebody whose sign-in maps
// to no account on this access point files an access request here and
// sees what became of it -- and where a signed-in person with provisional
// access sees when it ends.

import { useCallback, useEffect, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { api, provisionalAccess } from '@/lib/api';
import { PlacementAccessRequest } from '@/components/PlacementAccessRequest';

const DAY_MS = 24 * 60 * 60 * 1000;

export default function AccessPage() {
  const queryClient = useQueryClient();
  const session = useQuery({ queryKey: ['session'], queryFn: api.auth.me });
  const onboarding = !!session.data?.placement_only;

  // An onboarding session that was approved meanwhile becomes a full one
  // when the session is read again; look whenever the tab comes back.
  useEffect(() => {
    if (!onboarding) return;
    const recheck = () => {
      if (document.visibilityState === 'visible') void queryClient.invalidateQueries({ queryKey: ['session'] });
    };
    window.addEventListener('focus', recheck);
    document.addEventListener('visibilitychange', recheck);
    return () => {
      window.removeEventListener('focus', recheck);
      document.removeEventListener('visibilitychange', recheck);
    };
  }, [onboarding, queryClient]);
  const onApproved = useCallback(() => {
    void queryClient.invalidateQueries({ queryKey: ['session'] });
  }, [queryClient]);

  const identity = session.data?.placement?.identity;
  const provisional = provisionalAccess(session.data);
  return (
    <div className="max-w-2xl space-y-4">
      <div>
        <h1 className="text-2xl font-bold text-gray-900">Access</h1>
        <p className="text-sm text-gray-500">Access to this access point and its web interface.</p>
      </div>
      {identity && (
        <p className="text-sm text-gray-700">
          Signed in as <span className="font-mono">{identity}</span>.
        </p>
      )}
      {onboarding ? (
        <>
          <p className="text-sm text-gray-700">
            Your sign-in is not linked to an account on this access point yet. Ask for access below; an administrator,
            or a lead of a project you name, decides.
          </p>
          <div className="flex flex-wrap items-center gap-3 text-sm text-gray-700">
            <span>Been given access since you signed in?</span>
            <button
              type="button"
              onClick={() => void queryClient.invalidateQueries({ queryKey: ['session'] })}
              disabled={session.isFetching}
              className="rounded-sm border border-gray-300 bg-white px-3 py-1 font-medium text-gray-700 hover:bg-gray-50 disabled:opacity-50"
            >
              {session.isFetching ? 'Checking…' : 'Check again'}
            </button>
          </div>
          <PlacementAccessRequest onApproved={onApproved} />
        </>
      ) : (
        <AccessSummary provisionalUntil={provisional?.expires_at} groups={(session.data?.access ?? []).map((a) => a.group)} />
      )}
    </div>
  );
}

function AccessSummary({ provisionalUntil, groups }: { provisionalUntil?: string; groups: string[] }) {
  const [now] = useState(() => Date.now());
  if (!provisionalUntil) {
    return (
      <p className="text-sm text-gray-700">
        You have access to this access point{groups.length > 0 ? ` (${groups.join(', ')})` : ''}.
      </p>
    );
  }
  const until = Date.parse(provisionalUntil);
  const days = Math.max(0, Math.ceil((until - now) / DAY_MS));
  return (
    <div className="space-y-2 rounded-lg border border-amber-200 bg-amber-50 p-4 text-sm text-amber-900">
      <p>
        Your access is provisional and ends on <strong>{new Date(until).toLocaleDateString()}</strong>
        {days <= 14 && <> &mdash; in {days} {days === 1 ? 'day' : 'days'}</>}.
      </p>
      <p>
        When it ends, this access point stops accepting new jobs from your account and your sign-in reaches only this
        page; running jobs keep running. To keep it, ask an administrator or a lead of one of your projects to extend
        it.
      </p>
    </div>
  );
}
