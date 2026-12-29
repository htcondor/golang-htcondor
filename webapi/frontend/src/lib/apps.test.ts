import { describe, expect, it } from 'vitest';
import { appRoute, desktopWebSocketURL, webSocketURL } from './apps';

describe('desktopWebSocketURL', () => {
  it('uses wss on an https page, on the page origin', () => {
    expect(
      desktopWebSocketURL(
        { protocol: 'https:', host: 'ap.example.edu' },
        '/api/v1/jobs/12.0/proxy/unix/desktop.sock/',
      ),
    ).toBe('wss://ap.example.edu/api/v1/jobs/12.0/proxy/unix/desktop.sock/websockify');
  });

  it('uses ws on http, keeps the port, and supplies a missing slash', () => {
    expect(
      desktopWebSocketURL(
        { protocol: 'http:', host: 'localhost:8080' },
        '/api/v1/jobs/12.0/proxy/unix/desktop.sock',
      ),
    ).toBe('ws://localhost:8080/api/v1/jobs/12.0/proxy/unix/desktop.sock/websockify');
  });

  it('opens a VM desktop on the RFB bridge as it is', () => {
    expect(
      desktopWebSocketURL(
        { protocol: 'https:', host: 'ap.example.edu' },
        '/api/v1/jobs/20.0/proxy/rfb/vnc.sock',
      ),
    ).toBe('wss://ap.example.edu/api/v1/jobs/20.0/proxy/rfb/vnc.sock');
  });
});

describe('webSocketURL', () => {
  it('puts a path on the page origin as ws or wss', () => {
    expect(webSocketURL({ protocol: 'https:', host: 'ap.example.edu' }, '/api/v1/jobs/1.0/proxy/rfb/vnc.sock')).toBe(
      'wss://ap.example.edu/api/v1/jobs/1.0/proxy/rfb/vnc.sock',
    );
    expect(webSocketURL({ protocol: 'http:', host: 'localhost:8080' }, '/x')).toBe('ws://localhost:8080/x');
  });
});

describe('appRoute', () => {
  it('routes each type to its own page', () => {
    expect(appRoute({ type: 'desktop' })).toBe('desktop');
    expect(appRoute({ type: 'code-server' })).toBe('vscode');
    // A server from before there were two types sends code-server only.
    expect(appRoute({ type: '' })).toBe('vscode');
  });
});
