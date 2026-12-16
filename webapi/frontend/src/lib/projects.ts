// The projects API (/api/v1/projects): projects on the schedd's project
// records, with members, leads and the access requests naming them.

import { ApiError } from "./api";

export interface ProjectMember {
  account: string;
  role: "member" | "lead";
  expires_at?: string;
  added_by?: string;
  added_at?: string;
  account_state?: "enabled" | "disabled" | "missing" | "";
  provisional_expires?: string;
  // Whether the record's _htc_Members lists the account.
  listed: boolean;
}

export interface UsageCounts {
  slot_seconds: number;
  launched: number;
  failed_to_start: number;
  requeued: number;
  held: number;
}

// The schedd's per-project usage: the last day, and the completed days
// before it.
export interface ProjectUsage {
  last_day: UsageCounts;
  days: number;
  past_days: UsageCounts;
}

export interface Project {
  name: string;
  description?: string;
  enabled: boolean;
  disable_reason?: string;
  members: number;
  leads: string[];
  running: number;
  idle: number;
  held?: number;
  expiring: number;
  // Pending access requests naming the project, on the rows whose
  // requests this session may approve.
  pending_requests?: number;
  // The schedd's usage counters, when it publishes any.
  usage?: ProjectUsage;
  member_list?: ProjectMember[];
  invalid_name?: boolean;
  // When and by whom htcondor-api created the project record.
  created_at?: string;
  created_by?: string;
  role: "admin" | "lead" | "member";
}

export interface ProjectRequest {
  id: number;
  identity: string;
  display_name?: string;
  email?: string;
  projects: string[];
  note?: string;
  created_at: string;
  suggested_account?: string;
  sign_in?: Record<string, string>;
  // "join": an existing account asking to join; account names it.
  // "access": somebody without an account.
  kind?: "access" | "join";
  account?: string;
  // How many times an administrator edited it.
  revision?: number;
  // What an approval starts from: an administrator's edit, if any.
  current?: { account?: string };
}

// The caller and a project: whether they are in it, and their latest
// request to join it.
export interface ProjectJoinState {
  project: string;
  member: boolean;
  request: {
    id: number;
    status: "pending" | "approved" | "denied" | "withdrawn";
    note?: string;
    created_at: string;
    decided_at?: string;
    reason?: string;
  } | null;
}

// A pending request under one project this session may approve it for.
export interface QueuedProjectRequest extends ProjectRequest {
  project: string;
}

// The queue's query keys: under "projects", so that whatever refreshes
// the projects refreshes the queue, and never a project's name.
export const PROJECT_QUEUE_KEY = ["projects", { queue: "rows" }] as const;
export const PROJECT_QUEUE_COUNT_KEY = ["projects", { queue: "count" }] as const;

const QUEUE = "/api/v1/project-requests";

const BASE = "/api/v1/projects";

async function request<T>(url: string, init?: RequestInit): Promise<T> {
  const res = await fetch(url, {
    ...init,
    credentials: "include",
    headers: { "Content-Type": "application/json", "X-Requested-With": "XMLHttpRequest", ...init?.headers },
  });
  if (!res.ok) {
    const body = await res.json().catch(() => ({}));
    throw new ApiError(res.status, body.message || body.error || res.statusText);
  }
  if (res.status === 204) return undefined as T;
  return res.json();
}

const p = (name: string) => `${BASE}/${encodeURIComponent(name)}`;

export const projectsApi = {
  list: (): Promise<{ projects: Project[]; admin: boolean }> => request(BASE),
  get: (name: string): Promise<Project> => request(p(name)),
  create: (name: string, description: string): Promise<Project> =>
    request(BASE, { method: "POST", body: JSON.stringify({ name, description }) }),
  update: (name: string, change: { description?: string; enabled?: boolean; disable_reason?: string }): Promise<Project> =>
    request(p(name), { method: "PATCH", body: JSON.stringify(change) }),
  remove: (name: string): Promise<void> => request(p(name), { method: "DELETE" }),
  addMember: (name: string, account: string, expiresAt?: string): Promise<void> =>
    request(`${p(name)}/members`, {
      method: "POST",
      body: JSON.stringify(expiresAt ? { account, expires_at: expiresAt } : { account }),
    }),
  setMemberExpiry: (name: string, account: string, expiresAt?: string): Promise<void> =>
    request(`${p(name)}/members/${encodeURIComponent(account)}`, {
      method: "PUT",
      body: JSON.stringify(expiresAt ? { expires_at: expiresAt } : {}),
    }),
  removeMember: (name: string, account: string): Promise<void> =>
    request(`${p(name)}/members/${encodeURIComponent(account)}`, { method: "DELETE" }),
  extendAccess: (name: string, account: string, days: number): Promise<void> =>
    request(`${p(name)}/members/${encodeURIComponent(account)}/access`, { method: "POST", body: JSON.stringify({ days }) }),
  appointLead: (name: string, account: string): Promise<void> =>
    request(`${p(name)}/leads`, { method: "POST", body: JSON.stringify({ account }) }),
  removeLead: (name: string, account: string): Promise<void> =>
    request(`${p(name)}/leads/${encodeURIComponent(account)}`, { method: "DELETE" }),
  requests: async (name: string): Promise<ProjectRequest[]> =>
    (await request<{ requests: ProjectRequest[] }>(`${p(name)}/requests`)).requests,
  // approve adds the person to this project only and closes the request.
  // With revision, it is refused when the request was edited since.
  approve: (name: string, id: number, revision?: number): Promise<void> =>
    request(`${p(name)}/requests/${id}/approve`, { method: "POST", body: JSON.stringify({ revision }) }),
  // The pending requests this session may approve, across projects.
  queue: (): Promise<{ requests: QueuedProjectRequest[]; count: number }> => request(QUEUE),
  queueCount: async (): Promise<number> => (await request<{ count: number }>(`${QUEUE}/count`)).count,
  // deny denies a join request; the requester sees the reason.
  deny: (name: string, id: number, reason: string): Promise<void> =>
    request(`${p(name)}/requests/${id}/deny`, { method: "POST", body: JSON.stringify({ reason }) }),
  // The caller's own request to join the project.
  joinState: (name: string): Promise<ProjectJoinState> => request(`${p(name)}/join`),
  join: (name: string, note: string): Promise<ProjectJoinState> =>
    request(`${p(name)}/join`, { method: "POST", body: JSON.stringify({ note }) }),
  withdrawJoin: (name: string): Promise<ProjectJoinState> => request(`${p(name)}/join`, { method: "DELETE" }),
};

// projectJobsConstraint selects the jobs submitted under project.
export function projectJobsConstraint(project: string): string {
  return `ProjectName == "${project.replace(/\\/g, "\\\\").replace(/"/g, '\\"')}"`;
}

// soon reports whether iso is within days from now.
export function within(iso: string | undefined, days: number, now = Date.now()): boolean {
  if (!iso) return false;
  const t = Date.parse(iso);
  return t > now && t - now <= days * 24 * 60 * 60 * 1000;
}
