import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { EmailText, SignInSummary, SignInTable, requestEmail } from './SignInDetails';

describe('SignInDetails', () => {
  it('prefers the verified email, else marks the provider\'s unverified', () => {
    expect(requestEmail({ email: 'a@x.edu', sign_in: { email: 'b@x.edu' } })).toEqual({ email: 'a@x.edu', verified: true });
    expect(requestEmail({ sign_in: { email: 'b@x.edu' } })).toEqual({ email: 'b@x.edu', verified: false });
    expect(requestEmail({ sign_in: { email: 'b@x.edu', email_verified: 'true' } })).toEqual({ email: 'b@x.edu', verified: true });
    expect(requestEmail({ sign_in: { email_verified: 'true' } })).toBeNull();

    const { rerender } = render(<EmailText req={{ sign_in: { email: 'b@x.edu', email_verified: 'false' } }} />);
    expect(screen.getByText('unverified')).toBeInTheDocument();
    rerender(<EmailText req={{ email: 'a@x.edu' }} />);
    expect(screen.queryByText('unverified')).toBeNull();
    rerender(<EmailText req={{}} />);
    expect(screen.getByText('—')).toBeInTheDocument();
  });

  it('summarizes the ePPN and the identity provider', () => {
    render(<SignInSummary claims={{ eppn: 'bb@wisc.edu', idp: 'https://idp.wisc.edu', idp_name: 'UW-Madison' }} />);
    expect(screen.getByText('bb@wisc.edu')).toBeInTheDocument();
    expect(screen.getByText('via UW-Madison')).toBeInTheDocument();
  });

  it('lists every claim, as text', () => {
    render(
      <SignInTable
        claims={{
          eppn: 'bb@wisc.edu',
          email: 'bb@x.edu',
          affiliation: 'faculty@wisc.edu; member@wisc.edu',
          given_name: '<b>Bri</b>',
          email_verified: 'false',
        }}
      />,
    );
    expect(screen.getByText('ePPN')).toBeInTheDocument();
    expect(screen.getByText('Affiliation')).toBeInTheDocument();
    expect(screen.getByText('faculty@wisc.edu; member@wisc.edu')).toBeInTheDocument();
    expect(screen.getByText('<b>Bri</b>')).toBeInTheDocument();
    expect(screen.getByText('bb@x.edu')).toHaveTextContent('unverified');
    // email_verified decides the mark; it is not a row of its own.
    expect(screen.queryByText('false')).toBeNull();
  });

  it('says when the provider sent nothing', () => {
    render(<SignInTable claims={{}} />);
    expect(screen.getByText('The identity provider sent no details about this person.')).toBeInTheDocument();
  });
});
