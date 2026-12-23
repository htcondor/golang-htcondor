"use client";

// OAuth2 client list.
//
// A dynamically registered client's id is "client_<unixnano>", which
// tells an admin nothing about what the client is or where it came
// from. The list therefore leads with whatever identity we can recover,
// in order of trustworthiness: the name the client registered under,
// then the operator's own note, and only then the generated id.
//
// Three provenance signals sit next to each other on purpose:
//   - origin  — how the client came to exist (registered itself, or we
//               seeded it). Absent means UNKNOWN, which is rendered as
//               its own state rather than as "not dynamic".
//   - last used — whether anyone still gets tokens through it. A client
//               that registered once and never came back is the churn
//               worth deleting.
//   - recent users — who it acts for.
//
// List-valued columns render through ChipList, which also keeps them
// readable now that the server hands back real arrays rather than
// comma-split JSON fragments.

import { useEffect, useRef, useState } from "react";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import {
  api,
  type AdminClient,
  type ClientScopeOption,
  type IntegrationCreated,
} from "@/lib/api";
import { ChipList } from "@/components/ChipList";
import { ConfirmButton } from "@/components/ConfirmButton";
import {
  ScrollableTable,
  SortableHeader,
  useSortState,
  useSortedRows,
} from "@/components/SortableTable";

type ClientSortKey = "client" | "type" | "lastUsed" | "created";

// Sorted on the value, not the rendered cell: "Last used" renders as a
// locale string, and ordering that text puts April before January.
function clientSortValue(c: AdminClient, key: ClientSortKey) {
  switch (key) {
    case "client":
      return c.name || c.id;
    case "type":
      return c.public ? "public" : "confidential";
    case "lastUsed":
      return c.last_used_at ? new Date(c.last_used_at) : undefined;
    case "created":
      return new Date(c.created_at);
  }
}

export default function AdminClientsPage() {
  const qc = useQueryClient();
  const [sort, setSort] = useSortState<ClientSortKey>("created");
  const { data, isLoading, error } = useQuery({
    queryKey: ["admin", "clients"],
    queryFn: api.admin.listClients,
  });

  const remove = useMutation({
    mutationFn: (id: string) => api.admin.deleteClient(id),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["admin", "clients"] });
      qc.invalidateQueries({ queryKey: ["admin", "tokens"] });
    },
  });

  const annotate = useMutation({
    mutationFn: ({ id, notes }: { id: string; notes: string }) =>
      api.admin.updateClientNotes(id, notes),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['admin', 'clients'] }),
  });

  const editPolicy = useMutation({
    mutationFn: ({ id, grant_types, service_subject }: {
      id: string;
      grant_types: string[];
      service_subject: string;
    }) => api.admin.updateClient(id, { grant_types, service_subject }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['admin', 'clients'] }),
  });

  const editScopes = useMutation({
    mutationFn: ({ id, scopes }: { id: string; scopes: string[] }) =>
      api.admin.updateClient(id, { scopes }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['admin', 'clients'] }),
  });

  // The create area is in one of three states: the "Create client" button,
  // the form, or the one-time result that replaces the form. Closing the
  // form unmounts it, which is what resets its fields.
  const [formOpen, setFormOpen] = useState(false);
  const [minted, setMinted] = useState<
    (IntegrationCreated & { origin?: string }) | null
  >(null);
  // The client created last stays highlighted in the list; reveal is the
  // one-time scroll to it once its credentials are dismissed.
  const [created, setCreated] = useState<string | null>(null);
  const [reveal, setReveal] = useState<string | null>(null);

  const create = useMutation({
    mutationFn: api.admin.createClient,
    onSuccess: (c) => {
      setMinted(c);
      setFormOpen(false);
      qc.invalidateQueries({ queryKey: ["admin", "clients"] });
    },
  });

  const [filter, setFilter] = useState("");
  const needle = filter.trim().toLowerCase();
  const matching = (data?.clients ?? []).filter(
    (c) =>
      needle === "" ||
      [
        c.id,
        c.name,
        c.notes,
        c.public ? "public" : "confidential",
        ...clientScopes(c),
        ...(c.grant_types ?? []),
      ]
        .filter(Boolean)
        .some((field) => String(field).toLowerCase().includes(needle)),
  );
  const clients = useSortedRows(matching, sort, clientSortValue);

  return (
    <div className="space-y-4 max-w-6xl">
      <div>
        <h1 className="text-2xl font-bold text-gray-900">OAuth2 Clients</h1>
        <p className="text-sm text-gray-500">
          Registered clients, including those created by dynamic
          registration. A client that has never obtained a token is
          registration churn and is safe to delete; deleting revokes all of
          its tokens.
        </p>
      </div>

      {minted ? (
        <MintedClient
          minted={minted}
          onDismiss={() => {
            setCreated(minted.id);
            setReveal(minted.id);
            setFilter("");
            setMinted(null);
          }}
        />
      ) : formOpen ? (
        <CreateClientForm
          scopeOptions={data?.scope_options ?? []}
          pending={create.isPending}
          error={create.error}
          onCreate={(body) => {
            if (!create.isPending) create.mutate(body);
          }}
          onCancel={() => {
            create.reset();
            setFormOpen(false);
          }}
        />
      ) : (
        <button
          type="button"
          onClick={() => {
            create.reset();
            setFormOpen(true);
          }}
          className="rounded-sm bg-blue-600 px-3 py-1.5 text-sm font-medium text-white hover:bg-blue-700"
        >
          Create client
        </button>
      )}

      {data && (data.clients?.length ?? 0) > 0 && (
        <input
          type="text"
          placeholder="Filter by name, id, note, type, scope or grant"
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
          className="rounded-sm border border-gray-300 px-2 py-1 text-sm w-80"
        />
      )}

      {isLoading && <p className="text-gray-400">Loading...</p>}
      {error && (
        <p className="text-red-600 text-sm">{(error as Error).message}</p>
      )}

      {data && clients.length === 0 && (
        <p className="text-gray-500 text-sm">
          {needle === "" ? "No clients registered." : "No clients match."}
        </p>
      )}

      {data && clients.length > 0 && (
        <ScrollableTable>
          <table className="min-w-full text-sm">
            <thead className="bg-gray-50 text-left text-xs uppercase tracking-wide text-gray-500">
              <tr>
                <SortableHeader label="Client" sortKey="client" sort={sort} onSort={setSort} />
                <SortableHeader label="Type" sortKey="type" sort={sort} onSort={setSort} />
                <th className="px-3 py-2">Grants</th>
                <SortableHeader label="Last used" sortKey="lastUsed" sort={sort} onSort={setSort} />
                <th className="px-3 py-2">Recent users</th>
                <th className="px-3 py-2">Scopes</th>
                <SortableHeader label="Created" sortKey="created" sort={sort} onSort={setSort} />
                <th className="px-3 py-2"></th>
              </tr>
            </thead>
            <tbody className="divide-y divide-gray-100">
              {clients.map((c) => (
                <ClientRow
                  key={c.id}
                  client={c}
                  highlighted={c.id === created}
                  reveal={c.id === reveal}
                  onRevealed={() => setReveal(null)}
                  onDelete={() => remove.mutate(c.id)}
                  deleteError={
                    remove.isError && remove.variables === c.id
                      ? (remove.error as Error).message
                      : undefined
                  }
                  onSaveNotes={(notes) => annotate.mutate({ id: c.id, notes })}
                  savingNotes={
                    annotate.isPending && annotate.variables?.id === c.id
                  }
                  notesError={
                    annotate.isError && annotate.variables?.id === c.id
                      ? (annotate.error as Error).message
                      : undefined
                  }
                  onSavePolicy={(grant_types, service_subject) =>
                    editPolicy.mutate({ id: c.id, grant_types, service_subject })
                  }
                  savingPolicy={
                    editPolicy.isPending && editPolicy.variables?.id === c.id
                  }
                  policyError={
                    editPolicy.variables?.id === c.id && editPolicy.isError
                      ? (editPolicy.error as Error).message
                      : undefined
                  }
                  scopeOptions={data?.scope_options ?? []}
                  onSaveScopes={(scopes, done) =>
                    editScopes.mutate({ id: c.id, scopes }, { onSuccess: done })
                  }
                  onEditScopes={() => editScopes.reset()}
                  savingScopes={
                    editScopes.isPending && editScopes.variables?.id === c.id
                  }
                  scopesError={
                    editScopes.isError && editScopes.variables?.id === c.id
                      ? (editScopes.error as Error).message
                      : undefined
                  }
                  busy={remove.isPending && remove.variables === c.id}
                />
              ))}
            </tbody>
          </table>
        </ScrollableTable>
      )}
    </div>
  );
}

// clientLabel is the best available human name, in descending order of
// trustworthiness. Falls back to the id, which is at least unique.
function clientLabel(client: AdminClient): string {
  return client.name?.trim() || client.notes?.trim().split('\n')[0] || client.id;
}

function ClientRow({
  client,
  highlighted,
  reveal,
  onRevealed,
  onDelete,
  deleteError,
  onSaveNotes,
  savingNotes,
  notesError,
  onSavePolicy,
  savingPolicy,
  policyError,
  scopeOptions,
  onSaveScopes,
  onEditScopes,
  savingScopes,
  scopesError,
  busy,
}: {
  client: AdminClient;
  highlighted: boolean;
  reveal: boolean;
  onRevealed: () => void;
  onDelete: () => void;
  deleteError?: string;
  onSaveNotes: (notes: string) => void;
  savingNotes: boolean;
  notesError?: string;
  onSavePolicy: (grantTypes: string[], serviceSubject: string) => void;
  savingPolicy: boolean;
  policyError?: string;
  scopeOptions: ClientScopeOption[];
  onSaveScopes: (scopes: string[], done: () => void) => void;
  onEditScopes: () => void;
  savingScopes: boolean;
  scopesError?: string;
  busy: boolean;
}) {
  const named = !!client.name?.trim();
  // The row may first render after the credentials panel is dismissed, if
  // the list refetch was still in flight, so the scroll waits for it here.
  const rowRef = useRef<HTMLTableRowElement>(null);
  useEffect(() => {
    if (!reveal) return;
    rowRef.current?.scrollIntoView?.({ block: "center" });
    rowRef.current?.focus({ preventScroll: true });
    onRevealed();
  }, [reveal, onRevealed]);
  return (
    <tr
      ref={rowRef}
      tabIndex={highlighted ? -1 : undefined}
      className={`align-top focus:outline-hidden ${highlighted ? "bg-amber-50" : "hover:bg-gray-50"}`}
    >
      <td className="px-3 py-2">
        {named ? (
          <>
            <div className="font-medium text-gray-900">{client.name}</div>
            <div className="font-mono text-xs text-gray-500">{client.id}</div>
          </>
        ) : (
          <div className="font-mono text-xs text-gray-700">{client.id}</div>
        )}
        <NotesEditor
          notes={client.notes ?? ''}
          saving={savingNotes}
          onSave={onSaveNotes}
        />
        {notesError && (
          <p role="alert" className="mt-1 max-w-xs text-[11px] text-red-600">
            Failed to save notes: {notesError}
          </p>
        )}
      </td>
      <td className="px-3 py-2">
        <div className="flex flex-col items-start gap-1">
          <Chip
            tone={client.public ? 'amber' : 'gray'}
            title={
              client.public
                ? 'No client secret; relies on PKCE and the redirect URI.'
                : 'Authenticates with a client secret.'
            }
          >
            {client.public ? 'public' : 'confidential'}
          </Chip>
          <OriginChip origin={client.origin} />
        </div>
      </td>
      {/* Grant types decide what the client can actually do, and one
          absence in particular is worth being able to see: a client
          without refresh_token gets access tokens only, so its users
          are sent through a full re-authorization every time one
          expires. That shows up as "why does this app keep asking me to
          sign in?", and this column is the evidence. */}
      <td className="px-3 py-2 text-xs text-gray-700">
        <GrantsEditor
          client={client}
          saving={savingPolicy}
          error={policyError}
          onSave={onSavePolicy}
        />
        <RefreshWarning blockedBy={client.refresh_blocked_by} />
      </td>
      <td className="px-3 py-2 text-xs">
        {client.last_used_at ? (
          <span
            className="text-gray-700"
            title={new Date(client.last_used_at).toLocaleString()}
          >
            {relativeTime(client.last_used_at)}
          </span>
        ) : (
          <span className="text-gray-400" title="No token has ever been issued to this client.">
            never
          </span>
        )}
      </td>
      <td className="px-3 py-2 text-xs">
        {client.recent_users && client.recent_users.length > 0 ? (
          <ul className="space-y-0.5">
            {client.recent_users.map((u) => (
              <li
                key={u.subject}
                className="font-mono text-gray-700"
                title={`Last token ${new Date(u.at).toLocaleString()}`}
              >
                {u.subject}
              </li>
            ))}
          </ul>
        ) : (
          <span className="text-gray-400">—</span>
        )}
      </td>
      <td className="px-3 py-2 text-xs text-gray-700">
        <ScopesEditor
          client={client}
          options={scopeOptions}
          saving={savingScopes}
          error={scopesError}
          onSave={onSaveScopes}
          onOpen={onEditScopes}
        />
      </td>
      <td className="px-3 py-2 text-xs text-gray-500">
        {new Date(client.created_at).toLocaleString()}
      </td>
      <td className="px-3 py-2 text-right">
        <ConfirmButton
          compact
          label="Delete"
          confirmLabel="Delete"
          onConfirm={onDelete}
          pending={busy}
          title={`Delete client "${clientLabel(client)}" — this revokes all of its tokens`}
        />
        {deleteError && (
          <p role="alert" className="mt-1 text-[11px] text-red-600">
            Failed to delete: {deleteError}
          </p>
        )}
      </td>
    </tr>
  );
}

// RefreshWarning surfaces a client that can never hold a refresh token.
//
// Nothing errors when this is misconfigured -- the client simply never
// receives a refresh token, and its users get sent through a full
// re-authorization every time an access token expires. That reaches an
// operator as "why does this app keep asking me to sign in?", with
// nothing in the logs to point at. The server works out the reason (it
// owns the OAuth semantics); this renders it.
function RefreshWarning({ blockedBy }: { blockedBy?: string[] }) {
  if (!blockedBy || blockedBy.length === 0) return null;
  return (
    <span
      className="mt-1 inline-flex rounded-full bg-amber-100 px-2 py-0.5 text-xs font-medium text-amber-900"
      title={`This client is missing ${blockedBy.join(" and ")}, so it never receives a refresh token. Its users re-authorize every time an access token expires.`}
    >
      cannot refresh
    </span>
  );
}

// OriginChip renders how the client came to exist. An absent origin is
// its own state: the row predates the field, so calling it "not
// dynamically registered" would assert something nobody recorded.
function OriginChip({ origin }: { origin?: string }) {
  if (origin === 'dynamic') {
    return (
      <Chip tone="blue" title="Registered itself through /mcp/oauth2/register (RFC 7591).">
        dynamic
      </Chip>
    );
  }
  if (origin === 'seeded') {
    return (
      <Chip tone="gray" title="Created by this server at startup.">
        built-in
      </Chip>
    );
  }
  return (
    <Chip
      tone="dashed"
      title="Registered before this server recorded client provenance. Not a claim that it was NOT dynamically registered — just that nobody wrote it down. Use notes to record what it is."
    >
      unknown
    </Chip>
  );
}

function Chip({
  tone,
  title,
  children,
}: {
  tone: 'gray' | 'amber' | 'blue' | 'dashed';
  title?: string;
  children: React.ReactNode;
}) {
  const cls =
    tone === 'amber'
      ? 'bg-amber-100 text-amber-800'
      : tone === 'blue'
        ? 'bg-blue-100 text-blue-800'
        : tone === 'dashed'
          ? 'border border-dashed border-gray-300 text-gray-500'
          : 'bg-gray-100 text-gray-700';
  return (
    <span
      title={title}
      className={`inline-flex rounded-full px-2 py-0.5 text-xs font-medium ${cls}`}
    >
      {children}
    </span>
  );
}

// EDITABLE_GRANTS is the set an admin may toggle here — the grants this server
// implements. device_code is a manual grant that is not per-client toggled, so
// it does not appear.
const EDITABLE_GRANTS: { value: string; label: string }[] = [
  { value: 'authorization_code', label: 'authorization_code' },
  { value: 'refresh_token', label: 'refresh_token' },
  { value: 'client_credentials', label: 'client_credentials' },
  { value: 'urn:ietf:params:oauth:grant-type:token-exchange', label: 'token_exchange' },
];

// CONFIDENTIAL_ONLY_GRANTS may not be given to a public client — they either
// authenticate with a secret or act on another principal's behalf. Kept in sync
// with the server's confidentialOnlyGrants.
const CONFIDENTIAL_ONLY_GRANTS = new Set([
  'client_credentials',
  'urn:ietf:params:oauth:grant-type:token-exchange',
]);

// GrantsEditor shows a client's permitted grant types and, on expand, lets an
// admin change them. client_credentials is disabled for a public client (it has
// no secret to authenticate the grant) and, when enabled, requires a service
// identity — the subject a client_credentials token asserts, which the schedd
// then authorizes. The server enforces the same rules; this just keeps the form
// from submitting an obviously-invalid combination.
function GrantsEditor({
  client,
  saving,
  error,
  onSave,
}: {
  client: AdminClient;
  saving: boolean;
  error?: string;
  onSave: (grantTypes: string[], serviceSubject: string) => void;
}) {
  const [editing, setEditing] = useState(false);
  const [grants, setGrants] = useState<string[]>([]);
  const [subject, setSubject] = useState('');

  if (!editing) {
    return (
      <button
        type="button"
        onClick={() => {
          // Seed drafts on entry (not via an effect syncing props — the row
          // re-renders after a save, and that cascade is what the lint rule
          // warns about).
          setGrants(client.grant_types ?? []);
          setSubject(client.service_subject ?? '');
          setEditing(true);
        }}
        className="block text-left"
        title="Edit permitted grant types"
      >
        <ChipList items={client.grant_types} max={4} />
        <span className="mt-0.5 block text-[11px] text-gray-400 hover:text-gray-600">
          edit grants
        </span>
      </button>
    );
  }

  const toggle = (g: string) =>
    setGrants((prev) => (prev.includes(g) ? prev.filter((x) => x !== g) : [...prev, g]));

  const hasClientCreds = grants.includes('client_credentials');
  const subjectMissing = hasClientCreds && subject.trim() === '';

  return (
    <div className="mt-1 max-w-xs space-y-1">
      {EDITABLE_GRANTS.map((g) => {
        const disabled = client.public && CONFIDENTIAL_ONLY_GRANTS.has(g.value);
        return (
          <label
            key={g.value}
            className={`flex items-center gap-1.5 text-xs ${disabled ? 'text-gray-300' : 'text-gray-700'}`}
            title={disabled ? `A public client cannot use ${g.label} (it has no secret to authenticate it).` : undefined}
          >
            <input
              type="checkbox"
              checked={grants.includes(g.value)}
              disabled={disabled}
              onChange={() => toggle(g.value)}
            />
            <span className="font-mono">{g.label}</span>
          </label>
        );
      })}

      {hasClientCreds && (
        <input
          type="text"
          value={subject}
          onChange={(e) => setSubject(e.target.value)}
          placeholder="service identity (IDTOKEN subject)"
          className="w-full rounded-sm border border-gray-300 px-2 py-1 text-xs focus:border-brand-400 focus:outline-hidden focus:ring-1 focus:ring-brand-400"
        />
      )}

      {error && <p className="text-[11px] text-red-600">{error}</p>}

      <div className="flex gap-2 pt-0.5">
        <button
          type="button"
          disabled={saving || grants.length === 0 || subjectMissing}
          onClick={() => {
            onSave(grants, subject.trim());
            setEditing(false);
          }}
          className="rounded-sm bg-brand-600 px-2 py-0.5 text-xs font-medium text-white hover:bg-brand-700 disabled:opacity-50"
          title={subjectMissing ? 'client_credentials needs a service identity' : undefined}
        >
          {saving ? 'Saving...' : 'Save'}
        </button>
        <button
          type="button"
          onClick={() => setEditing(false)}
          className="text-xs text-gray-500 hover:text-gray-800"
        >
          Cancel
        </button>
      </div>
    </div>
  );
}

// IDTOKEN_SCOPE is held according to the client's idtoken_allowed setting;
// the server lists it in scopes exactly when that is on, and takes it in an
// edited scope list as the same switch. scope_options leaves it out, so the
// editor adds it here. htcondor:project follows it and is not shown.
const IDTOKEN_SCOPE = 'htcondor:idtoken';
const PROJECT_SCOPE = 'htcondor:project';
const IDTOKEN_OPTION: ClientScopeOption = {
  scope: IDTOKEN_SCOPE,
  description:
    "HTCondor tool tokens: users get access tokens that condor_q, condor_submit and the other HTCondor tools accept.",
  default: true,
};

// clientScopes is what a client may request, htcondor:idtoken included
// when it may hold it.
function clientScopes(client: AdminClient): string[] {
  const rest = (client.scopes ?? []).filter(
    (s) => s !== IDTOKEN_SCOPE && s !== PROJECT_SCOPE,
  );
  return (client.idtoken_allowed ?? true) ? [...rest, IDTOKEN_SCOPE] : rest;
}

// ScopesEditor shows the scopes a client may request and, on expand, lets an
// admin change them: the scopes the create form offers, htcondor:idtoken, and
// any scope the client holds that is no longer offered, so it can be removed.
// The editor stays open until the server accepts the change.
function ScopesEditor({
  client,
  options,
  saving,
  error,
  onSave,
  onOpen,
}: {
  client: AdminClient;
  options: ClientScopeOption[];
  saving: boolean;
  error?: string;
  onSave: (scopes: string[], done: () => void) => void;
  // Called on opening the editor, to clear an earlier refusal.
  onOpen: () => void;
}) {
  const [editing, setEditing] = useState(false);
  const [draft, setDraft] = useState<string[]>([]);
  const current = clientScopes(client);

  const offered = [...options, IDTOKEN_OPTION];
  const titles = Object.fromEntries(offered.map((o) => [o.scope, o.description]));

  if (!editing) {
    return (
      <button
        type="button"
        onClick={() => {
          onOpen();
          setDraft(current);
          setEditing(true);
        }}
        className="block text-left"
        title="Edit scopes"
      >
        <ChipList items={current} max={current.length} tone="blue" titles={titles} />
        <span className="mt-0.5 block text-[11px] text-gray-400 hover:text-gray-600">
          edit scopes
        </span>
      </button>
    );
  }

  const all: ClientScopeOption[] = [
    ...offered,
    ...current
      .filter((s) => !offered.some((o) => o.scope === s))
      .map((s) => ({
        scope: s,
        description: 'No longer offered. Removing it cannot be undone here.',
        default: false,
      })),
  ];
  const order = all.map((o) => o.scope);
  const toggle = (scope: string) =>
    setDraft((prev) =>
      prev.includes(scope)
        ? prev.filter((x) => x !== scope)
        : // Kept in the list's order, so the request reads like the list.
          order.filter((x) => x === scope || prev.includes(x)),
    );
  const added = draft.filter((s) => !current.includes(s));
  const removed = current.filter((s) => !draft.includes(s));
  const unchanged = added.length === 0 && removed.length === 0;

  return (
    <div className="mt-1 max-w-xs space-y-1">
      {all.map((o) => {
        const checked = draft.includes(o.scope);
        return (
          <label
            key={o.scope}
            className="flex items-start gap-1.5 text-xs text-gray-700"
            title={o.description}
          >
            <input
              type="checkbox"
              checked={checked}
              disabled={saving}
              onChange={() => toggle(o.scope)}
              className="mt-0.5"
            />
            <span>
              <span className="font-mono">{o.scope}</span>
              {o.scope === IDTOKEN_SCOPE && (
                <>
                  {" "}
                  <span className="text-gray-500">HTCondor tool tokens</span>
                </>
              )}
              {checked && o.only_with && o.only_with.length > 0 && (
                <span className="block text-[11px] text-amber-800">
                  A login may request {o.scope} only alone or with{" "}
                  {o.only_with.join(" or ")}.
                </span>
              )}
            </span>
          </label>
        );
      })}

      {added.length > 0 && (
        <p className="text-[11px] text-gray-600">
          Existing grants keep their scopes. Users get {added.join(", ")} when
          they next authorize this client.
        </p>
      )}
      {removed.length > 0 && (
        <p className="text-[11px] text-amber-800">
          Grants holding {removed.join(", ")} stop refreshing, and their users
          must authorize again. Access tokens already issued work until they
          expire.
        </p>
      )}
      {error && (
        <p role="alert" className="text-[11px] text-red-600">
          Failed to save: {error}
        </p>
      )}

      <div className="flex gap-2 pt-0.5">
        <button
          type="button"
          disabled={saving || draft.length === 0 || unchanged}
          onClick={() => onSave(draft, () => setEditing(false))}
          className="rounded-sm bg-brand-600 px-2 py-0.5 text-xs font-medium text-white hover:bg-brand-700 disabled:opacity-50"
          title={draft.length === 0 ? 'A client needs at least one scope' : undefined}
        >
          {saving ? 'Saving...' : 'Save'}
        </button>
        <button
          type="button"
          disabled={saving}
          onClick={() => setEditing(false)}
          className="text-xs text-gray-500 hover:text-gray-800"
        >
          Cancel
        </button>
      </div>
    </div>
  );
}

// NotesEditor is an inline annotation field. Collapsed to a line of text
// (or an "add note" affordance) until clicked, so the common case of
// scanning the list is not a wall of textareas.
function NotesEditor({
  notes,
  saving,
  onSave,
}: {
  notes: string;
  saving: boolean;
  onSave: (notes: string) => void;
}) {
  const [editing, setEditing] = useState(false);
  const [draft, setDraft] = useState(notes);

  if (!editing) {
    return (
      <button
        type="button"
        onClick={() => {
          // Seed the draft on entry rather than tracking `notes` in an
          // effect: the row re-renders after a save, and syncing state
          // from props in an effect is exactly the cascade the lint
          // rule (and React) warn about.
          setDraft(notes);
          setEditing(true);
        }}
        className="mt-1 block max-w-xs text-left text-xs"
      >
        {notes ? (
          <span className="whitespace-pre-wrap text-gray-600 hover:text-gray-900">
            {notes}
          </span>
        ) : (
          <span className="text-gray-400 hover:text-gray-600">+ add note</span>
        )}
      </button>
    );
  }

  return (
    <div className="mt-1 max-w-xs">
      <textarea
        value={draft}
        onChange={(e) => setDraft(e.target.value)}
        rows={2}
        autoFocus
        placeholder="What is this client?"
        className="w-full rounded-sm border border-gray-300 px-2 py-1 text-xs focus:border-brand-400 focus:outline-hidden focus:ring-1 focus:ring-brand-400"
      />
      <div className="mt-1 flex gap-2">
        <button
          type="button"
          disabled={saving}
          onClick={() => {
            onSave(draft);
            setEditing(false);
          }}
          className="rounded-sm bg-brand-600 px-2 py-0.5 text-xs font-medium text-white hover:bg-brand-700 disabled:opacity-50"
        >
          {saving ? 'Saving...' : 'Save'}
        </button>
        <button
          type="button"
          onClick={() => setEditing(false)}
          className="text-xs text-gray-500 hover:text-gray-800"
        >
          Cancel
        </button>
      </div>
    </div>
  );
}

// relativeTime renders a coarse "how long ago". The underlying value is
// written on a debounced flush and is approximate by construction, so a
// precise timestamp would overstate what we know; the exact value is in
// the title attribute for anyone who wants it.
function relativeTime(iso: string): string {
  const then = new Date(iso).getTime();
  if (Number.isNaN(then)) return iso;
  const secs = Math.round((Date.now() - then) / 1000);
  if (secs < 0) return 'just now';
  if (secs < 90) return 'just now';
  const mins = Math.round(secs / 60);
  if (mins < 60) return `${mins}m ago`;
  const hours = Math.round(mins / 60);
  if (hours < 24) return `${hours}h ago`;
  const days = Math.round(hours / 24);
  if (days < 30) return `${days}d ago`;
  return new Date(iso).toLocaleDateString();
}

// CreateClientForm provisions a client an app cannot register for itself.
//
// Dynamic registration covers every client with a person on the other end, so
// what is left for an operator is the opposite case: a credential that acts
// on its own (client_credentials), one that acts for another principal (token
// exchange), or a service whose vendor wants an id and a secret pasted into a
// form rather than a discovery document.
//
// The grant checkboxes lead with those two, because an operator reaching for
// this form usually wants one of them -- a browser-flow client is better off
// registering itself.
const ADMIN_GRANTS: { grant: string; label: string; hint: string }[] = [
  {
    grant: "client_credentials",
    label: "client_credentials",
    hint: "Acts as itself, with no user. Needs a service subject.",
  },
  {
    grant: "urn:ietf:params:oauth:grant-type:token-exchange",
    label: "token exchange",
    hint: "Acts on another principal's behalf. Confidential clients only.",
  },
  {
    grant: "authorization_code",
    label: "authorization_code",
    hint: "The browser flow. Needs a redirect URI.",
  },
  { grant: "refresh_token", label: "refresh_token", hint: "Keeps a grant alive." },
];

function CreateClientForm({
  scopeOptions,
  onCreate,
  onCancel,
  pending,
  error,
}: {
  scopeOptions: ClientScopeOption[];
  onCreate: (body: {
    name: string;
    notes?: string;
    redirect_uris?: string[];
    grant_types?: string[];
    scopes?: string[];
    service_subject?: string;
    public?: boolean;
  }) => void;
  onCancel: () => void;
  pending: boolean;
  error: unknown;
}) {
  const [name, setName] = useState("");
  const [notes, setNotes] = useState("");
  const [redirect, setRedirect] = useState("");
  const [serviceSubject, setServiceSubject] = useState("");
  const [grants, setGrants] = useState<string[]>(["client_credentials"]);
  const [isPublic, setIsPublic] = useState(false);
  // null until the operator touches a scope, so the server's defaults apply
  // even when the options arrive after the form was opened.
  const [pickedScopes, setPickedScopes] = useState<string[] | null>(null);

  const toggle = (g: string) =>
    setGrants((cur) =>
      cur.includes(g) ? cur.filter((x) => x !== g) : [...cur, g],
    );

  const scopes =
    pickedScopes ?? scopeOptions.filter((o) => o.default).map((o) => o.scope);
  const toggleScope = (scope: string) =>
    setPickedScopes(
      scopes.includes(scope)
        ? scopes.filter((x) => x !== scope)
        : // Kept in the server's order, so the request reads like the list.
          scopeOptions
            .map((o) => o.scope)
            .filter((x) => x === scope || scopes.includes(x)),
    );
  const noScopes = scopeOptions.length > 0 && scopes.length === 0;

  const choosePublic = (pub: boolean) => {
    setIsPublic(pub);
    if (pub) {
      setGrants((cur) => cur.filter((g) => !CONFIDENTIAL_ONLY_GRANTS.has(g)));
    }
  };

  // Mirrors the server's refusal rather than replacing it: a
  // client_credentials client with no subject authenticates and then asserts
  // nobody, so every token it gets is refused downstream. Saying so before
  // the request is submitted saves an error nobody can act on.
  const needsSubject = grants.includes("client_credentials");
  const missingSubject = needsSubject && serviceSubject.trim() === "";
  const noGrants = grants.length === 0;

  // A refusal is shown beside the buttons, which may be below the fold of a
  // long form; each new error scrolls them back into view.
  const actionsRef = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (error != null) {
      actionsRef.current?.scrollIntoView?.({ block: "nearest" });
    }
  }, [error]);

  return (
    <div className="space-y-3 rounded-lg border border-gray-200 bg-gray-50 p-4">
      <p className="text-xs text-gray-600">
        For clients that cannot register themselves. Anything with a person on
        the other end can use dynamic registration instead, and a user&apos;s
        own integration belongs on their Connectors page.
      </p>

      <div className="grid gap-3 sm:grid-cols-2">
        <label className="block">
          <span className="text-xs font-medium text-gray-700">Name</span>
          <input
            type="text"
            value={name}
            onChange={(e) => setName(e.target.value)}
            className="mt-1 w-full rounded-sm border border-gray-300 px-2 py-1 text-sm text-gray-900"
          />
        </label>
        <label className="block">
          <span className="text-xs font-medium text-gray-700">
            Service subject
          </span>
          <input
            type="text"
            value={serviceSubject}
            onChange={(e) => setServiceSubject(e.target.value)}
            placeholder="ops@example.org"
            className="mt-1 w-full rounded-sm border border-gray-300 px-2 py-1 text-sm text-gray-900"
          />
          <span className="mt-1 block text-xs text-gray-500">
            The identity a client_credentials token asserts.
          </span>
        </label>
        <label className="block sm:col-span-2">
          <span className="text-xs font-medium text-gray-700">
            Redirect URI
          </span>
          <input
            type="text"
            value={redirect}
            onChange={(e) => setRedirect(e.target.value)}
            className="mt-1 w-full rounded-sm border border-gray-300 px-2 py-1 text-sm text-gray-900"
          />
          <span className="mt-1 block text-xs text-gray-500">
            Required for the browser and device flows; unused by a client that
            only acts as itself.
          </span>
        </label>
        <label className="block sm:col-span-2">
          <span className="text-xs font-medium text-gray-700">Notes</span>
          <input
            type="text"
            value={notes}
            onChange={(e) => setNotes(e.target.value)}
            placeholder="Why this client exists"
            className="mt-1 w-full rounded-sm border border-gray-300 px-2 py-1 text-sm text-gray-900"
          />
        </label>
      </div>

      <fieldset>
        <legend className="text-xs font-medium text-gray-700">
          Client type
        </legend>
        <div className="mt-1 space-y-1">
          <label className="flex items-start gap-2 text-sm">
            <input
              type="radio"
              name="client-type"
              checked={!isPublic}
              onChange={() => choosePublic(false)}
              className="mt-1"
            />
            <span>
              <span className="text-gray-900">Confidential</span>{" "}
              <span className="text-xs text-gray-500">Has a client secret.</span>
            </span>
          </label>
          <label className="flex items-start gap-2 text-sm">
            <input
              type="radio"
              name="client-type"
              checked={isPublic}
              onChange={() => choosePublic(true)}
              className="mt-1"
            />
            <span>
              <span className="text-gray-900">Public</span>{" "}
              <span className="text-xs text-gray-500">
                No client secret. For native and browser apps.
              </span>
            </span>
          </label>
        </div>
      </fieldset>

      <fieldset>
        <legend className="text-xs font-medium text-gray-700">
          Grant types
        </legend>
        <div className="mt-1 space-y-1">
          {ADMIN_GRANTS.map((g) => {
            const disabled = isPublic && CONFIDENTIAL_ONLY_GRANTS.has(g.grant);
            return (
              <label
                key={g.grant}
                className={`flex items-start gap-2 text-sm ${disabled ? "opacity-50" : ""}`}
              >
                <input
                  type="checkbox"
                  checked={grants.includes(g.grant)}
                  disabled={disabled}
                  onChange={() => toggle(g.grant)}
                  className="mt-1"
                />
                <span>
                  <span className="font-mono text-xs text-gray-900">
                    {g.label}
                  </span>{" "}
                  <span className="text-xs text-gray-500">
                    {disabled ? "Confidential clients only." : g.hint}
                  </span>
                </span>
              </label>
            );
          })}
        </div>
      </fieldset>

      {scopeOptions.length > 0 && (
        <fieldset>
          <legend className="text-xs font-medium text-gray-700">Scopes</legend>
          <p className="text-xs text-gray-500">What the client may request.</p>
          <div className="mt-1 space-y-1">
            {scopeOptions.map((o) => {
              const checked = scopes.includes(o.scope);
              return (
                <label key={o.scope} className="flex items-start gap-2 text-sm">
                  <input
                    type="checkbox"
                    checked={checked}
                    onChange={() => toggleScope(o.scope)}
                    className="mt-1"
                  />
                  <span>
                    <span className="font-mono text-xs text-gray-900">
                      {o.scope}
                    </span>{" "}
                    <span className="text-xs text-gray-500">{o.description}</span>
                    {o.restriction && (
                      <span className="block text-[11px] text-gray-500">
                        {o.restriction}
                      </span>
                    )}
                    {checked && o.only_with && o.only_with.length > 0 && (
                      <span className="block text-xs text-amber-800">
                        A login may request {o.scope} only alone or with{" "}
                        {o.only_with.join(" or ")}.
                      </span>
                    )}
                  </span>
                </label>
              );
            })}
          </div>
        </fieldset>
      )}

      {noGrants && (
        <p className="rounded-sm border border-amber-200 bg-amber-50 px-3 py-2 text-xs text-amber-800">
          Choose at least one grant type.
        </p>
      )}
      {noScopes && (
        <p className="rounded-sm border border-amber-200 bg-amber-50 px-3 py-2 text-xs text-amber-800">
          Choose at least one scope.
        </p>
      )}
      {missingSubject && (
        <p className="rounded-sm border border-amber-200 bg-amber-50 px-3 py-2 text-xs text-amber-800">
          A client_credentials client needs a service subject, or its tokens
          assert nobody and are refused downstream.
        </p>
      )}
      <div ref={actionsRef} className="scroll-mb-4 space-y-3">
        {error != null && (
          <p
            role="alert"
            className="rounded-sm border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700"
          >
            {(error as Error).message}
          </p>
        )}

        <div className="flex gap-2">
          <button
            type="button"
            aria-busy={pending}
            onClick={() =>
              onCreate({
                name: name.trim(),
                notes: notes.trim() || undefined,
                redirect_uris: redirect.trim() ? [redirect.trim()] : undefined,
                grant_types: grants,
                scopes: scopeOptions.length > 0 ? scopes : undefined,
                public: isPublic,
                service_subject: serviceSubject.trim() || undefined,
              })
            }
            disabled={
              pending ||
              name.trim() === "" ||
              missingSubject ||
              noGrants ||
              noScopes
            }
            className="rounded-sm bg-blue-600 px-3 py-1.5 text-sm font-medium text-white hover:bg-blue-700 disabled:opacity-50"
          >
            {pending ? "Creating..." : "Create"}
          </button>
          <button
            type="button"
            onClick={onCancel}
            disabled={pending}
            className="rounded-sm border border-gray-300 bg-white px-3 py-1.5 text-sm text-gray-700 hover:bg-gray-50 disabled:opacity-50"
          >
            Cancel
          </button>
        </div>
      </div>
    </div>
  );
}

// MintedClient shows the credentials once, in place of the form. Same
// reasoning as the API key page: dismissed by hand, so a fumbled copy is
// recoverable until the operator says they are done. It takes focus when it
// appears, because the Create button that was pressed is gone and the panel
// may start above the fold.
function MintedClient({
  minted,
  onDismiss,
}: {
  minted: IntegrationCreated & { origin?: string };
  onDismiss: () => void;
}) {
  const [copied, setCopied] = useState<string | null>(null);
  const copy = async (what: string, value: string) => {
    try {
      await navigator.clipboard.writeText(value);
      setCopied(what);
      setTimeout(() => setCopied(null), 2000);
    } catch {
      // Refused on an insecure origin; the fields stay selectable.
    }
  };
  const sectionRef = useRef<HTMLElement>(null);
  const headingRef = useRef<HTMLHeadingElement>(null);
  useEffect(() => {
    sectionRef.current?.scrollIntoView?.({ block: "start" });
    headingRef.current?.focus({ preventScroll: true });
  }, []);
  const fields: [string, string][] = [["Client ID", minted.id]];
  if (minted.client_secret) fields.push(["Client secret", minted.client_secret]);
  if (minted.endpoints) {
    fields.push(["Authorization URL", minted.endpoints.authorization_endpoint]);
    fields.push(["Token URL", minted.endpoints.token_endpoint]);
  }

  return (
    <section
      ref={sectionRef}
      aria-labelledby="minted-client-heading"
      className="scroll-mt-16 space-y-2 rounded-lg border border-amber-300 bg-amber-50 p-4"
    >
      <h2
        id="minted-client-heading"
        ref={headingRef}
        tabIndex={-1}
        className="text-sm font-semibold text-amber-900 focus:outline-hidden"
      >
        Created {minted.name ? `"${minted.name}"` : "client"}
      </h2>
      <p className="text-xs text-amber-800">
        {minted.client_secret
          ? "Copy the secret now. It is never shown again; losing it means replacing the client."
          : "A public client, so no secret was issued."}
      </p>
      <dl className="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-xs text-amber-900">
        <dt className="font-medium">Type</dt>
        <dd>{minted.public ? "public" : "confidential"}</dd>
        {minted.grant_types && minted.grant_types.length > 0 && (
          <>
            <dt className="font-medium">Grant types</dt>
            <dd className="font-mono">{minted.grant_types.join(" ")}</dd>
          </>
        )}
        {minted.scopes && minted.scopes.length > 0 && (
          <>
            <dt className="font-medium">Scopes</dt>
            <dd className="font-mono">{minted.scopes.join(" ")}</dd>
          </>
        )}
      </dl>
      {fields.map(([label, value]) => (
        <label key={label} className="block">
          <span className="text-xs font-medium text-amber-900">{label}</span>
          <span className="mt-1 flex gap-2">
            <input
              type="text"
              readOnly
              value={value}
              onFocus={(e) => e.currentTarget.select()}
              className="flex-1 rounded-sm border border-amber-300 bg-white px-2 py-1 font-mono text-xs text-gray-900"
            />
            <button
              type="button"
              aria-label={`Copy ${label}`}
              onClick={() => copy(label, value)}
              className="rounded-sm border border-amber-400 bg-white px-3 py-1 text-xs font-medium text-amber-900 hover:bg-amber-100"
            >
              {copied === label ? "Copied!" : "Copy"}
            </button>
          </span>
        </label>
      ))}
      <button
        type="button"
        onClick={onDismiss}
        className="rounded-sm bg-amber-600 px-3 py-1 text-xs font-medium text-white hover:bg-amber-700"
      >
        Done
      </button>
    </section>
  );
}
