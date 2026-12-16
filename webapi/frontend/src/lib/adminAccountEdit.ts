// Editing an existing account on the records:
// /api/v1/admin/users/{account}/edit.

import { ApiError } from "./api";

export interface AccountEditView {
  account: string;
  enabled: boolean;
  os_user?: string;
  generic?: boolean;
  default_project?: string;
  projects: string[];
  available_projects: string[];
  identities: string[];
  // When the account expires and is disabled.
  expires_at?: string;
  // It has expired, or its provisional access was revoked.
  expired?: boolean;
  // The latest expiration that may be set; absent when none can be.
  max_expires_at?: string;
  // Why the account may not be edited, when it may not.
  protected?: string;
}

export interface AccountEditChanges {
  add_projects?: string[];
  remove_projects?: string[];
  // Absent: unchanged; "": cleared.
  default_project?: string;
  remove_identities?: string[];
  // Absent: unchanged; "": cleared, with the account left enabled.
  expires_at?: string;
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
  return res.json();
}

const editUrl = (name: string) => `/api/v1/admin/users/${encodeURIComponent(name)}/edit`;

export const accountEditApi = {
  get: (name: string): Promise<AccountEditView> => request(editUrl(name)),
  save: (name: string, changes: AccountEditChanges): Promise<AccountEditView> =>
    request(editUrl(name), { method: "POST", body: JSON.stringify(changes) }),
};
