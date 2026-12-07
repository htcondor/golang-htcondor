import { describe, expect, it } from 'vitest';
import { describeDegraded, describeFreshness } from './multiap';
import { jobIdOf, scheddOf } from './api';

describe('describeDegraded', () => {
  it('names the staleness when it bounds the copy', () => {
    expect(
      describeDegraded({ schedd: 'ap17', state: 'stale', staleness_seconds: 412, staleness_bounded: true }),
    ).toBe('ap17 (stale, 6m52s behind)');
  });
  it('gives the reason, not the heartbeat age, while the jobs stream catches up', () => {
    expect(
      describeDegraded({
        schedd: 'ap2002',
        state: 'stale',
        staleness_seconds: 9,
        reason: 'the jobs stream is catching up',
      }),
    ).toBe('ap2002 (stale, the jobs stream is catching up)');
  });
  it('falls back to the last sighting', () => {
    expect(describeDegraded({ schedd: 'ap31', state: 'absent' })).toBe('ap31 (absent)');
    expect(describeDegraded({ schedd: 'ap31', state: 'absent', last_seen: '2026-01-01T00:00:00Z' })).toMatch(
      /^ap31 \(absent, last seen /,
    );
  });
});

describe('describeFreshness', () => {
  it('shows the figure for a current access point', () => {
    expect(describeFreshness({ state: 'fresh', staleness_seconds: 7, staleness_bounded: true })).toBe('7s behind');
  });
  it('never shows a heartbeat age next to a stream reason', () => {
    const got = describeFreshness({ state: 'stale', staleness_seconds: 7, reason: 'the jobs stream is catching up' });
    expect(got).toBe('the jobs stream is catching up');
    expect(got).not.toMatch(/7s/);
  });
  it('shows the figure as a floor when the hub says it is over the threshold but cannot bound it', () => {
    // ap2002.chtc.wisc.edu on the CHTC dev hub: its spoke 77 MB behind its
    // schedd's queue log, and the jobs stream not caught up.
    expect(
      describeFreshness({ state: 'stale', staleness_seconds: 5187, reason: 'staleness exceeds 60s' }),
    ).toBe('at least 1h26m behind');
    expect(
      describeDegraded({ schedd: 'ap2002', state: 'stale', staleness_seconds: 5187, reason: 'staleness exceeds 60s' }),
    ).toBe('ap2002 (stale, at least 1h26m behind)');
  });
  it('shows the amount when it bounds the copy, whatever the reason', () => {
    expect(
      describeFreshness({
        state: 'stale',
        staleness_seconds: 412,
        staleness_bounded: true,
        reason: 'staleness exceeds 60s',
      }),
    ).toBe('6m52s behind');
  });
  it('says the lag was not measured', () => {
    expect(describeFreshness({ state: 'stale', reason: 'no heartbeat with a measured lag received yet' })).toBe(
      'no heartbeat with a measured lag received yet',
    );
    expect(describeFreshness({ state: 'stale' })).toBe('lag not measured');
  });
  it('says no htcondordb runs on an access point the hub has no spoke for, and that it is untrusted', () => {
    expect(
      describeFreshness(
        { state: 'absent', reason: 'no spoke advertises MirroredScheddName for this schedd' },
        { state: 'untrusted', reason: 'DENIED' },
      ),
    ).toBe("no htcondordb runs on this access point; it does not trust this server's tokens (DENIED)");
  });
  it('is empty for a current access point with no figure', () => {
    expect(describeFreshness({ state: 'fresh' })).toBe('');
  });
});

describe('job identity', () => {
  it('reads the server-rendered id and access point', () => {
    expect(jobIdOf({ job_id: '1.0@ap1', schedd: 'ap1' })).toBe('1.0@ap1');
    expect(scheddOf({ job_id: '1.0@ap1', schedd: 'ap1' })).toBe('ap1');
  });
  it('is absent on a single-AP row', () => {
    expect(jobIdOf({ ClusterId: 1, ProcId: 0 })).toBeUndefined();
    expect(scheddOf({ ClusterId: 1 })).toBeUndefined();
  });
});
