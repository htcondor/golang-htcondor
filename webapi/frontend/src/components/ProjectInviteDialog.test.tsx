import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { QRCodeSVG } from 'qrcode.react';
import { ProjectInviteDialog } from './ProjectInviteDialog';

describe('ProjectInviteDialog', () => {
  afterEach(() => vi.restoreAllMocks());

  it('shows the invite link, its QR code, and saves the code as SVG', async () => {
    const url = `${window.location.origin}/access?project=cs101`;
    const onClose = vi.fn();
    render(<ProjectInviteDialog project="cs101" onClose={onClose} />);

    expect(screen.getByRole('dialog', { name: 'Invite to cs101' })).toBeTruthy();
    expect(screen.getByText(url)).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Copy' })).toBeTruthy();

    const qr = screen.getByTestId('invite-qr');
    expect(qr.tagName.toLowerCase()).toBe('svg');
    expect(qr.getAttribute('aria-label')).toBe(`QR code for ${url}`);
    // It encodes the link: its modules are those of a code made from the
    // link alone.
    const d = qr.querySelectorAll('path')[1]?.getAttribute('d') ?? '';
    expect(d.length).toBeGreaterThan(200);
    const { container } = render(<QRCodeSVG value={url} level="M" marginSize={4} />);
    expect(container.querySelectorAll('path')[1]?.getAttribute('d')).toBe(d);

    const blobs: Blob[] = [];
    const createObjectURL = vi.fn((b: Blob) => {
      blobs.push(b);
      return 'blob:qr';
    });
    Object.assign(URL, { createObjectURL, revokeObjectURL: vi.fn() });
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {});
    fireEvent.click(screen.getByRole('button', { name: 'Download SVG' }));
    expect(click).toHaveBeenCalledTimes(1);
    expect(blobs[0].type).toBe('image/svg+xml');
    const text = await blobs[0].text();
    expect(text).toContain('xmlns="http://www.w3.org/2000/svg"');
    expect(text).toContain(d);
  });

  it('has one link and one code for everybody', () => {
    render(<ProjectInviteDialog project="cs.101" onClose={() => {}} />);
    const dialog = screen.getByRole('dialog', { name: 'Invite to cs.101' });
    expect(screen.getByText(`${window.location.origin}/access?project=cs.101`)).toBeTruthy();
    expect(dialog.textContent?.match(/https?:/g)).toHaveLength(1);
    expect(screen.getAllByRole('img')).toHaveLength(1);
    expect(dialog.textContent).toMatch(/people with an account ask to join cs\.101/);
    expect(dialog.textContent).toMatch(/people without one request an account/);
  });

  it('saves the code as a PNG drawn at slide size', async () => {
    render(<ProjectInviteDialog project="cs101" onClose={() => {}} />);
    // jsdom has no 2D context; the drawing itself is the library's.
    vi.spyOn(HTMLCanvasElement.prototype, 'getContext').mockReturnValue(null);
    const widths: number[] = [];
    vi.spyOn(HTMLCanvasElement.prototype, 'toBlob').mockImplementation(function (this: HTMLCanvasElement, cb: BlobCallback) {
      widths.push(this.width);
      cb(new Blob(['png'], { type: 'image/png' }));
    });
    Object.assign(URL, { createObjectURL: vi.fn(() => 'blob:qr'), revokeObjectURL: vi.fn() });
    const names: string[] = [];
    vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) {
      names.push(this.download);
    });
    fireEvent.click(screen.getByRole('button', { name: 'Download PNG' }));
    await waitFor(() => expect(names).toEqual(['invite-cs101.png']));
    expect(widths[0]).toBeGreaterThanOrEqual(1024);
    // The canvas is gone again.
    await waitFor(() => expect(document.querySelector('canvas')).toBeNull());
  });
});
