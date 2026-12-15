import { describe, expect, it } from 'vitest';

import {
  HOLD_REASON_SPOOLING_INPUT,
  holdReason,
  interpretJobStatus,
  SPOOL_HOLD_PATIENCE_S,
  SPOOL_STUCK_REASON,
} from '@/lib/jobStatus';

// Jupyter and terminal sessions carry the job's status and hold code,
// and this reads them, for the detail pages and the list alike.
describe('interpretJobStatus', () => {
  it('reads the hold every spooled submit starts in as spooling, not held', () => {
    expect(
      interpretJobStatus({ job: { JobStatus: 5, HoldReasonCode: HOLD_REASON_SPOOLING_INPUT } }),
    ).toBe('spooling');
  });

  // An upload that never finished leaves the job in that hold for hours.
  it('reads a spool hold as held once it has gone on far too long', () => {
    const now = 1_800_000_000_000;
    const t = now / 1000;
    const spool = (attrs: Record<string, unknown>) =>
      interpretJobStatus({
        job: { JobStatus: 5, HoldReasonCode: HOLD_REASON_SPOOLING_INPUT, ...attrs },
        now,
      });
    expect(spool({ QDate: t - 60 })).toBe('spooling');
    expect(spool({ QDate: t - SPOOL_HOLD_PATIENCE_S - 1 })).toBe('held');
    // The upload's own start counts over the submit's.
    expect(spool({ QDate: t - 3_600, StageInStart: t - 60 })).toBe('spooling');
    expect(spool({ QDate: t - 3_600, StageInStart: t - SPOOL_HOLD_PATIENCE_S - 1 })).toBe('held');
    expect(holdReason({ JobStatus: 5, HoldReasonCode: 16, HoldReason: 'Spooling input data files' })).toBe(
      SPOOL_STUCK_REASON,
    );
    expect(holdReason({ JobStatus: 5, HoldReasonCode: 13, HoldReason: 'disk full' })).toBe('disk full');
  });

  it('still reads any other hold as held', () => {
    expect(interpretJobStatus({ job: { JobStatus: 5, HoldReasonCode: 13 } })).toBe('held');
    expect(interpretJobStatus({ job: { JobStatus: 5 } })).toBe('held');
  });
});
