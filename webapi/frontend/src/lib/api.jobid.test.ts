import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { api } from './api';

// Multi-AP mode names a job cluster.proc@schedd. Every per-job call puts
// that id in one path segment, so the "@" is percent-encoded and the
// server receives the complete id.

const id = '12.0@ap2.example.org';
const encoded = '12.0%40ap2.example.org';

describe('per-job calls name the complete id in one encoded path segment', () => {
  const fetchMock = vi.fn();
  beforeEach(() => {
    fetchMock.mockReset();
    fetchMock.mockImplementation(async () => new Response('{}', { status: 200, headers: { 'Content-Type': 'application/json' } }));
    vi.stubGlobal('fetch', fetchMock);
  });
  afterEach(() => vi.unstubAllGlobals());

  const calls: [string, () => Promise<unknown>, string, string][] = [
    ['get', () => api.jobs.get(id), 'GET', ''],
    ['remove', () => api.jobs.remove(id), 'DELETE', ''],
    ['retire', () => api.jobs.retire(id), 'PATCH', ''],
    ['edit', () => api.jobs.edit(id, { Foo: '1' }), 'PATCH', ''],
    ['hold', () => api.jobs.hold(id), 'POST', '/hold'],
    ['release', () => api.jobs.release(id), 'POST', '/release'],
    ['stdoutText', () => api.jobs.stdoutText(id), 'GET', '/stdout'],
    ['stderrText', () => api.jobs.stderrText(id), 'GET', '/stderr'],
    ['fileText', () => api.jobs.fileText(id, 'x.dagman.out'), 'GET', '/files/x.dagman.out'],
    ['peek', () => api.jobs.peek(id, { stream: 'stdout' }), 'GET', '/peek'],
    ['log', () => api.jobs.log(id), 'GET', '/log'],
    ['dagGraph', () => api.jobs.dagGraph(id), 'GET', '/dag'],
    ['matchAnalysis', () => api.jobs.matchAnalysis(id, { source: 'archive' }), 'GET', '/match-analysis'],
    ['shareOutput', () => api.jobs.shareOutput(id, 600), 'POST', '/output/share'],
  ];

  for (const [name, call, method, sub] of calls) {
    it(name, async () => {
      await call();
      expect(fetchMock).toHaveBeenCalledTimes(1);
      const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit | undefined];
      expect(new URL(url, 'http://x').pathname).toBe(`/api/v1/jobs/${encoded}${sub}`);
      expect(init?.method ?? 'GET').toBe(method);
    });
  }

  it('builds the output download and terminal URLs the same way', () => {
    expect(api.jobs.outputDownloadUrl(id)).toBe(`/api/v1/jobs/${encoded}/output`);
    expect(new URL(api.jobs.sshWebSocketUrl(id, 80, 24)).pathname).toBe(`/api/v1/jobs/${encoded}/ssh`);
  });
});
