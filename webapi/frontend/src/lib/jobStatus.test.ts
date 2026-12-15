import { describe, expect, it } from 'vitest';

import { HOLD_REASON_SPOOLING_INPUT, interpretJobStatus } from '@/lib/jobStatus';

// Jupyter and terminal sessions carry the job's status and hold code,
// and this reads them, for the detail pages and the list alike.
describe('interpretJobStatus', () => {
  it('reads the hold every spooled submit starts in as spooling, not held', () => {
    expect(
      interpretJobStatus({ job: { JobStatus: 5, HoldReasonCode: HOLD_REASON_SPOOLING_INPUT } }),
    ).toBe('spooling');
  });

  it('still reads any other hold as held', () => {
    expect(interpretJobStatus({ job: { JobStatus: 5, HoldReasonCode: 13 } })).toBe('held');
    expect(interpretJobStatus({ job: { JobStatus: 5 } })).toBe('held');
  });
});
