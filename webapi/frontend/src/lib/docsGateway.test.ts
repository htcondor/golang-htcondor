import { afterEach, describe, expect, it, vi } from 'vitest';

import {
  gatewayFrom,
  loadGateway,
  resetGatewayForTests,
  substituteGateway,
  usesGateway,
} from './docsGateway';

const gw = { host: 'gw.example.org', port: 2200 };

describe('substituteGateway', () => {
  it('puts the address in a command', () => {
    expect(substituteGateway('sftp -P "$GATEWAY_PORT" "+jobs@$GATEWAY"', gw)).toBe(
      'sftp -P "2200" "+jobs@gw.example.org"',
    );
    expect(substituteGateway(`rsync -e "ssh -p $GATEWAY_PORT" "+jobs@$GATEWAY:outputs/" .`, gw)).toBe(
      'rsync -e "ssh -p 2200" "+jobs@gw.example.org:outputs/" .',
    );
  });

  it('turns the block that asks for it into plain assignments', () => {
    const block = [
      `export GATEWAY=$(apcurl "$AP/api/v1/ssh/ca" | jq -r '.gateway_host // empty')`,
      `export GATEWAY_PORT=$(apcurl "$AP/api/v1/ssh/ca" | jq -r '.gateway_port // 22')`,
      'echo "SSH gateway: ${GATEWAY:-not published, ask your site} port $GATEWAY_PORT"',
    ].join('\n');
    expect(substituteGateway(block, gw)).toBe(
      [
        'export GATEWAY=gw.example.org',
        'export GATEWAY_PORT=2200',
        'echo "SSH gateway: ${GATEWAY:-not published, ask your site} port 2200"',
      ].join('\n'),
    );
  });

  it('leaves other variables alone', () => {
    const text = 'echo "$GATEWAYS $AP $GATEWAY_PORTS"';
    expect(substituteGateway(text, gw)).toBe(text);
  });
});

describe('usesGateway', () => {
  it('sees either variable', () => {
    expect(usesGateway('ssh -p "$GATEWAY_PORT" x')).toBe(true);
    expect(usesGateway('ssh "$GATEWAY"')).toBe(true);
    expect(usesGateway('apcurl "$AP/api/v1/ping"')).toBe(false);
  });
});

describe('gatewayFrom', () => {
  it('reads the host and port', () => {
    expect(gatewayFrom({ gateway_host: 'gw.example.org', gateway_port: 2200 })).toEqual(gw);
  });

  it('reads an absent port as the SSH default', () => {
    expect(gatewayFrom({ gateway_host: 'gw.example.org' })).toEqual({ host: 'gw.example.org', port: 22 });
  });

  it('answers nothing without a host', () => {
    expect(gatewayFrom({ public_key: 'ssh-ed25519 AAAA' })).toBeNull();
    expect(gatewayFrom(null)).toBeNull();
  });

  it('refuses a host that is not a name or an address', () => {
    expect(gatewayFrom({ gateway_host: 'gw.example.org; rm -rf ~' })).toBeNull();
    expect(gatewayFrom({ gateway_host: '$(id)' })).toBeNull();
    expect(gatewayFrom({ gateway_host: '[2001:db8::1]' })).toEqual({ host: '[2001:db8::1]', port: 22 });
  });
});

describe('loadGateway', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    resetGatewayForTests();
  });

  const stub = (routes: Record<string, Response>) => {
    const fetch = vi.fn(async (url: string) => routes[url] ?? new Response('', { status: 404 }));
    vi.stubGlobal('fetch', fetch);
    return fetch;
  };

  it('asks for the certificate authority only for a signed-in reader', async () => {
    const fetch = stub({ '/api/v1/whoami': Response.json({ authenticated: false }) });
    expect(await loadGateway()).toBeNull();
    expect(fetch).toHaveBeenCalledTimes(1);
  });

  it('answers the address for a signed-in reader, once per page', async () => {
    const fetch = stub({
      '/api/v1/whoami': Response.json({ authenticated: true }),
      '/api/v1/ssh/ca': Response.json({ gateway_host: 'gw.example.org', gateway_port: 2200 }),
    });
    expect(await loadGateway()).toEqual(gw);
    expect(await loadGateway()).toEqual(gw);
    expect(fetch).toHaveBeenCalledTimes(2);
  });

  it('answers nothing when there is no certificate authority', async () => {
    stub({
      '/api/v1/whoami': Response.json({ authenticated: true }),
      '/api/v1/ssh/ca': Response.json({ error: 'no CA' }, { status: 503 }),
    });
    expect(await loadGateway()).toBeNull();
  });
});
