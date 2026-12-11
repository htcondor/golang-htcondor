// The SSH gateway's address, for the documentation's shell examples.
//
// The pages reach the gateway as $GATEWAY and $GATEWAY_PORT, which a
// block near the top of each asks the access point for. A reader signed
// in to the console has a session that can ask on their behalf, so the
// commands are shown with the address already in them and work pasted
// on their own, with no token and no jq.
//
// Only the server knows the address: the gateway's listen port is
// usually published under another name and port, and the server reports
// one only when the operator configured it (HTTP_API_SSH_GATEWAY_HOST).
// Absent that, or for a reader with no session, the variables stay.
//
// Not api.ts's fetchJSON: that sends a 401 to the login page, and the
// documentation is public. whoami answers a reader with no session with
// a 200, so asking it first keeps the certificate endpoint from being
// asked -- and from logging a 401 -- for someone who could not use the
// answer.

export interface Gateway {
  host: string;
  port: number;
}

/** A host safe to print into a shell command: a name or an address. */
const HOST = /^[A-Za-z0-9.-]+$|^\[[0-9A-Fa-f:.]+\]$/;

let pending: Promise<Gateway | null> | null = null;

async function fetchGateway(): Promise<Gateway | null> {
  try {
    const who = await fetch('/api/v1/whoami', { credentials: 'same-origin' });
    if (!who.ok || (await who.json())?.authenticated !== true) return null;
    const res = await fetch('/api/v1/ssh/ca', { credentials: 'same-origin' });
    if (!res.ok) return null;
    return gatewayFrom(await res.json());
  } catch {
    return null;
  }
}

/** The address in a certificate-authority response, when it names one. */
export function gatewayFrom(ca: unknown): Gateway | null {
  const { gateway_host: host, gateway_port: port } = (ca ?? {}) as Record<string, unknown>;
  if (typeof host !== 'string' || !HOST.test(host)) return null;
  // An absent port is the SSH default, not an instruction: the server
  // reports one only when the operator wrote it.
  const valid = typeof port === 'number' && Number.isInteger(port) && port > 0 && port < 65536;
  return { host, port: valid ? port : 22 };
}

/** The gateway, asked for once per page load however many blocks want it. */
export function loadGateway(): Promise<Gateway | null> {
  pending ??= fetchGateway();
  return pending;
}

/** Forget the answer, so a test can ask again. */
export function resetGatewayForTests(): void {
  pending = null;
}

/** Whether a code block's text uses the gateway variables. */
export function usesGateway(text: string): boolean {
  return /\$GATEWAY(_PORT)?\b/.test(text);
}

/**
 * A code block's text with the gateway's address in place of the
 * variables. The lines that ask the access point for it become plain
 * assignments, so the block that sets them still does and a later
 * script that reads them from the environment still finds them.
 */
export function substituteGateway(text: string, gw: Gateway): string {
  return text
    .replace(/^export GATEWAY=\$\(.*\)$/gm, `export GATEWAY=${gw.host}`)
    .replace(/^export GATEWAY_PORT=\$\(.*\)$/gm, `export GATEWAY_PORT=${gw.port}`)
    .replace(/\$GATEWAY_PORT\b/g, String(gw.port))
    .replace(/\$GATEWAY\b/g, gw.host);
}
