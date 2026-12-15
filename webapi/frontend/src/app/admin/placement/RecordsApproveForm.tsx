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
import { missingProjects, useProjectNames } from './RequestDetails';
import { SignInDetails } from '@/components/SignInDetails';

const DAY_MS = 24 * 60 * 60 * 1000;

type OsChoice = 'site' | 'pool' | 'pick' | 'named';

// daysUntil is how many whole days from now until iso, at least 1.
function daysUntil(iso: string, now: number): number {
  return Math.max(1, Math.round((Date.parse(iso) - now) / DAY_MS));
}

// splitProjects reads a comma- or space-separated project list.
export function splitProjects(text: string): string[] {
  const out: string[] = [];
  for (const p of text.split(/[\s,]+/)) {
    if (p && !out.includes(p)) out.push(p);
  }
  return out;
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
  const hasPool = !!proposal.pool;
  const [account, setAccount] = useState(proposal.account ?? '');
  const [osChoice, setOsChoice] = useState<OsChoice>(proposal.site_account ? 'site' : hasPool ? 'pool' : 'named');
  const [picked, setPicked] = useState(proposal.pool?.free_names?.[0] ?? '');
  const [named, setNamed] = useState('');
  const [verified, setVerified] = useState(false);
  const [projects, setProjects] = useState(req.projects.join(', '));
  const [defaultProject, setDefaultProject] = useState(req.projects[0] ?? '');
  const [days, setDays] = useState(daysUntil(proposal.provisional_expires_at, now));
  const [comment, setComment] = useState('');
  const [attach, setAttach] = useState(false);

  const osUser =
    osChoice === 'site'
      ? (proposal.site_account ?? '')
      : osChoice === 'pick'
        ? picked
        : osChoice === 'named'
          ? named.trim()
          : hasPool
            ? 'pool'
            : '';
  const approve = useMutation({
    mutationFn: () =>
      placementAdmin.approveRecordsRequest(req.id, {
        account: account.trim(),
        os_user: osUser,
        os_user_verified: osChoice === 'named' && verified,
        projects: splitProjects(projects),
        default_project: defaultProject.trim(),
        expires_at: new Date(now + days * DAY_MS).toISOString(),
        comment: comment.trim(),
        attach_to_existing: attach,
      }),
    onSuccess: onDone,
  });
  const err = approve.error as PlacementAdminError | null;
  const knownProjects = useProjectNames(true);
  const chosenProjects = splitProjects(projects);
  if (defaultProject.trim() !== '' && !chosenProjects.includes(defaultProject.trim())) chosenProjects.push(defaultProject.trim());
  const missing = missingProjects(chosenProjects, knownProjects);
  const exhausted = hasPool && proposal.pool!.free === 0;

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
      <Field label="Access point account">
        <input className={inputClass} value={account} onChange={(e) => setAccount(e.target.value)} placeholder="user@domain" required />
      </Field>
      {proposal.existing_account && !attach && (
        <p className="text-xs text-amber-700">This account exists already. Approving adds the identity to it once you confirm below.</p>
      )}
      <fieldset className="space-y-1 text-sm">
        <legend className="text-xs font-medium text-gray-600">Unix account jobs run as</legend>
        {proposal.site_account && (
          <label className="flex items-center gap-2">
            <input type="radio" name="os" checked={osChoice === 'site'} onChange={() => setOsChoice('site')} />
            Their own account, <span className="font-mono">{proposal.site_account}</span>
          </label>
        )}
        {hasPool && (
          <>
            <label className="flex items-center gap-2">
              <input type="radio" name="os" checked={osChoice === 'pool'} onChange={() => setOsChoice('pool')} />
              A generic account from the pool ({proposal.pool!.free} of {proposal.pool!.size} free)
            </label>
            <label className="flex items-center gap-2">
              <input
                type="radio"
                name="os"
                checked={osChoice === 'pick'}
                onChange={() => setOsChoice('pick')}
                disabled={(proposal.pool!.free_names ?? []).length === 0}
              />
              This generic account:
              <select
                aria-label="Generic account"
                className={inputClass + ' w-auto'}
                value={picked}
                onChange={(e) => {
                  setPicked(e.target.value);
                  setOsChoice('pick');
                }}
                disabled={(proposal.pool!.free_names ?? []).length === 0}
              >
                {(proposal.pool!.free_names ?? []).map((n) => (
                  <option key={n} value={n}>
                    {n}
                  </option>
                ))}
              </select>
            </label>
          </>
        )}
        <label className="flex items-center gap-2">
          <input type="radio" name="os" checked={osChoice === 'named'} onChange={() => setOsChoice('named')} />
          Their own account, named:
          <input
            aria-label="Their own account"
            className={inputClass + ' w-auto'}
            value={named}
            onChange={(e) => {
              setNamed(e.target.value);
              setOsChoice('named');
            }}
          />
        </label>
        {osChoice === 'named' && (
          <label className="flex items-center gap-2 pl-6 text-xs">
            <input type="checkbox" checked={verified} onChange={(e) => setVerified(e.target.checked)} required />
            I have verified this is this person&apos;s own account
          </label>
        )}
        {!hasPool && !proposal.site_account && (
          <p className="text-xs text-gray-500">
            No generic account pool is configured and the site maps this identity to no account: name the person&apos;s own
            account and confirm it.
          </p>
        )}
        {proposal.pool_error && <p className="text-xs text-red-600">The pool could not be read: {proposal.pool_error}</p>}
        {exhausted && osChoice !== 'site' && (
          <p className="text-xs text-red-600">Every generic account is assigned or in quarantine.</p>
        )}
      </fieldset>
      <Field label="Projects (comma separated)">
        <input className={inputClass} value={projects} onChange={(e) => setProjects(e.target.value)} />
      </Field>
      <Field label="Default project">
        <input className={inputClass} value={defaultProject} onChange={(e) => setDefaultProject(e.target.value)} />
      </Field>
      {missing.length > 0 && (
        <p className="text-xs text-amber-700" data-testid="missing-projects">
          No such project: <span className="font-mono">{missing.join(', ')}</span>. Approving creates{' '}
          {missing.length === 1 ? 'it' : 'them'}; remove any you do not want.
        </p>
      )}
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
          disabled={approve.isPending || account.trim() === '' || days < 1 || days > maxDays}
          className="rounded-sm bg-brand-600 px-3 py-1 text-sm font-medium text-white hover:bg-brand-700 disabled:opacity-50"
        >
          {approve.isPending ? 'Working…' : 'Approve'}
        </button>
      </div>
    </form>
  );
}
