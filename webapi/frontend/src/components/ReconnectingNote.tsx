// The note a session page shows while the server cannot be reached,
// in place of an error: the session itself is most likely fine.
export function ReconnectingNote() {
  return (
    <p role="status" className="text-xs text-gray-500">
      Reconnecting to the server…
    </p>
  );
}
