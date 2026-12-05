// Multi-AP mode: one server in front of several access points. The server
// says so in the session (`multi_ap`); job rows then name their access
// point (`schedd`) and carry `job_id`, the text form of a complete job id
// for URLs. Pages read this hook to show the access point column and
// filter, and to leave out actions the server does not offer in this mode.

import { useQuery } from '@tanstack/react-query';
import { api, type Sources } from '@/lib/api';

export function useMultiAP(): boolean {
  return useMultiAPMode() === true;
}

// useMultiAPMode is undefined until the session has loaded, for a page
// whose first request depends on the mode.
export function useMultiAPMode(): boolean | undefined {
  const { data } = useQuery({ queryKey: ['session'], queryFn: api.auth.me });
  return data === undefined ? undefined : !!data.multi_ap;
}

// The access points, for the filter and the /aps page. Only fetched in
// multi-AP mode.
export function useAccessPoints(enabled: boolean) {
  return useQuery({
    queryKey: ['aps'],
    queryFn: () => api.aps(),
    enabled,
    refetchInterval: 30_000,
  });
}

// useKindAssignment is where a kind of new work ("interactive",
// "jupyter") would go, in multi-AP mode: the caller's assignment for
// that kind. Only fetched when enabled.
export function useKindAssignment(kind: string, enabled: boolean) {
  return useQuery({
    queryKey: ['aps', kind],
    queryFn: () => api.aps(kind),
    enabled,
    select: (r) => r.assignment,
  });
}

// The hub's reason for an access point no htcondordb federates from: no
// spoke daemon on it, so the hub has no copy of its jobs.
const NO_SPOKE_REASON = 'no spoke advertises MirroredScheddName for this schedd';

// plainHubReason rewords a hub reason that names the hub's internals.
// Any other reason is already in words and is returned as is.
export function plainHubReason(reason: string): string {
  if (reason === NO_SPOKE_REASON) return 'no htcondordb runs on this access point';
  return reason;
}

export interface HubFreshness {
  state: string;
  reason?: string;
  staleness_seconds?: number;
  staleness_bounded?: boolean;
}

// describeFreshness says how current the hub's copy of an access point's
// jobs is. The seconds figure is shown only when it bounds the copy
// (staleness_bounded); otherwise it is only the age of the access
// point's last heartbeat, and the reason is what is true. "" for a
// current access point with nothing to add.
export function describeFreshness(h: HubFreshness, trust?: { state: string; reason?: string }): string {
  const parts: string[] = [];
  if (h.staleness_seconds !== undefined && h.staleness_bounded) {
    parts.push(`${h.staleness_seconds} s behind`);
  } else if (h.reason) {
    parts.push(plainHubReason(h.reason));
  } else if (h.state === 'stale') {
    parts.push(h.staleness_seconds === undefined ? 'lag not measured' : 'jobs not known to be current');
  }
  if (trust?.state === 'untrusted') {
    parts.push(
      `it does not trust this server's tokens${trust.reason ? ` (${trust.reason})` : ''}`,
    );
  }
  return parts.join('; ');
}

// describeDegraded renders one degraded access point for a banner:
// "ap17.example.org (stale, 412 s behind)", or the reason when there is
// no figure that bounds how far behind it is.
export function describeDegraded(d: Sources['degraded'][number]): string {
  const parts: string[] = [d.state];
  const detail = describeFreshness(d);
  if (detail) {
    parts.push(detail);
  } else if (d.last_seen) {
    parts.push(`last seen ${new Date(d.last_seen).toLocaleString()}`);
  }
  return `${d.schedd} (${parts.join(', ')})`;
}
