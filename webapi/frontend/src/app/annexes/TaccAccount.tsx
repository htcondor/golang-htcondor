'use client';

// A connected TACC cluster's account: the allocations and $SCRATCH the
// newest lookup found, and the button that looks them up. The page
// follows a running lookup through the cluster list.

import { useMutation, useQueryClient } from '@tanstack/react-query';
import { api, type AnnexCluster, type AnnexClusterList } from '@/lib/api';
import { allocationLabel, lookupFollowing, lookupStuck, sentence } from '@/lib/annexes';
import { timeAgo } from '@/lib/usage';

export function TaccAccount({ cluster: c, now }: { cluster: AnnexCluster; now: number }) {
  const qc = useQueryClient();
  const lookUp = useMutation({
    mutationFn: () => api.annexes.lookUpAccount({ cluster: c.id, connector: c.tapis?.connector }),
    // The list shows the lookup at once, and the page follows it from
    // there.
    onSuccess: (l) =>
      qc.setQueryData<AnnexClusterList>(['annexes', 'clusters'], (old) =>
        old
          ? {
              ...old,
              clusters: old.clusters.map((x) =>
                x.id === c.id && x.tapis ? { ...x, tapis: { ...x.tapis, account_lookup: l } } : x,
              ),
            }
          : old,
      ),
  });
  const tapis = c.tapis;
  if (!tapis?.connected) return null;
  const lookup = tapis.account_lookup;
  const running = lookupFollowing(c, now) || lookUp.isPending;
  const stuck = !lookUp.isPending && lookupStuck(c, now);
  const checked = !!tapis.account_checked_at;

  return (
    <div className="mt-3 space-y-2 border-t border-gray-100 pt-3 text-sm" data-testid={`tacc-account-${c.name}`}>
      {checked ? (
        <div className="space-y-1 text-gray-700">
          {c.allocations && c.allocations.length > 0 ? (
            <ul className="space-y-0.5">
              {c.allocations.map((a) => (
                <li key={a.name}>{allocationLabel(a)}</li>
              ))}
            </ul>
          ) : (
            <p>No allocations found on {c.title}.</p>
          )}
          <p className="text-xs text-gray-500">
            {tapis.scratch ? (
              <>
                $SCRATCH <code className="font-mono">{tapis.scratch}</code> ·{' '}
              </>
            ) : null}
            Looked up {timeAgo(tapis.account_checked_at, now)}
          </p>
        </div>
      ) : (
        !running &&
        !stuck && <p className="text-gray-700">Your allocations on {c.title} have not been looked up.</p>
      )}

      {running && (
        <p className="text-gray-700" role="status">
          Looking up your allocations on {c.title}. This takes about a minute and charges no allocation.
        </p>
      )}
      {stuck && (
        <p className="rounded-sm border border-amber-200 bg-amber-50 px-3 py-2 text-amber-900" role="status">
          The lookup on {c.title} has not finished after {timeAgo(lookup?.submitted_at, now).replace(/ ago$/, '')}.
          Looking up again replaces it.
        </p>
      )}
      {!running && lookup?.failed && (
        <p className="rounded-sm border border-amber-200 bg-amber-50 px-3 py-2 text-amber-900" role="status">
          {sentence(lookup.message)}
        </p>
      )}
      {!running && !lookup?.failed && lookup && (lookup.slurm_accounts?.length ?? 0) > 0 && (
        <p className="text-amber-900" role="status">
          {sentence(lookup.message)}
        </p>
      )}

      {!running && (
        <button
          type="button"
          onClick={() => lookUp.mutate()}
          className="rounded-sm border border-gray-300 bg-white px-2 py-0.5 text-xs text-gray-700 hover:bg-gray-50"
        >
          {checked ? 'Look up again' : 'Look up my allocations'}
        </button>
      )}
      {lookUp.error && (
        <p className="text-xs text-red-700" role="alert">
          {lookUp.error.message}
        </p>
      )}
    </div>
  );
}
