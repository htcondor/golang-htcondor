'use client';

// The access point account and the Unix account an approval on the records
// gives a person: in the approval form, and in the form that edits a
// request ahead of its approval.

import type { RecordsProposal } from '@/lib/placementAdmin';
import { Field, inputClass } from './directoryShared';

// UnixChoice is how the Unix account is chosen: the person's own as the
// site finds it, any generic account, one generic account, or one the
// administrator names.
export type UnixChoice = 'site' | 'pool' | 'pick' | 'named';

export interface UnixAccount {
  choice: UnixChoice;
  // The generic account picked, for 'pick'.
  picked: string;
  // The account named, for 'named'.
  named: string;
}

// initialUnixAccount starts the picker at osUser: a name, "pool", or ""
// for the proposal's.
export function initialUnixAccount(proposal: RecordsProposal, osUser = ''): UnixAccount {
  const want = osUser || proposal.os_user;
  const hasPool = !!proposal.pool;
  const free = proposal.pool?.free_names ?? [];
  const start: UnixAccount = { choice: 'named', picked: free[0] ?? '', named: '' };
  if (want === '') return start;
  if (proposal.site_account && want === proposal.site_account) return { ...start, choice: 'site' };
  if (want === 'pool') return hasPool ? { ...start, choice: 'pool' } : start;
  if (free.includes(want)) return { ...start, choice: 'pick', picked: want };
  return { ...start, named: want };
}

// unixOsUser is the os_user an approval or an edit sends for u.
export function unixOsUser(u: UnixAccount, proposal: RecordsProposal): string {
  switch (u.choice) {
    case 'site':
      return proposal.site_account ?? '';
    case 'pick':
      return u.picked;
    case 'named':
      return u.named.trim();
    default:
      return proposal.pool ? 'pool' : '';
  }
}

export function AccountChoice({
  proposal,
  account,
  onAccount,
  unix,
  onUnix,
  allowPick = true,
  accountRequired = true,
  existingNote,
}: {
  proposal: RecordsProposal;
  account: string;
  onAccount: (v: string) => void;
  unix: UnixAccount;
  onUnix: (u: UnixAccount) => void;
  // Whether one generic account may be picked by name.
  allowPick?: boolean;
  accountRequired?: boolean;
  // Shown under the account, when the proposed account exists already.
  existingNote?: React.ReactNode;
}) {
  const hasPool = !!proposal.pool;
  const free = proposal.pool?.free_names ?? [];
  const exhausted = hasPool && proposal.pool!.free === 0;
  const set = (change: Partial<UnixAccount>) => onUnix({ ...unix, ...change });
  // With no site account and no pool, the account is named: no choice.
  const onlyNamed = !hasPool && !proposal.site_account && !proposal.pool_error;
  return (
    <>
      <Field label="Access point account">
        <input
          className={inputClass}
          value={account}
          onChange={(e) => onAccount(e.target.value)}
          placeholder="user@domain"
          required={accountRequired}
        />
      </Field>
      {existingNote}
      {onlyNamed ? (
        <div>
          <label className="block text-xs">
            <span className="block text-gray-700">Unix account jobs run as</span>
            <input
              className={inputClass}
              value={unix.named}
              onChange={(e) => set({ named: e.target.value, choice: 'named' })}
            />
          </label>
          <p className="mt-0.5 text-xs text-gray-500">
            No generic account pool is configured so the account must be manually assigned.
          </p>
        </div>
      ) : (
        <fieldset className="space-y-1 text-sm">
          <legend className="text-xs font-medium text-gray-600">Unix account jobs run as</legend>
          {proposal.site_account && (
            <label className="flex items-center gap-2">
              <input type="radio" name="os" checked={unix.choice === 'site'} onChange={() => set({ choice: 'site' })} />
              The account the site maps them to, <span className="font-mono">{proposal.site_account}</span>
            </label>
          )}
          {hasPool && (
            <>
              <label className="flex items-center gap-2">
                <input type="radio" name="os" checked={unix.choice === 'pool'} onChange={() => set({ choice: 'pool' })} />
                A generic account from the pool ({proposal.pool!.free} of {proposal.pool!.size} free)
              </label>
              {allowPick && (
                <label className="flex items-center gap-2">
                  <input
                    type="radio"
                    name="os"
                    checked={unix.choice === 'pick'}
                    onChange={() => set({ choice: 'pick' })}
                    disabled={free.length === 0}
                  />
                  This generic account:
                  <select
                    aria-label="Generic account"
                    className={inputClass + ' w-auto'}
                    value={unix.picked}
                    onChange={(e) => set({ picked: e.target.value, choice: 'pick' })}
                    disabled={free.length === 0}
                  >
                    {free.map((n) => (
                      <option key={n} value={n}>
                        {n}
                      </option>
                    ))}
                  </select>
                </label>
              )}
            </>
          )}
          <label className="flex items-center gap-2">
            <input type="radio" name="os" checked={unix.choice === 'named'} onChange={() => set({ choice: 'named' })} />
            Another account:
            <input
              aria-label="Unix account"
              className={inputClass + ' w-auto'}
              value={unix.named}
              onChange={(e) => set({ named: e.target.value, choice: 'named' })}
            />
          </label>
          {proposal.pool_error && <p className="text-xs text-red-600">The pool could not be read: {proposal.pool_error}</p>}
          {exhausted && unix.choice !== 'site' && (
            <p className="text-xs text-red-600">Every generic account is assigned or in quarantine.</p>
          )}
        </fieldset>
      )}
    </>
  );
}
