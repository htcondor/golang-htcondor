'use client';

// The Users tab's Edit panel: an account's projects, default project,
// sign-in identities and provisional access. The Unix account is shown and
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

// changesFrom is what to send: the projects joined and left, the default
// project when it changed, the identities removed, and whether provisional
// access ends.
export function changesFrom(
  view: AccountEditView,
  projects: string[],
  defaultProject: string,
  identities: string[] = view.identities,
  endProvisional = false,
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
  if (endProvisional) out.end_provisional = true;
  return out;
}

function EditForm({ view, onClose, onSaved }: { view: AccountEditView; onClose: () => void; onSaved: () => void }) {
  const [projects, setProjects] = useState<string[]>(view.projects);
  const [defaultProject, setDefaultProject] = useState(view.default_project ?? '');
  const [identities, setIdentities] = useState<string[]>(view.identities);
  const [endProvisional, setEndProvisional] = useState(false);
  const [adding, setAdding] = useState('');
  const changes = changesFrom(view, projects, defaultProject, identities, endProvisional);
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
      {view.provisional_expires && (
        <section>
          <h3 className="text-xs font-medium text-gray-500">Provisional access</h3>
          <p className="text-xs">
            Until {new Date(view.provisional_expires).toLocaleDateString()}, when the account is disabled.
          </p>
          {editable && (
            <label className="mt-1 flex items-center gap-2 text-xs">
              <input type="checkbox" checked={endProvisional} onChange={(e) => setEndProvisional(e.target.checked)} />
              End it now and leave the account enabled
            </label>
          )}
          {endProvisional && (
            <p className="text-xs text-gray-500">The person can then use the web console only if another group admits them.</p>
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
