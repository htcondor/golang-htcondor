'use client';

// ProjectInviteDialog shows a project's invite link, to copy or to show
// as a QR code: on a slide, a handout, a door.

import { useEffect, useRef, useState } from 'react';
import { QRCodeCanvas, QRCodeSVG } from 'qrcode.react';
import { Modal } from './Modal';
import { CopyLine } from './CopyLine';
import { inviteURL } from '@/lib/projectInvite';

// The downloaded PNG's width in pixels: enough to stay sharp on a
// projected slide.
const PNG_SIZE = 1024;

function save(blob: Blob, name: string) {
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url;
  a.download = name;
  document.body.appendChild(a);
  a.click();
  a.remove();
  URL.revokeObjectURL(url);
}

export function ProjectInviteDialog({ project, onClose }: { project: string; onClose: () => void }) {
  const url = inviteURL(window.location.origin, project);
  const svg = useRef<SVGSVGElement>(null);
  const canvas = useRef<HTMLCanvasElement>(null);
  // The PNG is drawn only when asked for, on a canvas never shown.
  const [png, setPng] = useState(false);
  const file = `invite-${project}`;

  const downloadSVG = () => {
    if (!svg.current) return;
    const text = new XMLSerializer().serializeToString(svg.current);
    save(new Blob([text], { type: 'image/svg+xml' }), `${file}.svg`);
  };
  // The canvas draws itself in its own effect, which runs before this one.
  useEffect(() => {
    if (!png) return;
    const done = () => setPng(false);
    if (!canvas.current) return done();
    canvas.current.toBlob((blob) => {
      if (blob) save(blob, `${file}.png`);
      done();
    }, 'image/png');
  }, [png, file]);

  return (
    <Modal title={`Invite to ${project}`} onClose={onClose}>
      <div className="space-y-4 text-sm text-gray-700">
        <p>
          One link for everyone: people with an account ask to join {project}, and people without one request an account
          with {project} filled in.
        </p>
        <CopyLine text={url} />
        <QRCodeSVG
          ref={svg}
          value={url}
          size={PNG_SIZE / 4}
          marginSize={4}
          level="M"
          role="img"
          aria-label={`QR code for ${url}`}
          data-testid="invite-qr"
          className="mx-auto h-auto w-full max-w-sm"
        />
        {png && (
          <QRCodeCanvas ref={canvas} value={url} size={PNG_SIZE} marginSize={4} level="M" className="hidden" aria-hidden="true" />
        )}
        <div className="flex justify-end gap-2">
          <button
            type="button"
            onClick={() => setPng(true)}
            className="rounded-sm border border-gray-300 bg-white px-3 py-1 text-sm hover:bg-gray-100"
          >
            Download PNG
          </button>
          <button
            type="button"
            onClick={downloadSVG}
            className="rounded-sm border border-gray-300 bg-white px-3 py-1 text-sm hover:bg-gray-100"
          >
            Download SVG
          </button>
        </div>
      </div>
    </Modal>
  );
}
