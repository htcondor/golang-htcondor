'use client';

// Pieces of an access request as the Requests tab and the approval form
// show it: the requested projects, marked when there is no such project,
// and the account an approval would create or attach to.

import { useQuery } from '@tanstack/react-query';
import type { AccessRequestProposed } from '@/lib/placementAdmin';
import { projectsApi } from '@/lib/projects';

// useProjectNames is the access point's project names, lower-cased, from
// the projects list; null until it is read, or when it cannot be.
export function useProjectNames(enabled: boolean): Set<string> | null {
  const list = useQuery({ queryKey: ['projects'], queryFn: projectsApi.list, enabled, retry: false });
  if (!enabled || !list.data) return null;
  return new Set(list.data.projects.map((p) => p.name.toLowerCase()));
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
    proposed.site_account ? (
      <>
        runs as their own account <span className="font-mono">{proposed.site_account}</span>
      </>
    ) : proposed.os_user === 'pool' ? (
      <>runs as a generic account</>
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
