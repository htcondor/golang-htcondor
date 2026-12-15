'use client';

// Pieces of an access request as the Requests tab and the approval form
// show it: the requested projects, marked when there is no such project,
// the account an approval would create or attach to, and the request's
// history of edits.

import { useQuery } from '@tanstack/react-query';
import type { AccessRequest, AccessRequestProposed, AccessRequestValues } from '@/lib/placementAdmin';
import { projectsApi } from '@/lib/projects';
import { formatWhen } from './directoryShared';

// useProjectList is the access point's project names, sorted; null until
// they are read, or when they cannot be.
export function useProjectList(enabled: boolean): string[] | null {
  const list = useQuery({ queryKey: ['projects'], queryFn: projectsApi.list, enabled, retry: false });
  if (!enabled || !list.data) return null;
  return list.data.projects.map((p) => p.name).sort((a, b) => a.localeCompare(b));
}

// useProjectNames is the access point's project names, lower-cased, from
// the projects list; null until it is read, or when it cannot be.
export function useProjectNames(enabled: boolean): Set<string> | null {
  const list = useProjectList(enabled);
  return list ? new Set(list.map((p) => p.toLowerCase())) : null;
}

// missingProjects is the names in projects that known does not have;
// none while known is unknown.
export function missingProjects(projects: string[], known: Set<string> | null): string[] {
  if (!known) return [];
  return projects.filter((p) => p !== '' && !known.has(p.toLowerCase()));
}

// ProjectChips is the requested projects, one chip each; a project that
// does not exist is marked.
export function ProjectChips({ projects, known }: { projects: string[]; known: Set<string> | null }) {
  if (projects.length === 0) return <span className="text-xs text-gray-400">—</span>;
  const missing = new Set(missingProjects(projects, known));
  return (
    <span className="flex flex-wrap gap-1">
      {projects.map((p) =>
        missing.has(p) ? (
          <span
            key={p}
            title="No such project"
            data-testid="missing-project"
            className="inline-flex items-center gap-1 rounded-sm bg-amber-50 px-1.5 py-0.5 font-mono text-[11px] text-amber-900 ring-1 ring-inset ring-amber-300"
          >
            {p}
            <span className="font-sans text-[10px] text-amber-700">no such project</span>
          </span>
        ) : (
          <span
            key={p}
            className="inline-flex rounded-sm bg-gray-100 px-1.5 py-0.5 font-mono text-[11px] text-gray-700 ring-1 ring-inset ring-gray-200"
          >
            {p}
          </span>
        ),
      )}
    </span>
  );
}

// ProposedAccount is the account an approval would give the person and
// the Unix account their jobs would run as.
export function ProposedAccount({ proposed }: { proposed?: AccessRequestProposed }) {
  if (!proposed) return <span className="text-xs text-gray-400">—</span>;
  const os =
    proposed.os_user === 'pool' ? (
      <>runs as a generic account</>
    ) : proposed.os_user && proposed.os_user === proposed.site_account ? (
      <>
        runs as their own account <span className="font-mono">{proposed.site_account}</span>
      </>
    ) : proposed.os_user ? (
      <>
        runs as <span className="font-mono">{proposed.os_user}</span>
      </>
    ) : (
      <>Unix account to be named on approval</>
    );
  return (
    <span className="text-xs text-gray-700">
      {proposed.account ? (
        <span className="block font-mono">{proposed.account}</span>
      ) : (
        <span className="block text-gray-500">No account suggested; name one on approval</span>
      )}
      {proposed.account && (
        <span className={`block ${proposed.existing_account ? 'text-amber-700' : 'text-gray-500'}`}>
          {proposed.existing_account ? 'Existing account: the identity is added to it' : 'New account'}
        </span>
      )}
      {!proposed.existing_account && <span className="block text-gray-500">{os}</span>}
    </span>
  );
}

// FIELD_LABEL names an edited field as the history shows it.
const FIELD_LABEL: Record<keyof AccessRequestValues, string> = {
  projects: 'Projects',
  default_project: 'Default project',
  account: 'Account',
  os_user: 'Unix account',
  comment: 'Comment',
};

// describeValue is one edited field's value as the history shows it.
export function describeValue(field: keyof AccessRequestValues, v: AccessRequestValues): string {
  switch (field) {
    case 'projects':
      return v.projects.length > 0 ? v.projects.join(', ') : 'none';
    case 'os_user':
      return v.os_user === 'pool' ? 'a generic account' : v.os_user || 'not chosen';
    default:
      return (v[field] as string | undefined) || 'not set';
  }
}

// RequestHistory is a request that administrators edited: what was asked
// for, then each edit, with who made it and when. Nothing for a request
// never edited.
export function RequestHistory({ req }: { req: AccessRequest }) {
  const edits = req.edits ?? [];
  if (edits.length === 0) return null;
  const requested = req.requested_projects ?? [];
  return (
    <details className="mt-1 text-xs text-gray-600" data-testid="request-history">
      <summary className="cursor-pointer">
        <span className="rounded-sm bg-sky-50 px-1 py-0.5 font-medium text-sky-800 ring-1 ring-inset ring-sky-200">edited</span>{' '}
        History
      </summary>
      <ol className="mt-1 space-y-1 border-l border-gray-200 pl-2">
        <li>
          <span className="font-medium">Requested</span>, {formatWhen(req.created_at)}: projects{' '}
          <span className="font-mono">{requested.length > 0 ? requested.join(', ') : 'none'}</span>
        </li>
        {edits.map((e) => (
          <li key={e.revision}>
            <span className="font-medium">Edited by {e.edited_by}</span>, {formatWhen(e.edited_at)}
            <ul className="pl-2">
              {e.changed.map((f) =>
                f === 'comment' ? (
                  <li key={f}>
                    {FIELD_LABEL[f]}: <span className="whitespace-pre-wrap break-words">{describeValue(f, e.after)}</span>
                  </li>
                ) : (
                  <li key={f}>
                    {FIELD_LABEL[f]}: <span className="font-mono">{describeValue(f, e.before)}</span> →{' '}
                    <span className="font-mono">{describeValue(f, e.after)}</span>
                  </li>
                ),
              )}
            </ul>
          </li>
        ))}
      </ol>
    </details>
  );
}
