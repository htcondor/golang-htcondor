'use client';

// The full-frame view of a session page: /interactive/<kind>/<id>?frame=full
// shows the session alone, filling the window, with none of the console
// around it. A launcher that opens a session in a tab of its own links
// here, so the person sees their notebook, editor, desktop or terminal
// and nothing else.
//
// AppShell leaves its navigation out for these URLs (isFullFrame), and
// each session page renders its viewer, or its waiting state, inside
// <FullFrame>.

import Link from 'next/link';
import { usePathname, useSearchParams } from 'next/navigation';

export const FULL_FRAME_PARAM = 'frame';
export const FULL_FRAME_VALUE = 'full';

const SESSION_PAGE = /^\/interactive\/(jupyter|vscode|desktop|terminal)\/[^/]+\/?$/;

// isSessionPage reports whether pathname is one session's page.
export function isSessionPage(pathname: string | null | undefined): boolean {
  return !!pathname && SESSION_PAGE.test(pathname);
}

// isFullFrame reports whether the URL asks for a session page full-frame.
// Any other page ignores the parameter.
export function isFullFrame(
  pathname: string | null | undefined,
  searchParams: Pick<URLSearchParams, 'get'> | null | undefined,
): boolean {
  return isSessionPage(pathname) && searchParams?.get(FULL_FRAME_PARAM) === FULL_FRAME_VALUE;
}

export function useFullFrame(): boolean {
  return isFullFrame(usePathname(), useSearchParams());
}

// fullFrameHref is the full-frame URL of a session page.
export function fullFrameHref(path: string): string {
  return `${path}?${FULL_FRAME_PARAM}=${FULL_FRAME_VALUE}`;
}

// FullFrameBackLink goes to the session's normal page, in the console.
export function FullFrameBackLink({ className = '' }: { className?: string }) {
  const pathname = usePathname() ?? '/interactive';
  return (
    <Link
      href={pathname}
      title="Show this session in the console"
      className={`rounded-sm bg-gray-900/60 px-1.5 py-0.5 text-[11px] leading-none text-white opacity-50 hover:opacity-100 focus:opacity-100 ${className}`}
    >
      Console
    </Link>
  );
}

// FullFrame fills what AppShell leaves of the window below its banners
// with children. backLink=false is for a viewer that places the link
// itself (the desktop, in its own toolbar).
export function FullFrame({
  children,
  backLink = true,
}: {
  children: React.ReactNode;
  backLink?: boolean;
}) {
  return (
    <div data-testid="full-frame" className="absolute inset-0 flex flex-col bg-gray-50">
      <div className="relative min-h-0 flex-1">{children}</div>
      {backLink && <FullFrameBackLink className="absolute right-1 top-1 z-10" />}
    </div>
  );
}

// FullFrameMessage centres a session's waiting or error state in the
// frame.
export function FullFrameMessage({ children }: { children: React.ReactNode }) {
  return (
    <div className="flex h-full items-center justify-center overflow-auto p-6">
      <div className="w-full max-w-2xl space-y-4">{children}</div>
    </div>
  );
}

// FullWindowLink opens the page it is on full-frame, in a new tab.
export function FullWindowLink() {
  const pathname = usePathname();
  if (!isSessionPage(pathname)) return null;
  return (
    <a
      href={fullFrameHref(pathname ?? '')}
      target="_blank"
      rel="noreferrer"
      className="text-xs text-gray-500 hover:text-gray-700"
      title="Open this session on its own, in a new tab"
    >
      Full window ↗
    </a>
  );
}
