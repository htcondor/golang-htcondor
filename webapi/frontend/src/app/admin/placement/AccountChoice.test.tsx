import { describe, expect, it } from 'vitest';
import type { RecordsProposal } from '@/lib/placementAdmin';
import { initialUnixAccount, unixOsUser } from './AccountChoice';

const base: RecordsProposal = {
  account: 'zoe@ap.example',
  os_user: 'pool',
  existing_account: false,
  pool: { size: 3, free: 2, free_names: ['gen02', 'gen03'], quarantined: 0 },
  provisional_expires_at: '2027-01-01T00:00:00Z',
  provisional_max_expires_at: '2027-03-01T00:00:00Z',
  provisional_group: 'access:provisional',
};

describe('initialUnixAccount', () => {
  it('starts at the proposal when nothing was chosen', () => {
    expect(initialUnixAccount(base).choice).toBe('pool');
    expect(initialUnixAccount({ ...base, site_account: 'zoe', os_user: 'zoe' }).choice).toBe('site');
    expect(initialUnixAccount({ ...base, pool: undefined, os_user: '' }).choice).toBe('named');
  });

  it("starts at an administrator's choice over the proposal", () => {
    expect(initialUnixAccount(base, 'alice', true)).toMatchObject({ choice: 'named', named: 'alice', verified: true });
    expect(initialUnixAccount({ ...base, site_account: 'zoe', os_user: 'zoe' }, 'pool').choice).toBe('pool');
    expect(initialUnixAccount(base, 'gen03')).toMatchObject({ choice: 'pick', picked: 'gen03' });
    // A confirmation goes with a named account only.
    expect(initialUnixAccount({ ...base, site_account: 'zoe' }, 'zoe', true)).toMatchObject({ choice: 'site', verified: false });
  });

  it('gives back what an approval sends', () => {
    const p = { ...base, site_account: 'zoe' };
    expect(unixOsUser(initialUnixAccount(p, 'zoe'), p)).toBe('zoe');
    expect(unixOsUser(initialUnixAccount(p, 'alice', true), p)).toBe('alice');
    expect(unixOsUser(initialUnixAccount(p, 'pool'), p)).toBe('pool');
  });
});
