'use client';

// What the person's identity provider said about them when they signed in
// and asked for access: shown to the administrators and project leads
// deciding the request. All of it is the provider's text; render it as text
// only.

export type SignInClaims = Record<string, string>;

// The claims shown, in order, with their labels. email_verified is not a
// row: it decides whether the email is marked unverified.
const ROWS: { key: string; label: string }[] = [
  { key: 'name', label: 'Name' },
  { key: 'given_name', label: 'Given name' },
  { key: 'family_name', label: 'Family name' },
  { key: 'email', label: 'Email' },
  { key: 'eppn', label: 'ePPN' },
  { key: 'eptid', label: 'ePTID' },
  { key: 'affiliation', label: 'Affiliation' },
  { key: 'ou', label: 'Organizational unit' },
  { key: 'idp_name', label: 'Identity provider' },
  { key: 'idp', label: 'Identity provider ID' },
  { key: 'sub', label: 'Subject' },
  { key: 'iss', label: 'Issuer' },
];

// requestEmail is the email to show for a request: the verified one when
// there is one, else the one the provider sent, marked unverified.
export function requestEmail(req: { email?: string; sign_in?: SignInClaims }): { email: string; verified: boolean } | null {
  if (req.email) return { email: req.email, verified: true };
  const email = req.sign_in?.email;
  if (!email) return null;
  return { email, verified: req.sign_in?.email_verified === 'true' };
}

// EmailText is a request's email, with "unverified" after one the provider
// did not verify.
export function EmailText({ req }: { req: { email?: string; sign_in?: SignInClaims } }) {
  const e = requestEmail(req);
  if (!e) return <>—</>;
  return (
    <>
      {e.email}
      {!e.verified && <span className="ml-1 rounded-sm bg-amber-50 px-1 text-[11px] text-amber-800">unverified</span>}
    </>
  );
}

// SignInSummary is the lines a table row shows under the identity: the
// ePPN and the identity provider's name, when the provider sent them.
export function SignInSummary({ claims }: { claims?: SignInClaims }) {
  if (!claims) return null;
  const idp = claims.idp_name || claims.idp;
  return (
    <>
      {claims.eppn && (
        <span className="block text-xs text-gray-600">
          ePPN <span className="font-mono">{claims.eppn}</span>
        </span>
      )}
      {idp && <span className="block text-xs text-gray-500">via {idp}</span>}
    </>
  );
}

// SignInTable is every claim the provider sent, one per row.
export function SignInTable({ claims }: { claims?: SignInClaims }) {
  const rows = ROWS.filter((r) => claims?.[r.key]);
  if (!claims || rows.length === 0) {
    return <p className="text-xs text-gray-500">The identity provider sent no details about this person.</p>;
  }
  const unverified = claims.email_verified !== 'true';
  return (
    <dl className="grid grid-cols-[max-content_1fr] gap-x-3 gap-y-0.5 text-xs">
      {rows.map((r) => (
        <div key={r.key} className="contents">
          <dt className="text-gray-500">{r.label}</dt>
          <dd className="break-all text-gray-800">
            {claims[r.key]}
            {r.key === 'email' && unverified && (
              <span className="ml-1 rounded-sm bg-amber-50 px-1 text-[11px] text-amber-800">unverified</span>
            )}
          </dd>
        </div>
      ))}
    </dl>
  );
}

// SignInDetails is SignInTable behind a disclosure.
export function SignInDetails({ claims, open }: { claims?: SignInClaims; open?: boolean }) {
  if (!claims || Object.keys(claims).length === 0) return null;
  return (
    <details className="mt-1 text-xs" open={open}>
      <summary className="cursor-pointer select-none text-brand-700 hover:underline">Sign-in details</summary>
      <div className="mt-1">
        <SignInTable claims={claims} />
      </div>
    </details>
  );
}
