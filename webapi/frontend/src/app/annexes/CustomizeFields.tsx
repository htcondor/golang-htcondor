'use client';

// The three fields of an annex's customization, shared by the launch
// form and the editor of an annex: glidein job attributes, extra sbatch
// options or, on a cluster that runs HTCondor, extra submit lines (own
// clusters only), and execute-point configuration.

import { batchArgsLabel, type CustomizeErrors, type CustomizeField, type CustomizeForm } from '@/lib/annexes';

const AREA = 'mt-1 w-full rounded-sm border border-gray-300 px-2 py-1.5 font-mono text-xs';

export function CustomizeFields({
  form,
  onChange,
  errors,
  kind,
  batchSystem,
  disabled,
}: {
  form: CustomizeForm;
  onChange: (field: CustomizeField, value: string) => void;
  errors: CustomizeErrors;
  kind?: string;
  // The agent cluster's batch system, when known.
  batchSystem?: string;
  // Until what is saved has been read: an edit would replace it unseen.
  disabled?: boolean;
}) {
  const err = (f: CustomizeField) =>
    errors[f] ? (
      <span className="mt-1 block text-xs text-red-700" role="alert">
        {errors[f]}
      </span>
    ) : null;
  return (
    <div className="grid gap-4">
      <label className="block text-sm">
        <span className="font-medium text-gray-800">Glidein job attributes</span>
        <textarea
          aria-label="Glidein job attributes"
          className={AREA}
          rows={3}
          spellCheck={false}
          disabled={disabled}
          placeholder={'ProjectName = "My-Project"'}
          value={form.jobAttributes}
          onChange={(e) => onChange('jobAttributes', e.target.value)}
          aria-invalid={!!errors.jobAttributes}
        />
        <span className="mt-1 block text-xs text-gray-500">
          One <code className="font-mono">Name = value</code> per line, each value a ClassAd expression. Set on each
          glidein&apos;s job in your queue.
        </span>
        {err('jobAttributes')}
      </label>
      {kind !== 'tapis' && kind !== 'ce' && batchSystem === 'htcondor' && (
        <label className="block text-sm">
          <span className="font-medium text-gray-800">{batchArgsLabel(batchSystem)}</span>
          <textarea
            aria-label={batchArgsLabel(batchSystem)}
            className={AREA}
            rows={3}
            spellCheck={false}
            disabled={disabled}
            placeholder={'+ProjectName = "My-Project"\naccounting_group = group_physics'}
            value={form.batchArgs}
            onChange={(e) => onChange('batchArgs', e.target.value)}
            aria-invalid={!!errors.batchArgs}
          />
          <span className="mt-1 block text-xs text-gray-500">
            One <code className="font-mono">name = value</code> per line, added to each glidein&apos;s job in the
            cluster&apos;s HTCondor pool. Not the resources, run time, files or log, which the form and the agent set.
          </span>
          {err('batchArgs')}
        </label>
      )}
      {kind !== 'tapis' && kind !== 'ce' && batchSystem !== 'htcondor' && batchSystem !== 'local' && (
        <label className="block text-sm">
          <span className="font-medium text-gray-800">Extra sbatch options</span>
          <input
            aria-label="Extra sbatch options"
            className={AREA}
            type="text"
            autoComplete="off"
            spellCheck={false}
          disabled={disabled}
            placeholder="--qos=high --constraint=ib"
            value={form.batchArgs}
            onChange={(e) => onChange('batchArgs', e.target.value)}
            aria-invalid={!!errors.batchArgs}
          />
          <span className="mt-1 block text-xs text-gray-500">
            Added to each glidein&apos;s batch job. Not the queue, allocation, hours, nodes, cores, memory or GPUs, which
            the form sets.
          </span>
          {err('batchArgs')}
        </label>
      )}
      <label className="block text-sm">
        <span className="font-medium text-gray-800">Execute-point configuration</span>
        <textarea
          aria-label="Execute-point configuration"
          className={AREA}
          rows={4}
          spellCheck={false}
          disabled={disabled}
          placeholder={'STARTD_ATTRS = $(STARTD_ATTRS) ProjectName\nProjectName = "My-Project"'}
          value={form.executeConfig}
          onChange={(e) => onChange('executeConfig', e.target.value)}
          aria-invalid={!!errors.executeConfig}
        />
        <span className="mt-1 block text-xs text-gray-500">
          HTCondor configuration each glidein reads after its own, so it can override it.
        </span>
        {err('executeConfig')}
      </label>
    </div>
  );
}
