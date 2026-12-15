'use client';

// One desktop session: what it is doing while it starts, and the
// desktop itself once there is one.
//
// As for VS Code, the waiting states are the point: through the proxy a
// session with no slot and a broken one look the same, so the page says
// which it is.

import { useCallback, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import Link from 'next/link';
import { useRouter } from 'next/navigation';

import { api, ApiError, type AppSummary } from '@/lib/api';
import { desktopWebSocketURL } from '@/lib/apps';
import { useResolvedParams } from '@/lib/useResolvedParams';
import { ConfirmButton } from '@/components/ConfirmButton';
import { AppsBlockedNotice, useAppsBlockedBySuperuser } from '@/components/AppsBlockedNotice';
import { DesktopViewer, type ViewerState } from './DesktopViewer';

export default function DesktopDetailClient() {
  const { id } = useResolvedParams<{ id: string }>('/interactive/desktop/[id]');
  const router = useRouter();
  const queryClient = useQueryClient();
  const [viewer, setViewer] = useState<ViewerState | null>(null);

  const { data, isLoading, error } = useQuery({
    queryKey: ['apps', id],
    queryFn: () => api.apps.get(id),
    // While it is coming up, and again while the viewer is not
    // connected: a desktop that has ended takes the viewer away rather
    // than leaving it reconnecting to nothing. A removed job leaves the
    // queue, so its session answers 404: that is the end too, and there
    // is nothing more to poll for.
    refetchInterval: (q) => {
      if (isGone(q.state.error)) return false;
      return (q.state.data as AppSummary | undefined)?.url && viewer === 'connected' ? false : 3_000;
    },
    retry: (n, e) => !isGone(e) && n < 3,
    enabled: Boolean(id) && id !== '_',
  });
  const gone = isGone(error);
  const blocked = useAppsBlockedBySuperuser();
  const onViewerState = useCallback((s: ViewerState) => setViewer(s), []);

  const remove = useMutation({
    mutationFn: () => api.apps.remove(id),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['apps'] });
      router.push('/interactive');
    },
  });

  return (
    <div className="space-y-4">
      <div className="flex items-center gap-3">
        <h1 className="text-2xl font-bold text-gray-900">Desktop</h1>
        {data?.job_id && (
          <Link
            href={`/jobs/${encodeURIComponent(data.job_id)}`}
            className="font-mono text-sm text-brand-600 hover:underline"
          >
            job {data.job_id}
          </Link>
        )}
        <div className="ml-auto flex items-center gap-3">
          <Link href="/interactive" className="text-sm text-gray-600 hover:underline">
            All sessions
          </Link>
          <ConfirmButton
            compact
            label="End session"
            confirmLabel="End"
            onConfirm={() => remove.mutate()}
            pending={remove.isPending}
          />
        </div>
      </div>

      {isLoading && <p className="text-gray-400 text-sm">Loading…</p>}
      {gone && (
        <div className="rounded-sm border border-gray-200 bg-white p-6">
          <p className="text-gray-800">This session has ended.</p>
        </div>
      )}
      {error && !gone && (
        <p className="text-red-600 text-sm">
          Could not load this session: {(error as Error).message}
        </p>
      )}

      {data && !gone && !data.url && <Waiting app={data} />}

      {data?.url && !gone && blocked && <AppsBlockedNotice />}

      {data?.url && !gone && !blocked && (
        <DesktopViewer
          wsURL={desktopWebSocketURL(window.location, data.url)}
          onStateChange={onViewerState}
        />
      )}
    </div>
  );
}

function isGone(e: unknown): boolean {
  return e instanceof ApiError && e.status === 404;
}

function Waiting({ app }: { app: AppSummary }) {
  const message = describe(app);
  return (
    <div className="rounded-sm border border-gray-200 bg-white p-6">
      <p className="text-gray-800">{message.title}</p>
      {message.detail && <p className="mt-1 text-sm text-gray-500">{message.detail}</p>}
      {app.state === 'waiting' && (
        <p className="mt-3 text-sm text-gray-500">
          The session is in the queue. It opens by itself once a machine is free; nothing here
          needs doing.
        </p>
      )}
    </div>
  );
}

function describe(app: AppSummary): { title: string; detail?: string } {
  switch (app.state) {
    case 'waiting':
      return { title: 'Waiting for a slot…', detail: app.detail };
    case 'starting':
      return { title: 'Starting the desktop…', detail: app.detail };
    case 'held':
      return { title: 'This session is held.', detail: app.detail };
    case 'ended':
      return { title: 'This session has ended.', detail: app.detail };
    default:
      return { title: app.state, detail: app.detail };
  }
}
