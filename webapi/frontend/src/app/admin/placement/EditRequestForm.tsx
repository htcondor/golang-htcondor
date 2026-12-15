'use client';

// Edit a pending access request before approving it: the projects, the
// default project, the account and Unix account its approval should use,
// and a comment for the other administrators. What the person asked for
// is kept, and shown in the request's history.

import { useState } from 'react';
import { useMutation, useQuery } from '@tanstack/react-query';
import { type AccessRequest, type RecordsProposal, placementAdmin } from '@/lib/placementAdmin';
import { Field, Modal, inputClass } from './directoryShared';
import { AccountChoice, initialUnixAccount, unixOsUser } from './AccountChoice';
import { missingProjects, useProjectList } from './RequestDetails';
import { DefaultProjectSelect, ProjectsField, addProject } from '@/components/ProjectsField';
import { SignInDetails } from '@/components/SignInDetails';

export function EditRequestForm({
  req,
  onRecords,
  onClose,
  onDone,
}: {
  req: AccessRequest;
  // Whether approvals write the account records, where the Unix account
  // is chosen too.
  onRecords: boolean;
  onClose: () => void;
  onDone: () => void;
}) {
  const proposal = useQuery({
    queryKey: ['placement', 'requests', req.id, 'proposal'],
    queryFn: () => placementAdmin.requestProposal(req.id),
    enabled: onRecords,
  });
  return (
    <Modal title="Edit access request" onClose={onClose}>
      {onRecords && proposal.isLoading && <p className="text-sm text-gray-400">Loading…</p>}
      {onRecords && proposal.error && (
        <p role="alert" className="text-sm text-red-600">
          {(proposal.error as Error).message}
        </p>
      )}
      {(!onRecords || proposal.data) && (
        <EditFields req={req} proposal={onRecords ? proposal.data : undefined} onClose={onClose} onDone={onDone} />
      )}
    </Modal>
  );
}

function EditFields({
  req,
  proposal,
  onClose,
  onDone,
}: {
  req: AccessRequest;
  proposal?: RecordsProposal;
  onClose: () => void;
  onDone: () => void;
}) {
  const current = req.current;
  const [account, setAccount] = useState(current?.account || proposal?.account || '');
  const [unix, setUnix] = useState(() => (proposal ? initialUnixAccount(proposal, current?.os_user) : null));
  const [projects, setProjects] = useState(req.projects);
  const [draft, setDraft] = useState('');
  const [defaultProject, setDefaultProject] = useState(current?.default_project ?? '');
  const [comment, setComment] = useState(current?.comment ?? '');

  // A value left as the approval would propose it is not a choice: the
  // request keeps following the proposal.
  const accountSent = !current?.account && account.trim() === (proposal?.account ?? '') ? '' : account.trim();
  const osUser = proposal && unix ? unixOsUser(unix, proposal) : '';
  const osSent = proposal && !current?.os_user && osUser === proposal.os_user ? '' : osUser;
  const save = useMutation({
    mutationFn: () =>
      placementAdmin.editRequest(req.id, {
        revision: req.revision ?? 0,
        projects: addProject(projects, draft),
        default_project: defaultProject,
        account: accountSent,
        os_user: osSent,
        comment: comment.trim(),
      }),
    onSuccess: onDone,
  });

  const projectList = useProjectList(true);
  const known = projectList ? new Set(projectList.map((p) => p.toLowerCase())) : null;
  const missing = missingProjects(projects, known);

  return (
    <form
      className="space-y-3"
      onSubmit={(e) => {
        e.preventDefault();
        save.mutate();
      }}
    >
      <p className="text-sm text-gray-700">
        <span className="font-mono">{req.identity}</span>
        {req.display_name && <span className="text-gray-500"> ({req.display_name})</span>}
      </p>
      <SignInDetails claims={req.sign_in} />
      <p className="text-xs text-gray-500">
        The person&apos;s own request is kept as they made it. Approving starts from what you set here.
      </p>
      {req.note && (
        <p className="rounded-sm border border-gray-200 bg-gray-50 p-2 text-xs text-gray-700">
          <span className="font-medium">Their note: </span>
          <span className="whitespace-pre-wrap break-words">{req.note}</span>
        </p>
      )}
      <ProjectsField
        label="Projects"
        labelClassName="block text-xs text-gray-700"
        inputClassName={inputClass}
        projects={projects}
        onProjects={(next) => {
          setProjects(next);
          if (defaultProject !== '' && !next.includes(defaultProject)) setDefaultProject('');
        }}
        draft={draft}
        onDraft={setDraft}
        suggestions={projectList ?? undefined}
        missing={missing}
      />
      {missing.length > 0 && (
        <p className="text-xs text-amber-700" data-testid="missing-projects">
          No such project: <span className="font-mono">{missing.join(', ')}</span>.
        </p>
      )}
      <DefaultProjectSelect
        projects={projects}
        value={defaultProject}
        onChange={setDefaultProject}
        className={inputClass}
      />
      {proposal && unix ? (
        <AccountChoice
          proposal={proposal}
          account={account}
          onAccount={setAccount}
          unix={unix}
          onUnix={setUnix}
          allowPick={false}
          accountRequired={false}
        />
      ) : (
        <Field label="Access point account">
          <input
            className={inputClass}
            value={account}
            onChange={(e) => setAccount(e.target.value)}
            placeholder={req.suggested_account || 'user@domain'}
          />
        </Field>
      )}
      <Field label="Comment for administrators (optional)">
        <textarea className={inputClass} rows={2} value={comment} onChange={(e) => setComment(e.target.value)} maxLength={2048} />
      </Field>
      {save.error && (
        <p role="alert" className="rounded-sm border border-red-200 bg-red-50 p-2 text-xs text-red-700">
          {(save.error as Error).message}
        </p>
      )}
      <div className="flex justify-end gap-2 pt-2">
        <button type="button" onClick={onClose} className="rounded-sm border border-gray-300 px-3 py-1 text-sm text-gray-700 hover:bg-gray-50">
          Cancel
        </button>
        <button
          type="submit"
          disabled={save.isPending}
          className="rounded-sm bg-brand-600 px-3 py-1 text-sm font-medium text-white hover:bg-brand-700 disabled:opacity-50"
        >
          {save.isPending ? 'Saving…' : 'Save'}
        </button>
      </div>
    </form>
  );
}
