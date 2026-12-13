'use client';

// The output files a job wrote under a Pelican prefix (output_destination),
// listed and downloaded through the access point's data API. They never
// come back to the access point, so the Output Files panel cannot offer
// them.

import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { ClassAd } from '@/lib/api';
import { connectorLabel } from '@/lib/connectorNames';
import {
  archiveDownloadURL,
  byteSize,
  fetchDataSources,
  objectDownloadURL,
  outputLocation,
  sourceFor,
  type DataSource,
  type OutputLocation,
} from '@/lib/pelicanOutput';
import { fetchListing, NeedsConnectError, NotFoundError } from '@/lib/publicList';

export function PelicanOutputPanel({ job, status }: { job: ClassAd; status: number | undefined }) {
  const loc = outputLocation(job.OutputDestination);
  if (!loc) return null;
  return <PelicanOutput key={loc.url} loc={loc} status={status} />;
}

function PelicanOutput({ loc, status }: { loc: OutputLocation; status: number | undefined }) {
  const sources = useQuery({ queryKey: ['data-sources'], queryFn: fetchDataSources });
  const source = sources.data ? sourceFor(sources.data, loc) : null;

  let body: React.ReactNode;
  if (sources.isPending) {
    body = <p className="text-sm text-gray-500">Looking for {loc.url}…</p>;
  } else if (sources.isError) {
    body = <p className="text-sm text-red-700">{(sources.error as Error).message}</p>;
  } else if (!source) {
    body = (
      <p className="text-sm text-gray-600" data-testid="pelican-output-unreadable">
        This access point does not read that location, so its files are not shown here.
      </p>
    );
  } else if (source.connector && !source.connected) {
    body = <ConnectNotice source={source} url={source.connect || `/api/v1/connect/${source.connector}`} again={false} />;
  } else {
    body = <Listing loc={loc} source={source} status={status} />;
  }

  return (
    <div className="rounded border border-gray-200 bg-white p-4 space-y-3" data-testid="pelican-output">
      <div className="space-y-1">
        <h2 className="text-sm font-medium text-gray-900">Output files in Pelican</h2>
        <p className="text-xs text-gray-500">
          This job writes its output files under{' '}
          <span className="font-mono break-all text-gray-700">{loc.url}</span>
        </p>
      </div>
      {body}
    </div>
  );
}

function ConnectNotice({ source, url, again }: { source: DataSource; url: string; again: boolean }) {
  const label = connectorLabel(source.connector ?? source.name);
  return (
    <p className="text-sm text-amber-800" data-testid="pelican-output-connect">
      {again
        ? `Your ${label} authorization is no longer valid.`
        : `Reading these files needs your ${label} authorization, which this access point does not have yet.`}{' '}
      <a className="underline" href={url} target="_blank" rel="noopener noreferrer">
        Authorize it
      </a>{' '}
      — this opens a new tab. Close that tab when it reports the account connected, then reload this page.
    </p>
  );
}

function finished(status: number | undefined): boolean {
  return status === 3 || status === 4;
}

function Listing({
  loc,
  source,
  status,
}: {
  loc: OutputLocation;
  source: DataSource;
  status: number | undefined;
}) {
  const [dir, setDir] = useState(loc.path);
  const listing = useQuery({
    queryKey: ['data-list', source.name, dir],
    queryFn: () => fetchListing(source.list, dir),
    retry: (n, e) => !(e instanceof NotFoundError || e instanceof NeedsConnectError) && n < 2,
  });

  const crumbs = [{ name: loc.path.split('/').pop() || loc.path, path: loc.path }];
  if (dir !== loc.path) {
    let p = loc.path;
    for (const seg of dir.slice(loc.path.length + 1).split('/')) {
      p = `${p}/${seg}`;
      crumbs.push({ name: seg, path: p });
    }
  }

  let content: React.ReactNode;
  if (listing.isPending) {
    content = <p className="text-sm text-gray-500">Listing {dir}…</p>;
  } else if (listing.error instanceof NeedsConnectError) {
    content = <ConnectNotice source={source} url={listing.error.connectUrl} again />;
  } else if (listing.error instanceof NotFoundError) {
    content = (
      <p className="text-sm text-gray-600" data-testid="pelican-output-empty">
        {dir === loc.path && !finished(status)
          ? 'Nothing is under this prefix yet. The job writes its output files here when it finishes.'
          : 'Nothing is under this prefix.'}
      </p>
    );
  } else if (listing.isError) {
    content = (
      <div className="flex items-center gap-3 text-sm text-red-700">
        <span>{(listing.error as Error).message}</span>
        <button
          type="button"
          onClick={() => listing.refetch()}
          className="rounded-sm border border-gray-300 bg-white px-2 py-0.5 text-gray-700 hover:bg-gray-50"
        >
          Retry
        </button>
      </div>
    );
  } else {
    const entries = [...listing.data].sort(
      (a, b) => Number(b.collection) - Number(a.collection) || a.name.localeCompare(b.name),
    );
    content = (
      <>
        {entries.length === 0 ? (
          <p className="text-sm text-gray-600" data-testid="pelican-output-empty">
            Nothing is under this prefix.
          </p>
        ) : (
          <table className="w-full text-sm">
            <tbody className="divide-y divide-gray-100">
              {entries.map((e) => (
                <tr key={e.path} data-testid="pelican-output-entry">
                  <td className="py-1 pr-3 font-mono break-all">
                    {e.collection ? (
                      <button type="button" className="text-brand-700 hover:underline" onClick={() => setDir(e.path)}>
                        {e.name}/
                      </button>
                    ) : (
                      e.name
                    )}
                  </td>
                  <td className="py-1 pr-3 text-right text-gray-500 whitespace-nowrap">
                    {e.collection ? '' : byteSize(e.size)}
                  </td>
                  <td className="py-1 pr-3 text-gray-500 whitespace-nowrap">
                    {e.modified ? new Date(e.modified).toLocaleString() : ''}
                  </td>
                  <td className="py-1 text-right whitespace-nowrap">
                    {!e.collection && (
                      <a className="text-brand-700 hover:underline" href={objectDownloadURL(source.name, e.path)} download>
                        Download
                      </a>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
        {entries.length > 0 && (
          <div className="flex flex-wrap gap-2">
            <a
              href={archiveDownloadURL(source.name, dir)}
              className="inline-block text-sm rounded-sm bg-brand-600 px-3 py-1.5 text-white hover:bg-brand-700"
              data-testid="pelican-output-zip"
              download
            >
              Download all as zip
            </a>
            <a
              href={archiveDownloadURL(source.name, dir, 'tar.gz')}
              className="inline-block text-sm rounded-sm border border-brand-600 px-3 py-1.5 text-brand-700 hover:bg-brand-50"
              data-testid="pelican-output-targz"
              download
            >
              Download all as tar.gz
            </a>
          </div>
        )}
      </>
    );
  }

  return (
    <div className="space-y-2">
      {crumbs.length > 1 && (
        <nav aria-label="Prefix" className="flex flex-wrap items-center gap-1 text-xs font-mono">
          {crumbs.map((c, i) => (
            <span key={c.path} className="flex items-center gap-1">
              {i > 0 && <span className="text-gray-400">/</span>}
              {i === crumbs.length - 1 ? (
                <span className="text-gray-700">{c.name}</span>
              ) : (
                <button type="button" className="text-brand-700 hover:underline" onClick={() => setDir(c.path)}>
                  {c.name}
                </button>
              )}
            </span>
          ))}
        </nav>
      )}
      {content}
    </div>
  );
}
