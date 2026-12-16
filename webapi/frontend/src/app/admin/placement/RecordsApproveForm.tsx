'use client';

// Approve an access request whose approval writes the schedd's records
// (HTTP_API_ACCOUNT_DIRECTORY = records): the AP account, the OS account
// (the person's own, a generic one from the pool, or a specific free
// one), the projects, and how long provisional access lasts.

import { useState } from 'react';
import { useMutation, useQuery } from '@tanstack/react-query';
import {
  type AccessRequest,
  PlacementAdminError,
  type RecordsProposal,
  placementAdmin,
} from '@/lib/placementAdmin';
import { Field, Modal, inputClass } from './directoryShared';
import { AccountChoice, initialUnixAccount, unixOsUser } from './AccountChoice';
import { missingProjects, useProjectList } from './RequestDetails';
import { SignInDetails } from '@/components/SignInDetails';
import { DefaultProjectSelect, ProjectsField, addProject } from '@/components/ProjectsField';

const DAY_MS = 24 * 60 * 60 * 1000;

// daysUntil is how many whole days from now until iso, at least 1.
function daysUntil(iso: string, now: number): number {
  return Math.max(1, Math.round((Date.parse(iso) - now) / DAY_MS));
}

export function RecordsApproveForm({
  req,
  onClose,
  onDone,
  onResolve,
  resolving,
}: {
  req: AccessRequest;
  onClose: () => void;
  onDone: () => void;
  onResolve: () => void;
  resolving: boolean;
}) {
  const proposal = useQuery({
    queryKey: ['placement', 'requests', req.id, 'proposal'],
    queryFn: () => placementAdmin.requestProposal(req.id),
  });
  return (
    <Modal title="Approve access request" onClose={onClose}>
      {proposal.isLoading && <p className="text-sm text-gray-400">Loading…</p>}
      {proposal.error && (
        <p role="alert" className="text-sm text-red-600">
          {(proposal.error as Error).message}
        </p>
      )}
      {proposal.data && (
        <ApproveFields
          req={req}
          proposal={proposal.data}
          onClose={onClose}
          onDone={onDone}
          onResolve={onResolve}
          resolving={resolving}
        />
      )}
    </Modal>
  );
}

function ApproveFields({
  req,
  proposal,
  onClose,
  onDone,
  onResolve,
  resolving,
}: {
  req: AccessRequest;
  proposal: RecordsProposal;
  onClose: () => void;
  onDone: () => void;
  onResolve: () => void;
  resolving: boolean;
}) {
  const [now] = useState(() => Date.now());
  const maxDays = daysUntil(proposal.provisional_max_expires_at, now);
  // Starts from the request as it stands: an administrator's edit, if
  // there was one, else what was requested and the proposal.
  const current = req.current;
  const [account, setAccount] = useState(proposal.account ?? '');
  const [unix, setUnix] = useState(() => initialUnixAccount(proposal, current?.os_user));
  const [projects, setProjects] = useState(req.projects);
  const [draft, setDraft] = useState('');
  const [defaultProject, setDefaultProject] = useState(current?.default_project || (req.projects[0] ?? ''));
  const [days, setDays] = useState(daysUntil(proposal.provisional_expires_at, now));
  const [comment, setComment] = useState(current?.comment ?? '');
  const [attach, setAttach] = useState(false);

  const osUser = unixOsUser(unix, proposal);
  const approve = useMutation({
    mutationFn: () =>
      placementAdmin.approveRecordsRequest(req.id, {
        revision: req.revision,
        account: account.trim(),
        os_user: osUser,
        projects: addProject(projects, draft),
        default_project: defaultProject,
        expires_at: new Date(now + days * DAY_MS).toISOString(),
        comment: comment.trim(),
        attach_to_existing: attach,
      }),
    onSuccess: onDone,
  });
  const err = approve.error as PlacementAdminError | null;
  const projectList = useProjectList(true);
  const known = projectList ? new Set(projectList.map((p) => p.toLowerCase())) : null;
  const missing = missingProjects(projects, known);
  // Attaching keeps the existing account's Unix account.
  const noUnixAccount = !attach && osUser === '';
  // It also keeps the access the account has, unless that has ended.
  const ended = err?.accountExists ? err.accountEnded : proposal.existing_ended === true;
  const expires = !attach || ended;

  return (
    <form
      className="space-y-3"
      onSubmit={(e) => {
        e.preventDefault();
        approve.mutate();
      }}
    >
      <p className="text-sm text-gray-700">
        <span className="font-mono">{req.identity}</span>
        {req.display_name && <span className="text-gray-500"> ({req.display_name})</span>}
      </p>
      <SignInDetails claims={req.sign_in} open />
      {req.note && (
        <p className="rounded-sm border border-gray-200 bg-gray-50 p-2 text-xs text-gray-700">
          <span className="font-medium">Note: </span>
          <span className="whitespace-pre-wrap break-words">{req.note}</span>
        </p>
      )}
      <AccountChoice
        proposal={proposal}
        account={account}
        onAccount={setAccount}
        unix={unix}
        onUnix={setUnix}
        existingNote={
          proposal.existing_account &&
          !attach && (
            <p className="text-xs text-amber-700">
              This account exists already. Approving adds the identity to it once you confirm below.
            </p>
          )
        }
      />
      <ProjectsField
        label="Projects"
        labelClassName="block text-xs text-gray-700"
        inputClassName={inputClass}
        projects={projects}
        onProjects={(next) => {
          setProjects(next);
          if (defaultProject !== '' && !next.includes(defaultProject)) setDefaultProject(next[0] ?? '');
        }}
        draft={draft}
        onDraft={setDraft}
        suggestions={projectList ?? undefined}
        missing={missing}
      />
      <DefaultProjectSelect projects={projects} value={defaultProject} onChange={setDefaultProject} className={inputClass} />
      {missing.length > 0 && (
        <p className="text-xs text-amber-700" data-testid="missing-projects">
          No such project: <span className="font-mono">{missing.join(', ')}</span>. Approving creates{' '}
          {missing.length === 1 ? 'it' : 'them'}; remove any you do not want.
        </p>
      )}
      {expires ? (
        <Field label={`Provisional access, days (at most ${maxDays})`}>
          <input
            className={inputClass}
            type="number"
            min={1}
            max={maxDays}
            value={days}
            onChange={(e) => setDays(Number(e.target.value))}
            required
          />
        </Field>
      ) : (
        <p className="text-xs text-gray-600">The existing account keeps its access as it is. No expiration is added.</p>
      )}
      <Field label="Comment (optional)">
        <input className={inputClass} value={comment} onChange={(e) => setComment(e.target.value)} />
      </Field>
      {(proposal.existing_account || err?.accountExists) && (
        <label className="flex items-center gap-2 text-sm">
          <input type="checkbox" checked={attach} onChange={(e) => setAttach(e.target.checked)} />
          Attach this identity to the existing account <span className="font-mono">{account}</span>
        </label>
      )}
      {err && (
        <p role="alert" className="rounded-sm border border-red-200 bg-red-50 p-2 text-xs text-red-700">
          {err.message}
          {err.identityExists && (
            <span className="mt-1 block">
              If this person already has the access they asked for,{' '}
              <button type="button" onClick={onResolve} disabled={resolving} className="font-medium underline disabled:opacity-50">
                mark the request resolved
              </button>
              .
            </span>
          )}
        </p>
      )}
      <div className="flex justify-end gap-2 pt-2">
        <button type="button" onClick={onClose} className="rounded-sm border border-gray-300 px-3 py-1 text-sm text-gray-700 hover:bg-gray-50">
          Cancel
        </button>
        <button
          type="submit"
          disabled={approve.isPending || account.trim() === '' || noUnixAccount || (expires && (days < 1 || days > maxDays))}
          title={noUnixAccount ? 'Choose the Unix account jobs run as' : undefined}
          className="rounded-sm bg-brand-600 px-3 py-1 text-sm font-medium text-white hover:bg-brand-700 disabled:opacity-50"
        >
          {approve.isPending ? 'Working…' : 'Approve'}
        </button>
      </div>
    </form>
  );
}
