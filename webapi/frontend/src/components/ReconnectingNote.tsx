'use client';

// The note a session page shows while the server cannot be reached,
// in place of an error: the session itself is most likely fine.
export function ReconnectingNote() {
  return (
    <p role="status" className="text-xs text-gray-500">
      Reconnecting to the server…
    </p>
  );
}

// The note a session page shows when the server's answer was not the
// API's own -- a sign-in page from a proxy in front of it, most likely.
// Asking again will not help; signing in will.
export function SignInNote() {
  const returnTo =
    typeof window === 'undefined' ? '/' : window.location.pathname + window.location.search;
  return (
    <p role="alert" className="text-sm text-amber-700">
      Your login may have expired.{' '}
      <a href={`/login?return_to=${encodeURIComponent(returnTo)}`} className="underline">
        Sign in again
      </a>
      .
    </p>
  );
}
