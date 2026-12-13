'use client';

// Customizing an annex already launched: each annex in the list has a
// Customize button that opens its editor here, filled with what is
// saved for it. Saving replaces that, and the server sets the job
// attributes on the annex's nodes still queued.

import { useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { api, ApiError, type AnnexCustomize, type AnnexCustomizeResult, type AnnexGlidein } from '@/lib/api';
import {
  annexNames,
  customizeFieldOf,
  customizeFormOf,
  customizeRequest,
  EMPTY_CUSTOMIZE,
  savedText,
  type CustomizeErrors,
  type CustomizeField,
  type CustomizeForm,
} from '@/lib/annexes';
import { CustomizeFields } from './CustomizeFields';
import { SubPanel } from './Panel';

type Pick = { name: string; cluster: string };

export function CustomizeSection({
  glideins,
  batchSystems = {},
}: {
  glideins: AnnexGlidein[];
  // Each agent cluster's batch system, by cluster id.
  batchSystems?: Record<string, string | undefined>;
}) {
  const choices = annexNames(glideins);
  const [open, setOpen] = useState<Pick | null>(null);
  return (
    <SubPanel
      id="customize-annex"
      title="Customize an annex"
      description="Job attributes, batch options and configuration for an annex's glideins, saved for its later launches too."
    >
      {choices.length === 0 ? (
        <p className="text-sm text-gray-500">Launch an annex first.</p>
      ) : (
        <ul className="space-y-2">
          {choices.map((c) => {
            const key = `${c.cluster} ${c.name}`;
            const isOpen = open !== null && `${open.cluster} ${open.name}` === key;
            return (
              <li key={key} className="rounded-lg border border-gray-200 bg-white p-3 text-sm" data-testid={`customize-${c.name}`}>
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <span>
                    <code className="font-mono text-gray-900">{c.name}</code>{' '}
                    <span className="text-gray-500">on {c.cluster.replace(/^(agent|tapis|ce):/, '')}</span>
                  </span>
                  <button
                    type="button"
                    aria-expanded={isOpen}
                    aria-label={`Customize annex ${c.name}`}
                    onClick={() => setOpen(isOpen ? null : c)}
                    className="rounded-sm border border-gray-300 bg-white px-3 py-1 text-sm font-medium text-gray-700 hover:bg-gray-50"
                  >
                    {isOpen ? 'Close' : 'Customize'}
                  </button>
                </div>
                {isOpen && (
                  <CustomizeEditor pick={c} batchSystem={batchSystems[c.cluster]} onClose={() => setOpen(null)} />
                )}
              </li>
            );
          })}
        </ul>
      )}
    </SubPanel>
  );
}

function CustomizeEditor({
  pick,
  batchSystem,
  onClose,
}: {
  pick: Pick;
  batchSystem?: string;
  onClose: () => void;
}) {
  const qc = useQueryClient();
  const kind = pick.cluster.startsWith('tapis:') ? 'tapis' : pick.cluster.startsWith('ce:') ? 'ce' : 'agent';
  const saved = useQuery({
    queryKey: ['annexes', 'customize', pick.cluster, pick.name],
    queryFn: () => api.annexes.customization(pick.cluster, pick.name),
    retry: false,
  });
  // A server with no application database (503) saves none: an empty
  // form is right. Otherwise nothing can be edited or saved until what
  // is saved has been read, so a save cannot replace it unseen.
  const noStore = saved.error instanceof ApiError && saved.error.status === 503;
  const ready = saved.isSuccess || noStore;
  const loadError = saved.error && !noStore ? saved.error : null;
  const [form, setForm] = useState<CustomizeForm>(EMPTY_CUSTOMIZE);
  const [errors, setErrors] = useState<CustomizeErrors>({});
  const [result, setResult] = useState<AnnexCustomizeResult | null>(null);
  // The form takes what is saved once it arrives.
  const [loaded, setLoaded] = useState(false);
  if (!loaded && saved.data) {
    setLoaded(true);
    setForm(customizeFormOf(saved.data));
  }

  const save = useMutation({
    mutationFn: (body: AnnexCustomize) => api.annexes.saveCustomization(pick.cluster, pick.name, body),
    onMutate: () => setResult(null),
    onSuccess: (r) => {
      setResult(r);
      qc.setQueryData(['annexes', 'customize', pick.cluster, pick.name], r);
    },
  });
  const serverField = save.error instanceof ApiError ? customizeFieldOf(save.error.field) : undefined;
  const shown: CustomizeErrors =
    serverField && !errors[serverField] ? { ...errors, [serverField]: save.error!.message } : errors;

  const change = (field: CustomizeField, value: string) => {
    setForm({ ...form, [field]: value });
    setResult(null);
    if (errors[field]) setErrors({ ...errors, [field]: undefined });
    if (serverField === field) save.reset();
  };

  return (
    <form
      noValidate
      aria-label={`Customize annex ${pick.name}`}
      className="mt-3 space-y-3 border-t border-gray-200 pt-3"
      onSubmit={(e) => {
        e.preventDefault();
        if (!ready) return;
        const checked = customizeRequest(form, kind);
        setErrors(checked.errors);
        if (checked.request) save.mutate(checked.request);
      }}
    >
      {saved.isLoading && <p className="text-sm text-gray-500">Loading…</p>}
      {loadError && (
        <p className="rounded-sm border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700" role="alert">
          Could not read what is saved for annex {pick.name}: {loadError.message}
        </p>
      )}
      <CustomizeFields
        form={form}
        onChange={change}
        errors={shown}
        kind={kind}
        batchSystem={batchSystem}
        disabled={!ready}
      />
      <p className="text-xs text-gray-500">
        Saving sets the job attributes on this annex&apos;s glideins still queued. Running glideins keep what they
        started with; the batch options and the configuration apply to glideins launched from now on.
      </p>
      <div className="flex flex-wrap items-center gap-2">
        <button
          type="submit"
          disabled={save.isPending || !ready}
          className="rounded-sm bg-brand-600 px-3 py-1.5 text-sm font-medium text-white hover:bg-brand-700 disabled:opacity-60"
        >
          {save.isPending ? 'Saving…' : 'Save'}
        </button>
        <button
          type="button"
          onClick={onClose}
          className="rounded-sm border border-gray-300 bg-white px-3 py-1.5 text-sm font-medium text-gray-700 hover:bg-gray-50"
        >
          Cancel
        </button>
      </div>
      {save.error && !serverField && (
        <p className="rounded-sm border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700" role="alert">
          {save.error.message}
        </p>
      )}
      {result && (
        <div className="rounded-sm border border-green-200 bg-green-50 px-3 py-2 text-sm text-green-800" role="status">
          <p>{savedText(result.queued_updated)}</p>
          {(result.warnings ?? []).map((w) => (
            <p key={w} className="mt-1 text-amber-900">
              {w}
            </p>
          ))}
        </div>
      )}
    </form>
  );
}
