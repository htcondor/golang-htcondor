// The page's three groups (Clusters, Launch, Your annexes) are each a
// Panel; a part within one, such as adding a cluster, is a SubPanel.

import type { ReactNode } from 'react';

export function Panel({
  id,
  title,
  description,
  children,
}: {
  id: string;
  title: string;
  description?: ReactNode;
  children: ReactNode;
}) {
  return (
    <section
      aria-labelledby={`${id}-heading`}
      className="space-y-4 rounded-xl border border-gray-200 bg-gray-50 p-4 sm:p-5"
    >
      <div>
        <h2 id={`${id}-heading`} className="text-lg font-semibold text-gray-900">
          {title}
        </h2>
        {description && <p className="mt-1 text-sm text-gray-500">{description}</p>}
      </div>
      {children}
    </section>
  );
}

export function SubPanel({
  id,
  title,
  description,
  children,
}: {
  id: string;
  title: string;
  description?: ReactNode;
  children: ReactNode;
}) {
  return (
    <section aria-labelledby={`${id}-heading`} id={id} className="space-y-3 border-t border-gray-200 pt-4">
      <div>
        <h3 id={`${id}-heading`} className="text-base font-semibold text-gray-900">
          {title}
        </h3>
        {description && <p className="mt-1 text-sm text-gray-500">{description}</p>}
      </div>
      {children}
    </section>
  );
}
