import { type ReactNode, useLayoutEffect, useRef } from "react";
import { createPortal } from "react-dom";

/** A dialog on top of the page. Mount it to open it, and unmount it in onClose. */
export function Modal({
  labelledBy,
  busy = false,
  onClose,
  children,
}: {
  /** The ID of the heading inside. */
  labelledBy: string;
  /** Keeps Escape from closing it, such as while a request is on its way. */
  busy?: boolean;
  onClose: () => void;
  children: ReactNode;
}) {
  const dialogRef = useRef<HTMLDialogElement | null>(null);

  useLayoutEffect(() => {
    const dialog = dialogRef.current;
    dialog?.showModal();
    // Close it while it is still on the page, so that the browser returns the focus.
    return () => dialog?.close();
  }, []);

  // On <body>, so that it does not count as the last child of a `space-y-*` container.
  return createPortal(
    <dialog
      ref={dialogRef}
      aria-labelledby={labelledBy}
      onCancel={(e) => {
        if (busy) e.preventDefault();
      }}
      // React's development mode closes and reopens the dialog once.
      onClose={() => {
        if (!dialogRef.current?.open) onClose();
      }}
      className="confirm-dialog m-auto max-h-[calc(100dvh-2rem)] w-[calc(100%-2rem)] max-w-md overflow-y-auto rounded-lg border border-border-strong bg-surface p-0 text-ink shadow-float"
    >
      {children}
    </dialog>,
    document.body,
  );
}
