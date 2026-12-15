// The admin Users API: owner records on the schedd (/api/v1/admin/users)
// and the generic OS account pool (/api/v1/admin/generic-accounts).

import { ApiError } from "./api";
import type { GenericPoolState } from "./placementAdmin";

export interface UserRow {
  name: string;
  found: boolean;
  enabled: boolean;
  disable_reason?: string;
  stats?: Record<string, number>;
  os_user?: string;
  identities?: string[];
  default_project?: string;
  provisional_expires?: string;
  // The record's creation and approval metadata, when htcondor-api made it.
  created_at?: string;
  created_by?: string;
  approved_at?: string;
  approved_by?: string;
  generic?: boolean;
}

export interface QuarantineRow {
  os_user: string;
  account: string;
  retired_by?: string;
  retired_at: string;
  release_at?: string;
}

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

const u = (name: string) => `/api/v1/admin/users/${encodeURIComponent(name)}`;

export const usersApi = {
  list: async (): Promise<UserRow[]> => (await request<{ users: UserRow[] }>("/api/v1/admin/users")).users,
  // reason, on a suspend, is recorded as the disable reason.
  setSuspended: (name: string, suspended: boolean, reason?: string): Promise<UserRow> =>
    request(`${u(name)}/${suspended ? "suspend" : "unsuspend"}`, {
      method: "POST",
      ...(suspended && reason ? { body: JSON.stringify({ reason }) } : {}),
    }),
  retire: (name: string): Promise<{ pending: boolean; quarantined: boolean; os_user?: string }> =>
    request(`${u(name)}/retire`, { method: "POST" }),
  genericAccounts: (): Promise<{ pool: GenericPoolState; quarantine: QuarantineRow[] }> =>
    request("/api/v1/admin/generic-accounts"),
  markCleaned: (osUser: string): Promise<void> =>
    request(`/api/v1/admin/generic-accounts/${encodeURIComponent(osUser)}/cleaned`, { method: "POST" }),
};
