'use client';

// Access: where an onboarding session lands -- somebody whose sign-in maps
// to no account on this access point files an access request here and
// sees what became of it -- and where a signed-in person with provisional
// access sees when it ends. An invite link, /access?project=NAME, starts
// the request with the project named, or, for somebody with an account,
// asks to join it.

import { useCallback, useMemo, useState } from 'react';
import Link from 'next/link';
import { useSearchParams } from 'next/navigation';
import { useQueryClient } from '@tanstack/react-query';
import { provisionalAccess } from '@/lib/api';
import { AccessCheckStatus, useOnboardingSession } from '@/components/AccessCheck';
import { PlacementAccessRequest } from '@/components/PlacementAccessRequest';
import { ProjectJoin } from '@/components/ProjectJoin';
import { invitedProjects } from '@/lib/projectInvite';

const DAY_MS = 24 * 60 * 60 * 1000;

export default function AccessPage() {
  const queryClient = useQueryClient();
  const [approved, setApproved] = useState(false);
  const session = useOnboardingSession(approved);
  const searchParams = useSearchParams();
  const invited = useMemo(() => invitedProjects(searchParams), [searchParams]);
  const onboarding = !!session.data?.placement_only;
  const onApproved = useCallback(() => {
    setApproved(true);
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
            {approved
              ? 'Your access is being set up. This can take up to a minute.'
              : 'Your sign-in is not linked to an account on this access point yet. Fill in the form below to request access.'}
          </p>
          <AccessCheckStatus session={session} />
          <PlacementAccessRequest onApproved={onApproved} initialProjects={invited} />
        </>
      ) : (
        <>
          {session.data?.authenticated && invited.map((name) => <ProjectJoin key={name} project={name} />)}
          <AccessSummary provisionalUntil={provisional?.expires_at} groups={(session.data?.access ?? []).map((a) => a.group)} />
          {session.data?.authenticated && (
            <Link
              href="/"
              className="inline-block rounded-sm bg-brand-600 px-3 py-1.5 text-sm font-medium text-white hover:bg-brand-700"
            >
              Open the web console
            </Link>
          )}
        </>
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
