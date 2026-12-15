'use client';

// ConfirmDialog asks before an action that is hard to undo. The message
// and any fields the action takes (a reason) are its children; the
// action runs only on the confirm button.

import { Modal } from './Modal';

export function ConfirmDialog({
  title,
  confirmLabel,
  onConfirm,
  onClose,
  pending = false,
  error,
  destructive = true,
  children,
}: {
  title: string;
  confirmLabel: string;
  onConfirm: () => void;
  onClose: () => void;
  pending?: boolean;
  error?: string | null;
  // Red for an action that removes or stops something.
  destructive?: boolean;
  children?: React.ReactNode;
}) {
  return (
    <Modal title={title} onClose={onClose}>
      <form
        className="space-y-3 text-sm"
        onSubmit={(e) => {
          e.preventDefault();
          onConfirm();
        }}
      >
        {children}
        {error && (
          <p role="alert" className="rounded-sm border border-red-200 bg-red-50 p-2 text-xs text-red-700">
            {error}
          </p>
        )}
        <div className="flex justify-end gap-2">
          <button type="button" onClick={onClose} className="rounded-sm border border-gray-300 px-3 py-1.5 text-gray-700 hover:bg-gray-50">
            Cancel
          </button>
          <button
            type="submit"
            disabled={pending}
            className={`rounded-sm px-3 py-1.5 font-medium text-white disabled:opacity-60 ${
              destructive ? 'bg-red-600 hover:bg-red-700' : 'bg-brand-600 hover:bg-brand-700'
            }`}
          >
            {pending ? '…' : confirmLabel}
          </button>
        </div>
      </form>
    </Modal>
  );
}
