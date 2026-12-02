import { useEffect, useId, useRef, type ReactNode, type SyntheticEvent } from 'react';
import { cx } from './cx';

type DialogProps = Readonly<{
  title: string;
  wide?: boolean;
  children: ReactNode;
  onCancel: () => void;
}>;

/** A modal native dialog: focus starts on its first field or button, the browser keeps Tab inside and Escape cancels, and focus returns to the opener. */
export function Dialog({ title, wide = false, children, onCancel }: DialogProps) {
  const titleId = useId();
  const box = useRef<HTMLDialogElement>(null);

  useEffect(() => {
    const dialog = box.current;
    const opener = document.activeElement;
    dialog?.showModal();
    dialog?.querySelector<HTMLElement>('input, button')?.focus();
    return () => {
      dialog?.close();
      if (opener instanceof HTMLElement) opener.focus();
    };
  }, []);

  // The browser fires cancel on Escape; the parent decides whether the dialog goes away.
  function onCancelEvent(event: SyntheticEvent) {
    event.preventDefault();
    onCancel();
  }

  return (
    <dialog
      ref={box}
      aria-labelledby={titleId}
      onCancel={onCancelEvent}
      className={cx(
        'm-auto w-full rounded-lg border border-divider bg-surface-raised p-5 text-content shadow-card backdrop:bg-black/50 sm:p-6',
        wide ? 'max-w-[640px]' : 'max-w-[440px]',
      )}
    >
      <h2 id={titleId} className="mb-2 text-lg font-semibold">{title}</h2>
      {children}
    </dialog>
  );
}
