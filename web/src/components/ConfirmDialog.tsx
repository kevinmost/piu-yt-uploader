import { useCallback, useEffect, useId, useRef, useState } from "react";
import { createPortal } from "react-dom";

export interface ConfirmDialogOptions {
  title: string;
  message: string;
  confirmLabel?: string;
  cancelLabel?: string;
  tone?: "danger" | "warn";
}

interface ConfirmDialogProps {
  options: ConfirmDialogOptions | null;
  onResult: (confirmed: boolean) => void;
}

export function ConfirmDialog({ options, onResult }: ConfirmDialogProps) {
  const dialogRef = useRef<HTMLDialogElement | null>(null);
  const cancelBtnRef = useRef<HTMLButtonElement | null>(null);
  const titleId = useId();
  const descId = useId();

  useEffect(() => {
    const dialog = dialogRef.current;
    if (!dialog) return;

    if (options) {
      dialog.returnValue = "";
      if (!dialog.open) {
        dialog.showModal();
      }
      // Explicitly focus the safe Cancel action on every open (React does not re-run autoFocus on reused elements).
      cancelBtnRef.current?.focus();
    } else if (dialog.open) {
      dialog.close("");
    }
  }, [options]);

  useEffect(() => {
    const dialog = dialogRef.current;
    return () => {
      // If the owner stops rendering the dialog while it is open (e.g. an early-return branch), cancel the pending
      // confirm so it neither hangs nor reopens later with stale options. A removed dialog keeps its `open` attribute.
      if (dialog?.open) {
        onResult(false);
      }
    };
  }, [onResult]);

  const handleClose = () => {
    const dialog = dialogRef.current;
    const confirmed = dialog?.returnValue === "confirm";
    if (dialog) {
      dialog.returnValue = "";
    }
    onResult(confirmed);
  };

  const confirmBtnClass =
    options?.tone === "warn"
      ? "bg-amber-400 text-slate-950 hover:bg-amber-300"
      : "bg-red-700 text-white hover:bg-red-600";

  return (
    <dialog
      ref={dialogRef}
      aria-labelledby={titleId}
      aria-describedby={descId}
      onClose={handleClose}
      className="confirm-dialog m-auto w-[calc(100%-2rem)] max-w-md rounded-2xl border border-border-strong bg-surface p-0 text-ink shadow-2xl shadow-black/60"
    >
      {options ? (
        <form method="dialog" className="space-y-4 p-5 sm:p-6">
          <div className="space-y-2">
            <h1 id={titleId} className="text-base font-semibold tracking-tight text-ink">
              {options.title}
            </h1>
            <p id={descId} className="text-sm leading-relaxed text-muted">
              {options.message}
            </p>
          </div>

          <div className="flex flex-wrap justify-end gap-2.5 pt-1">
            <button
              ref={cancelBtnRef}
              type="submit"
              value="cancel"
              className="inline-flex min-h-9 items-center justify-center rounded-xl border border-border-strong bg-elevated px-4 py-2 text-xs font-semibold text-ink transition hover:bg-border focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-indigo-300"
            >
              {options.cancelLabel || "Cancel"}
            </button>
            <button
              type="submit"
              value="confirm"
              className={`inline-flex min-h-9 items-center justify-center rounded-xl px-4 py-2 text-xs font-semibold shadow-sm transition focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-indigo-300 ${confirmBtnClass}`}
            >
              {options.confirmLabel || "Confirm"}
            </button>
          </div>
        </form>
      ) : null}
    </dialog>
  );
}

export function useConfirmDialog() {
  const [options, setOptions] = useState<ConfirmDialogOptions | null>(null);
  const resolveRef = useRef<((confirmed: boolean) => void) | null>(null);

  useEffect(() => {
    return () => {
      resolveRef.current?.(false);
      resolveRef.current = null;
    };
  }, []);

  const confirm = useCallback((nextOptions: ConfirmDialogOptions): Promise<boolean> => {
    if (resolveRef.current) {
      resolveRef.current(false);
      resolveRef.current = null;
    }
    return new Promise<boolean>((resolve) => {
      resolveRef.current = resolve;
      setOptions(nextOptions);
    });
  }, []);

  const handleResult = useCallback((confirmed: boolean) => {
    const resolve = resolveRef.current;
    resolveRef.current = null;
    setOptions(null);
    resolve?.(confirmed);
  }, []);

  return {
    confirm,
    // Portal to <body> so the hidden <dialog> never becomes the last child of a `space-y-*` container, which would
    // give the real last child an unwanted bottom margin.
    dialog: createPortal(<ConfirmDialog options={options} onResult={handleResult} />, document.body),
  };
}
