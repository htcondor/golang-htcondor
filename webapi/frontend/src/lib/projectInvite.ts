// Project invite links: /access?project=NAME, which starts the access
// request form with the project named.

import { MAX_PROJECT_LENGTH, MAX_PROJECTS } from "@/components/PlacementAccessRequest";

const INVITE_NAME = /^[A-Za-z0-9_-]+$/;

// invitableProjectName reports whether an invite link can name project.
export function invitableProjectName(name: string): boolean {
  return name.length <= MAX_PROJECT_LENGTH && INVITE_NAME.test(name);
}

// inviteURL is the invite link for project on the site at origin.
export function inviteURL(origin: string, project: string): string {
  return `${origin}/access?project=${encodeURIComponent(project)}`;
}

// invitedProjects reads the projects an invite link names: every project
// parameter, each one or a comma-separated list. Names an invite cannot
// carry are dropped, as are repeats (ignoring case) and any past
// MAX_PROJECTS.
export function invitedProjects(params: Pick<URLSearchParams, "getAll"> | null | undefined): string[] {
  const out: string[] = [];
  for (const value of params?.getAll("project") ?? []) {
    for (const raw of value.split(",")) {
      const name = raw.trim();
      if (!invitableProjectName(name)) continue;
      if (out.some((x) => x.toLowerCase() === name.toLowerCase())) continue;
      if (out.length >= MAX_PROJECTS) return out;
      out.push(name);
    }
  }
  return out;
}
