'use client';

// ProjectSwitcher picks the project a placement-assigned account's work is
// charged to. Shown only when there is a choice: more than one project, or,
// for a session that may select none (optional), any project. A session
// with no project selected shows none selected: where one is required, it
// asks for one instead.

import { useMutation, useQueryClient } from '@tanstack/react-query';
import { api } from '@/lib/api';

export function ProjectSwitcher({
  projects,
  project,
  optional,
}: {
  projects: string[];
  project?: string;
  // The session may select no project; its tokens then name none.
  optional?: boolean;
}) {
  const qc = useQueryClient();
  const choose = useMutation({
    mutationFn: (p: string) => api.placement.setProject(p),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['session'] }),
  });
  if (projects.length < (optional ? 1 : 2)) return null;
  return (
    <label className="mt-2 block text-[11px] text-gray-400">
      Project
      <select
        value={project ?? ''}
        disabled={choose.isPending}
        onChange={(e) => choose.mutate(e.target.value)}
        className="mt-0.5 block w-full rounded-sm border border-white/10 bg-ink-950 px-1 py-0.5 text-xs text-gray-200"
      >
        {optional && <option value="">No project</option>}
        {!optional && !project && (
          <option value="" disabled>
            Choose a project
          </option>
        )}
        {projects.map((p) => (
          <option key={p} value={p}>
            {p}
          </option>
        ))}
      </select>
      {!optional && !project && (
        <span role="alert" className="mt-1 block text-amber-300">
          Choose a project to continue.
        </span>
      )}
      {choose.isError && (
        <span className="mt-1 block text-red-300">{(choose.error as Error).message}</span>
      )}
    </label>
  );
}
