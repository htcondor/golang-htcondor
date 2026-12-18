'use client';

import Link from 'next/link';
import { usePathname } from 'next/navigation';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { api, type InteractiveApp, type SiteApp } from '@/lib/api';
import { useBranding } from '@/lib/branding';
import { placementAdmin } from '@/lib/placementAdmin';
import { PROJECT_QUEUE_COUNT_KEY, projectsApi } from '@/lib/projects';
import { CountBadge } from './CountBadge';
import { ProjectSwitcher } from './ProjectSwitcher';

interface SidebarProps {
  userName?: string;
  isAdmin?: boolean;
  // May this session arm superuser mode, and is it armed? Distinct from
  // isAdmin: reading the admin pages and acting as other users are separate
  // privileges gated on separate groups.
  superuserAllowed?: boolean;
  superuserActive?: boolean;
  // Several access points behind this server: only the pages that mode
  // serves are offered.
  multiAP?: boolean;
  // This server runs the reservation subsystem, so its admin page is
  // offered. Off unless configured.
  reservations?: boolean;
  // The server has placement turned off (HTTP_API_PLACEMENT_DISABLE), so
  // the admin Placement tokens page is not offered.
  placementDisabled?: boolean;
  // A placementd answers. With the records as the account directory the
  // Placement tokens page (its tokens and directory) is offered only then.
  placementd?: boolean;
  // The built-in interactive applications this access point offers. None
  // of them, and the Interactive item goes: a link to a page that can
  // only explain that nothing can be started is worse than no link. The
  // page itself stays reachable if typed, the way every other collapsed
  // item does, so a session still running can be found.
  interactive?: InteractiveApp[];
  // Operator-deployed web apps this session may see. Server-filtered;
  // the sidebar renders what it is given and decides nothing.
  siteApps?: SiteApp[];
  // Collapse the general-purpose navigation: this session is meant to
  // be in its app. Presentation only -- nothing here restricts access.
  appOnly?: boolean;
  // The session opened the full console deliberately, so show the way
  // back rather than only the way out.
  expertActive?: boolean;
  // This server offers the Annexes page to this session: it launches
  // annexes, or it offers site agents, whose codes are approved there.
  annexes?: boolean;
  // Accounts and projects live on the schedd's records
  // (HTTP_API_ACCOUNT_DIRECTORY = records), so the Projects page is
  // offered.
  recordsDirectory?: boolean;
  // This session leads projects, so it may approve requests naming them.
  projectLead?: boolean;
  // This session can request a placement token.
  placement?: boolean;
  // A placement-assigned account's projects and the selected one.
  placementProjects?: string[];
  placementProject?: string;
  // The session may select no project (a records-mapped sign-in).
  placementProjectOptional?: boolean;
  // Mobile drawer state. On lg+ the sidebar is always visible -- pinned
  // to the viewport's height, so the account controls at its foot stay on
  // screen however long the page -- and these are ignored.
  open: boolean;
  onClose: () => void;
}

// Where "Documentation" lands: the first guide, since the documentation
// tree has no page of its own at /docs -- that URL belongs to the
// server's Swagger UI, which predates it.
export const DOCS_HREF = '/docs/user';

const NAV = [
  { href: '/', label: 'Dashboard' },
  { href: '/jobs', label: 'Jobs' },
  { href: '/issues', label: 'Issues' },
  { href: '/archive', label: 'Archive' },
  { href: '/utilization', label: 'Utilization' },
  { href: '/submit', label: 'Submit' },
  { href: '/interactive', label: 'Interactive' },
  { href: '/pool', label: 'Pool' },
  { href: '/annexes', label: 'Annexes' },
  { href: '/connectors', label: 'Connectors' },
  { href: '/info', label: 'Info' },
  { href: DOCS_HREF, label: 'Documentation' },
];

// Multi-AP mode serves job and history reads, job actions, submit and
// interactive work.
const MULTI_AP_NAV = [
  { href: '/', label: 'Dashboard' },
  { href: '/jobs', label: 'Jobs' },
  { href: '/archive', label: 'Archive' },
  { href: '/utilization', label: 'Utilization' },
  { href: '/submit', label: 'Submit' },
  { href: '/interactive', label: 'Interactive' },
  { href: '/aps', label: 'Access Points' },
  { href: '/connectors', label: 'Connectors' },
  { href: DOCS_HREF, label: 'Documentation' },
];

// Every documentation page keeps the one nav entry highlighted, rather
// than only the guide the entry points at; so does an agent's approval
// for Annexes.
function navActive(pathname: string, href: string): boolean {
  if (href === DOCS_HREF) return pathname === href || pathname.startsWith('/docs/');
  if (href === '/annexes') return pathname === href || pathname === '/annexes/approve';
  return pathname === href;
}

// Offered when this server issues placement tokens and the session has a
// placement identity.
const PLACEMENT_NAV = [{ href: '/placement', label: 'Placement token' }];

// Offered when projects live on the records: in the main section, or to an
// administrator in the Admin section, beside Users.
const PROJECTS_NAV = [{ href: '/projects', label: 'Projects' }];

const ADMIN_NAV = [
  // Accounts and their access requests.
  { href: '/admin/users', label: 'Users' },
  ...PROJECTS_NAV,
  // The placementd: tokens, authorizations and its own directory.
  { href: '/admin/placement', label: 'Placement tokens' },
  { href: '/admin/reservations', label: 'Reservations' },
  { href: '/admin/clients', label: 'OAuth2 Clients' },
  { href: '/admin/tokens', label: 'OAuth2 Tokens' },
  { href: '/admin/api-keys', label: 'API Keys' },
  // Connectors go OUT (accounts this server connects to); OAuth2
  // Clients come IN. Adjacent in the menu because they are adjacent in
  // an operator's head, which is exactly why each page says which it
  // is.
  { href: '/admin/connectors', label: 'Connectors' },
  { href: '/admin/site-apps', label: 'Site Apps' },
  { href: '/admin/usage', label: 'Usage' },
  { href: '/admin/logs', label: 'Logs' },
];

export function Sidebar({
  userName,
  isAdmin,
  superuserAllowed,
  superuserActive,
  multiAP,
  reservations,
  placementDisabled,
  placementd,
  interactive,
  siteApps,
  appOnly,
  expertActive,
  annexes,
  placement,
  recordsDirectory,
  projectLead,
  placementProjects,
  placementProject,
  placementProjectOptional,
  open,
  onClose,
}: SidebarProps) {
  const pathname = usePathname();
  const branding = useBranding();
  // Pending access requests, beside the admin Users link.
  const pendingRequests = useQuery({
    queryKey: ['placement', 'requests', 'count'],
    queryFn: placementAdmin.pendingRequests,
    enabled: !!isAdmin && !multiAP && (!!recordsDirectory || !placementDisabled),
    refetchInterval: 60_000,
    retry: false,
  });
  // The requests this session may approve, beside the Projects link.
  const projectRequests = useQuery({
    queryKey: PROJECT_QUEUE_COUNT_KEY,
    queryFn: projectsApi.queueCount,
    enabled: !!recordsDirectory && !multiAP && (!!isAdmin || !!projectLead),
    refetchInterval: 60_000,
    retry: false,
  });
  const projectsBadge = <CountBadge count={projectRequests.data} label="project requests waiting" />;

  return (
    <>
      {/* Mobile-only backdrop. On lg+ the sidebar is part of the layout
          flow and nothing dims behind it. */}
      <div
        className={`fixed inset-0 z-30 bg-black/50 transition-opacity lg:hidden ${
          open ? 'opacity-100' : 'pointer-events-none opacity-0'
        }`}
        aria-hidden="true"
        onClick={onClose}
      />

      <aside
        className={`fixed inset-y-0 left-0 z-40 flex w-60 shrink-0 flex-col border-r bg-ink-950 text-gray-100 transition-transform lg:sticky lg:top-0 lg:h-screen lg:translate-x-0 ${
          open ? 'translate-x-0' : '-translate-x-full'
        }`}
      >
        <div className="flex items-center justify-between border-b border-white/10 px-4 py-5">
          <div className="min-w-0">
            <div className="truncate text-base font-semibold" title={branding.site_name}>
              {branding.site_name}
            </div>
            {branding.site_tagline && (
              <div className="truncate text-xs text-gray-400">{branding.site_tagline}</div>
            )}
          </div>
          <button
            type="button"
            onClick={onClose}
            className="rounded-sm p-1 text-gray-300 hover:bg-white/10 hover:text-white lg:hidden"
            aria-label="Close menu"
          >
            <svg
              xmlns="http://www.w3.org/2000/svg"
              viewBox="0 0 24 24"
              fill="none"
              stroke="currentColor"
              strokeWidth="2"
              strokeLinecap="round"
              strokeLinejoin="round"
              className="h-5 w-5"
            >
              <line x1="18" y1="6" x2="6" y2="18" />
              <line x1="6" y1="6" x2="18" y2="18" />
            </svg>
          </button>
        </div>

        <nav className="flex-1 space-y-0.5 overflow-y-auto px-2 py-3">
          {/* An app-only session does not get the general-purpose
              console in its navigation unless it asked for it. The
              pages still exist and still work if typed. */}
          {(!appOnly || expertActive) &&
            [
              ...(multiAP ? MULTI_AP_NAV : NAV),
              ...(recordsDirectory && !multiAP && !isAdmin ? PROJECTS_NAV : []),
              ...(placement ? PLACEMENT_NAV : []),
            ]
              // Undefined is a session answered by a server too old to
              // say so, or one still loading: offer the item, which is
              // what happened before this was published.
              .filter(
                (item) =>
                  item.href !== '/interactive' ||
                  interactive === undefined ||
                  interactive.length > 0,
              )
              // Off unless the server says so: a server too old to say
              // has no such page.
              .filter((item) => item.href !== '/annexes' || !!annexes)
              .map((item) => (
                <NavLink
                  key={item.href}
                  href={item.href}
                  active={navActive(pathname, item.href)}
                  onNavigate={onClose}
                >
                  {item.label}
                  {item.href === '/projects' && projectsBadge}
                </NavLink>
              ))}

          {appOnly && !expertActive && (
            // The door out. A visible link rather than a query
            // parameter somebody has to be told about: the mechanism is
            // the same, and a hidden one becomes folklore.
            <a
              href="/site/expert"
              data-testid="expert-mode"
              className="mt-5 block rounded-sm px-3 py-2 text-sm text-gray-400 hover:bg-white/10 hover:text-white"
            >
              Expert mode
            </a>
          )}

          {appOnly && expertActive && (
            <a
              href="/site/expert?close=1"
              data-testid="leave-expert-mode"
              className="mt-5 block rounded-sm px-3 py-2 text-sm text-gray-400 hover:bg-white/10 hover:text-white"
            >
              Back to my apps
            </a>
          )}

          {siteApps && siteApps.length > 0 && (
            <>
              <div className="mb-1 mt-5 px-3 text-[10px] uppercase tracking-wider text-gray-500">
                Apps
              </div>
              {siteApps.map((app) => (
                // A plain anchor, not next/link: a site app is a
                // separate document served by the access point, not a
                // route in this export. Routing to it client-side would
                // ask Next for a page that does not exist here.
                <a
                  key={app.id}
                  href={app.url}
                  onClick={onClose}
                  title={app.description}
                  data-testid={`site-app-${app.id}`}
                  className="block rounded-sm px-3 py-2 text-sm text-gray-300 hover:bg-white/10 hover:text-white"
                >
                  {app.name}
                </a>
              ))}
            </>
          )}

          {isAdmin && (
            <>
              <div className="mb-1 mt-5 px-3 text-[10px] uppercase tracking-wider text-gray-500">
                Admin
              </div>
              {ADMIN_NAV.filter(
                (item) =>
                  (!multiAP || item.href !== '/admin/users') &&
                  ((recordsDirectory && !multiAP) || item.href !== '/projects') &&
                  ((!multiAP && !placementDisabled && (!recordsDirectory || !!placementd)) ||
                    item.href !== '/admin/placement') &&
                  // Reservations are off unless the server runs them.
                  (reservations || item.href !== '/admin/reservations'),
              ).map((item) => (
                <NavLink
                  key={item.href}
                  href={item.href}
                  active={pathname === item.href}
                  onNavigate={onClose}
                >
                  {item.label}
                  {item.href === '/admin/users' && (
                    <CountBadge count={pendingRequests.data} label="pending access requests" />
                  )}
                  {item.href === '/projects' && projectsBadge}
                </NavLink>
              ))}
            </>
          )}
        </nav>

        {superuserAllowed && <SuperuserToggle active={!!superuserActive} />}

        <div className="border-t border-white/10 px-4 py-3 text-xs">
          {userName ? (
            <>
              <div className="truncate text-gray-300">{userName}</div>
              {placementProjects && (
                <ProjectSwitcher
                  projects={placementProjects}
                  project={placementProject}
                  optional={placementProjectOptional}
                />
              )}
              <button
                type="button"
                onClick={async () => {
                  // Logout is a POST (the GET form was removed for
                  // CSRF safety in 2026-05). After the API clears the
                  // session cookie, hard-navigate to root so the
                  // session-aware UI re-fetches /auth/me and shows
                  // "Sign in" instead of stale user data.
                  try {
                    await api.auth.logout();
                  } catch {
                    // Ignore — even if the API call fails, the user
                    // wants to leave; the next /auth/me will fail
                    // and the SPA will redirect them to /login.
                  }
                  window.location.href = '/';
                }}
                className="text-left text-gray-400 hover:text-white"
              >
                Sign out
              </button>
            </>
          ) : (
            <a href="/login" className="text-brand-300 hover:text-white">
              Sign in
            </a>
          )}
        </div>
      </aside>
    </>
  );
}

function NavLink({
  href,
  active,
  children,
  onNavigate,
}: {
  href: string;
  active: boolean;
  children: React.ReactNode;
  onNavigate: () => void;
}) {
  return (
    <Link
      href={href}
      onClick={onNavigate}
      className={`block rounded px-3 py-2 text-sm transition ${
        active
          ? 'bg-white/10 text-white'
          : 'text-gray-300 hover:bg-white/5 hover:text-white'
      }`}
    >
      {children}
    </Link>
  );
}

// SuperuserToggle arms superuser mode. Only rendered for sessions that are
// permitted to use it.
//
// Arming asks for confirmation; disarming does not. The asymmetry is the
// point: taking on the ability to act as anyone deserves a deliberate moment,
// while giving it up should never be discouraged by friction.
function SuperuserToggle({ active }: { active: boolean }) {
  const qc = useQueryClient();
  const toggle = useMutation({
    mutationFn: (enabled: boolean) => api.auth.setSuperuserMode(enabled),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['session'] }),
  });

  return (
    <div className="border-t border-white/10 px-4 py-3">
      <button
        type="button"
        disabled={toggle.isPending}
        onClick={() => {
          if (active) {
            toggle.mutate(false);
            return;
          }
          if (
            confirm(
              'Turn on superuser mode?\n\n' +
                "While it is on, actions you take can apply to other users' jobs. " +
                'Every action is logged against your name and recorded in the job.\n\n' +
                'It turns itself off after 30 minutes.',
            )
          ) {
            toggle.mutate(true);
          }
        }}
        className={`w-full rounded px-3 py-2 text-left text-xs font-medium transition ${
          active
            ? 'bg-red-600 text-white hover:bg-red-500'
            : 'bg-white/5 text-gray-300 hover:bg-white/10 hover:text-white'
        }`}
      >
        {toggle.isPending
          ? 'Working…'
          : active
            ? 'Superuser mode: ON'
            : 'Superuser mode: off'}
      </button>
      {toggle.isError && (
        <p className="mt-1 text-[11px] text-red-300">
          {(toggle.error as Error).message}
        </p>
      )}
    </div>
  );
}
