// Apps: long-lived servers in a job, reached through the job proxy
// (/api/v1/apps). Two types: code-server (VS Code) and desktop.

import type { AppSummary } from '@/lib/api';

// The Interactive page's route segment for an app: where its detail
// page lives. An app with no type is from a server that only had
// code-server.
export type AppRoute = 'vscode' | 'desktop';

export function appRoute(app: Pick<AppSummary, 'type'>): AppRoute {
  return app.type === 'desktop' ? 'desktop' : 'vscode';
}

// desktopWebSocketURL is the WebSocket noVNC opens for a desktop: the
// app's proxy URL on this page's own origin, wss under https. Xvnc
// accepts the WebSocket on any path; "websockify" is what noVNC's own
// pages use, so it reads familiarly in a log. A desktop from a VM image
// is opened on the RFB bridge, whose URL is the WebSocket's as it is.
export function desktopWebSocketURL(
  location: Pick<Location, 'protocol' | 'host'>,
  appURL: string,
): string {
  if (appURL.includes('/proxy/rfb/')) return webSocketURL(location, appURL);
  const path = appURL.endsWith('/') ? appURL : `${appURL}/`;
  return webSocketURL(location, `${path}websockify`);
}

// webSocketURL is a path on this page's own origin as a WebSocket URL,
// wss under https.
export function webSocketURL(location: Pick<Location, 'protocol' | 'host'>, path: string): string {
  const scheme = location.protocol === 'https:' ? 'wss:' : 'ws:';
  return `${scheme}//${location.host}${path}`;
}

// appStateLabel keeps the distinction the API is careful about: an app
// with no slot yet is waiting, not broken.
export function appStateLabel(state: string): string {
  switch (state) {
    case 'waiting':
      return 'Waiting for a slot';
    case 'starting':
      return 'Starting';
    case 'running':
      return 'Ready';
    case 'held':
      return 'Held';
    case 'ended':
      return 'Ended';
    default:
      return state;
  }
}
