'use client';

// A list of project names as pills: Enter or a comma adds the name typed,
// Backspace in the empty box removes the last. Where the access point's
// projects are known they are offered as the box is typed in (or on
// focus), and a pill naming no project is marked.
//
// The one control for naming projects: the access request a person files,
// and the administrator's edit and approval of it.

import { useId, useState } from 'react';

export const MAX_PROJECTS = 10;
export const MAX_PROJECT_LENGTH = 64;

// addProject adds name to list unless it is empty, already there (ignoring
// case), or the list is full.
export function addProject(list: string[], name: string, max = MAX_PROJECTS): string[] {
  const p = name.trim().slice(0, MAX_PROJECT_LENGTH);
  if (!p || list.length >= max) return list;
  if (list.some((x) => x.toLowerCase() === p.toLowerCase())) return list;
  return [...list, p];
}

const MAX_SUGGESTIONS = 8;

export function ProjectsField({
  label,
  listLabel = 'Chosen projects',
  help,
  projects,
  onProjects,
  draft,
  onDraft,
  suggestions,
  missing,
  max = MAX_PROJECTS,
  inputClassName = 'mt-1 w-full max-w-sm rounded-sm border border-gray-300 px-2 py-1 text-sm disabled:bg-gray-50',
  labelClassName = 'block font-medium text-gray-800',
}: {
  label: string;
  // The pills' list's name.
  listLabel?: string;
  help?: React.ReactNode;
  projects: string[];
  onProjects: (p: string[]) => void;
  // What is typed and not yet a pill; the form adds it when it is sent.
  draft: string;
  onDraft: (v: string) => void;
  // The access point's project names, to offer; none when unknown.
  suggestions?: string[];
  // Names in projects that are no project, to mark.
  missing?: string[];
  max?: number;
  inputClassName?: string;
  labelClassName?: string;
}) {
  const id = useId();
  const [open, setOpen] = useState(false);
  const [active, setActive] = useState(-1);
  const full = projects.length >= max;
  const missingSet = new Set((missing ?? []).map((m) => m.toLowerCase()));

  const typed = draft.trim().toLowerCase();
  const offered = (suggestions ?? [])
    .filter((s) => !projects.some((p) => p.toLowerCase() === s.toLowerCase()))
    .filter((s) => typed === '' || s.toLowerCase().includes(typed))
    .slice(0, MAX_SUGGESTIONS);
  const showList = open && !full && offered.length > 0;

  const add = (name: string) => {
    onProjects(addProject(projects, name, max));
    onDraft('');
    setActive(-1);
  };

  return (
    <div>
      <label htmlFor={id} className={labelClassName}>
        {label}
      </label>
      {help && <p className="text-xs text-gray-500">{help}</p>}
      {projects.length > 0 && (
        <ul aria-label={listLabel} className="mt-1 flex flex-wrap gap-1.5">
          {projects.map((p) => {
            const isMissing = missingSet.has(p.toLowerCase());
            return (
              <li
                key={p.toLowerCase()}
                title={isMissing ? 'No such project' : undefined}
                data-testid={isMissing ? 'missing-project-pill' : undefined}
                className={
                  'inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-xs ' +
                  (isMissing ? 'bg-amber-50 text-amber-800 ring-1 ring-inset ring-amber-300' : 'bg-gray-100 text-gray-800')
                }
              >
                {p}
                <button
                  type="button"
                  aria-label={`Remove ${p}`}
                  onClick={() => onProjects(projects.filter((x) => x !== p))}
                  className="text-gray-500 hover:text-gray-900"
                >
                  ×
                </button>
              </li>
            );
          })}
        </ul>
      )}
      <div className="relative">
        <input
          id={id}
          role="combobox"
          aria-expanded={showList}
          aria-controls={`${id}-list`}
          aria-autocomplete="list"
          autoComplete="off"
          value={draft}
          maxLength={MAX_PROJECT_LENGTH}
          disabled={full}
          placeholder={full ? `${max} projects named` : 'Type a project, then Enter'}
          onFocus={() => setOpen(true)}
          onChange={(e) => {
            const v = e.target.value;
            setOpen(true);
            setActive(-1);
            // A comma ends a project, as Enter does.
            if (v.includes(',')) {
              let next = projects;
              for (const part of v.split(',').slice(0, -1)) next = addProject(next, part, max);
              onProjects(next);
              onDraft(v.slice(v.lastIndexOf(',') + 1));
            } else {
              onDraft(v);
            }
          }}
          onKeyDown={(e) => {
            if (e.key === 'Enter') {
              e.preventDefault();
              add(showList && active >= 0 ? offered[active] : draft);
            } else if (e.key === 'ArrowDown' && offered.length > 0) {
              e.preventDefault();
              setOpen(true);
              setActive((a) => (a + 1) % offered.length);
            } else if (e.key === 'ArrowUp' && offered.length > 0) {
              e.preventDefault();
              setActive((a) => (a <= 0 ? offered.length - 1 : a - 1));
            } else if (e.key === 'Escape') {
              setOpen(false);
            } else if (e.key === 'Backspace' && draft === '' && projects.length > 0) {
              onProjects(projects.slice(0, -1));
            }
          }}
          onBlur={() => {
            setOpen(false);
            if (draft.trim() !== '') add(draft);
          }}
          className={inputClassName}
        />
        {showList && (
          <ul
            id={`${id}-list`}
            role="listbox"
            aria-label="Projects on this access point"
            className="absolute z-10 mt-1 max-h-56 w-full max-w-sm overflow-auto rounded-sm border border-gray-200 bg-white py-1 text-sm shadow-md"
          >
            {offered.map((s, i) => (
              <li
                key={s}
                role="option"
                aria-selected={i === active}
                // Before the input's blur, which would add what is typed.
                onMouseDown={(e) => {
                  e.preventDefault();
                  add(s);
                }}
                className={'cursor-pointer px-2 py-1 font-mono ' + (i === active ? 'bg-brand-50 text-brand-800' : 'hover:bg-gray-50')}
              >
                {s}
              </li>
            ))}
          </ul>
        )}
      </div>
    </div>
  );
}

// DefaultProjectSelect picks the default project from projects, or none.
export function DefaultProjectSelect({
  projects,
  value,
  onChange,
  className,
}: {
  projects: string[];
  value: string;
  onChange: (v: string) => void;
  className?: string;
}) {
  const id = useId();
  const options = value !== '' && !projects.includes(value) ? [...projects, value] : projects;
  return (
    <div className="text-xs">
      <label htmlFor={id} className="block text-gray-700">
        Default project
      </label>
      <select id={id} className={className} value={value} onChange={(e) => onChange(e.target.value)}>
        <option value="">None</option>
        {options.map((p) => (
          <option key={p} value={p}>
            {p}
          </option>
        ))}
      </select>
    </div>
  );
}
