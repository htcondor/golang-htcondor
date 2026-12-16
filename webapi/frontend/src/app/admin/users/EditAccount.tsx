'use client';

// The Users tab's Edit panel: an account's projects, default project,
// sign-in identities and expiration. The Unix account is shown and
// not changed.

import { useState } from 'react';
import { useMutation, useQuery } from '@tanstack/react-query';
import { accountEditApi, type AccountEditChanges, type AccountEditView } from '@/lib/adminAccountEdit';
import { Modal } from '@/components/Modal';

export function EditAccount({ account, onClose, onSaved }: { account: string; onClose: () => void; onSaved: () => void }) {
  const view = useQuery({ queryKey: ['admin', 'account-edit', account], queryFn: () => accountEditApi.get(account), retry: false });
  return (
    <Modal title={`Edit ${account}`} onClose={onClose}>
      {view.error ? (
        <p role="alert" className="text-sm text-red-600">
          {(view.error as Error).message}
        </p>
      ) : !view.data ? (
        <p className="text-sm text-gray-400">Loading…</p>
      ) : (
        <EditForm view={view.data} onClose={onClose} onSaved={onSaved} />
      )}
    </Modal>
  );
}

// localDay is d's date here, as a date input has it.
function localDay(d: Date): string {
  const two = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${two(d.getMonth() + 1)}-${two(d.getDate())}`;
}

// startingDay is the day the account expires: '' for never, null for one
// whose access has ended already.
function startingDay(view: AccountEditView): string | null {
  if (view.expired) return null;
  return view.expires_at ? localDay(new Date(view.expires_at)) : '';
}

// endOfDay is the last second of day here, or latest when that is sooner.
export function endOfDay(day: string, latest?: string): string {
  const end = new Date(`${day}T23:59:59`);
  const max = latest ? new Date(latest) : end;
  return (end > max ? max : end).toISOString();
}

// defaultDay is the day offered first: 30 days ahead, or the latest.
function defaultDay(view: AccountEditView): string {
  const d = new Date();
  d.setDate(d.getDate() + 30);
  const latest = view.max_expires_at ? new Date(view.max_expires_at) : d;
  return localDay(d > latest ? latest : d);
}

// changesFrom is what to send: the projects joined and left, the default
// project when it changed, the identities removed, and the expiration when
// its day changed ('' is never).
export function changesFrom(
  view: AccountEditView,
  projects: string[],
  defaultProject: string,
  identities: string[] = view.identities,
  expires: string | null = startingDay(view),
): AccountEditChanges {
  const was = new Set(view.projects);
  const now = new Set(projects);
  const out: AccountEditChanges = {};
  const add = projects.filter((p) => !was.has(p));
  const remove = view.projects.filter((p) => !now.has(p));
  if (add.length) out.add_projects = add;
  if (remove.length) out.remove_projects = remove;
  if (defaultProject !== (view.default_project ?? '')) out.default_project = defaultProject;
  const unlink = view.identities.filter((i) => !identities.includes(i));
  if (unlink.length) out.remove_identities = unlink;
  if (expires !== null && expires !== startingDay(view)) out.expires_at = expires === '' ? '' : endOfDay(expires, view.max_expires_at);
  return out;
}

function EditForm({ view, onClose, onSaved }: { view: AccountEditView; onClose: () => void; onSaved: () => void }) {
  const [projects, setProjects] = useState<string[]>(view.projects);
  const [defaultProject, setDefaultProject] = useState(view.default_project ?? '');
  const [identities, setIdentities] = useState<string[]>(view.identities);
  const startDay = startingDay(view);
  const [expires, setExpires] = useState(startDay);
  const lastDay = view.max_expires_at ? localDay(new Date(view.max_expires_at)) : '';
  const [adding, setAdding] = useState('');
  const changes = changesFrom(view, projects, defaultProject, identities, expires);
  const changed = Object.keys(changes).length > 0;
  const save = useMutation({
    mutationFn: () => accountEditApi.save(view.account, changes),
    onSuccess: () => {
      onSaved();
      onClose();
    },
  });
  const addable = view.available_projects.filter((p) => !projects.includes(p));
  const editable = !view.protected;
  return (
    <div className="space-y-4 text-sm">
      {view.protected && (
        <p role="note" className="rounded-sm border border-amber-200 bg-amber-50 p-2 text-xs text-amber-800">
          This account can&apos;t be edited: {view.protected}.
        </p>
      )}
      <section>
        <h3 className="text-xs font-medium text-gray-500">Unix account</h3>
        <p className="font-mono text-xs" data-testid="edit-os-user">
          {view.os_user || '—'}
          {view.generic && <span className="ml-1 font-sans text-gray-500">(generic)</span>}
        </p>
        <p className="text-xs text-gray-500">The Unix account of an existing account can&apos;t be changed.</p>
      </section>
      <section>
        <h3 className="text-xs font-medium text-gray-500">Projects</h3>
        {projects.length === 0 ? (
          <p className="text-xs text-gray-500">Not a member of any project.</p>
        ) : (
          <ul className="divide-y divide-gray-100" aria-label="Projects">
            {projects.map((p) => (
              <li key={p} className="flex items-center justify-between py-1">
                <span className="font-mono text-xs">{p}</span>
                {editable && (
                  <button
                    type="button"
                    className="rounded-sm border border-gray-300 px-2 py-0.5 text-xs"
                    aria-label={`Remove from ${p}`}
                    onClick={() => {
                      setProjects(projects.filter((x) => x !== p));
                      if (defaultProject === p) setDefaultProject('');
                    }}
                  >
                    Remove
                  </button>
                )}
              </li>
            ))}
          </ul>
        )}
        {editable && addable.length > 0 && (
          <div className="mt-2 flex items-center gap-2">
            <select
              aria-label="Project to add"
              className="rounded-sm border border-gray-300 px-2 py-1 text-xs"
              value={adding}
              onChange={(e) => setAdding(e.target.value)}
            >
              <option value="">Choose a project…</option>
              {addable.map((p) => (
                <option key={p} value={p}>
                  {p}
                </option>
              ))}
            </select>
            <button
              type="button"
              className="rounded-sm border border-gray-300 px-2 py-0.5 text-xs disabled:opacity-50"
              disabled={!adding}
              onClick={() => {
                setProjects([...projects, adding]);
                setAdding('');
              }}
            >
              Add
            </button>
          </div>
        )}
      </section>
      <section>
        <label className="block">
          <span className="text-xs font-medium text-gray-500">Default project</span>
          <select
            className="mt-1 block rounded-sm border border-gray-300 px-2 py-1 text-xs"
            value={defaultProject}
            disabled={!editable}
            onChange={(e) => setDefaultProject(e.target.value)}
          >
            <option value="">None</option>
            {projects.map((p) => (
              <option key={p} value={p}>
                {p}
              </option>
            ))}
          </select>
        </label>
      </section>
      <section>
        <h3 className="text-xs font-medium text-gray-500">Sign-in identities</h3>
        {view.identities.length === 0 ? (
          <p className="text-xs text-gray-500">None.</p>
        ) : (
          <ul className="divide-y divide-gray-100" aria-label="Sign-in identities">
            {view.identities.map((i) => {
              const kept = identities.includes(i);
              return (
                <li key={i} className="flex items-center justify-between gap-2 py-1">
                  <span className={`break-all font-mono text-xs ${kept ? '' : 'text-gray-400 line-through'}`}>{i}</span>
                  {editable && (
                    <button
                      type="button"
                      className="rounded-sm border border-gray-300 px-2 py-0.5 text-xs"
                      aria-label={kept ? `Remove identity ${i}` : `Keep identity ${i}`}
                      onClick={() => setIdentities(kept ? identities.filter((x) => x !== i) : [...identities, i])}
                    >
                      {kept ? 'Remove' : 'Keep'}
                    </button>
                  )}
                </li>
              );
            })}
          </ul>
        )}
        {identities.length < view.identities.length && (
          <p className="text-xs text-gray-500">A removed identity is signed out, and can request access again.</p>
        )}
      </section>
      {view.max_expires_at && (
        <section>
          <h3 className="text-xs font-medium text-gray-500">Expiration</h3>
          {view.expired && <p className="text-xs text-amber-700">This account&apos;s access has ended.</p>}
          <div className="mt-1 flex items-center gap-3 text-xs">
            <label className="flex items-center gap-1.5">
              <input
                type="checkbox"
                checked={expires === ''}
                disabled={!editable}
                onChange={(e) => setExpires(e.target.checked ? '' : startDay || defaultDay(view))}
              />
              Never
            </label>
            {expires !== '' && (
              <input
                type="date"
                aria-label="Expiration date"
                className="rounded-sm border border-gray-300 px-2 py-1 text-xs"
                value={expires ?? ''}
                min={localDay(new Date())}
                max={lastDay}
                disabled={!editable}
                onChange={(e) => setExpires(e.target.value || startDay)}
              />
            )}
          </div>
          {expires ? (
            <p className="text-xs text-gray-500">
              At the end of that day the account is disabled and signed out, whichever identity signed in. Running jobs keep running.
            </p>
          ) : (
            expires === '' &&
            startDay !== '' && (
              <p className="text-xs text-gray-500">
                The account stays enabled. If no other group admits the person, they can no longer use the web console.
              </p>
            )
          )}
        </section>
      )}
      {save.error && (
        <p role="alert" className="rounded-sm border border-red-200 bg-red-50 p-2 text-xs text-red-700">
          {(save.error as Error).message}
        </p>
      )}
      <div className="flex justify-end gap-2">
        <button type="button" className="rounded-sm border border-gray-300 px-3 py-1 text-xs" onClick={onClose}>
          Cancel
        </button>
        {editable && (
          <button
            type="button"
            className="rounded-sm bg-brand-600 px-3 py-1 text-xs text-white disabled:opacity-50"
            disabled={!changed || save.isPending}
            onClick={() => save.mutate()}
          >
            {save.isPending ? 'Saving…' : 'Save'}
          </button>
        )}
      </div>
    </div>
  );
}
