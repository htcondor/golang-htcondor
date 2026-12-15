'use client';

// The session of somebody whose sign-in is not linked to an account yet,
// read again on its own until it is: an approval turns it into a full one,
// and the shell (AppShell) switches when the answer changes.

import { useEffect } from 'react';
import { useQuery, useQueryClient, type UseQueryResult } from '@tanstack/react-query';
import { api, type Session } from '@/lib/api';

export const ACCESS_RECHECK_MS = 30 * 1000;
// Once the request is approved, the full session is moments away.
export const APPROVED_RECHECK_MS = 5 * 1000;

export function useOnboardingSession(approved = false): UseQueryResult<Session> {
  const queryClient = useQueryClient();
  const session = useQuery({
    queryKey: ['session'],
    queryFn: api.auth.me,
    refetchInterval: (q) => (q.state.data?.placement_only ? (approved ? APPROVED_RECHECK_MS : ACCESS_RECHECK_MS) : false),
  });
  const onboarding = !!session.data?.placement_only;

  // Also look whenever the tab comes back, rather than at the next tick.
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
  return session;
}

export function AccessCheckStatus({ session }: { session: UseQueryResult<Session> }) {
  let text = 'Checking for access automatically.';
  if (session.isFetching) text = 'Checking for access…';
  else if (session.dataUpdatedAt)
    text = `Checking for access automatically. Last checked at ${new Date(session.dataUpdatedAt).toLocaleTimeString()}.`;
  return (
    <p className="text-xs text-gray-500" data-testid="access-last-checked">
      {text}
    </p>
  );
}
