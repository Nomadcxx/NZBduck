import React, { useEffect, useId, useRef } from 'react';
import { IconAlert, IconClose } from '../icons';

const FOCUSABLE =
  'a[href], button:not([disabled]), textarea:not([disabled]), input:not([disabled]):not([type="hidden"]), select:not([disabled]), [tabindex]:not([tabindex="-1"])';

interface ModalProps {
  open: boolean;
  title: string;
  description?: string;
  onClose: () => void;
  maxWidth?: number;
  variant?: 'dialog' | 'drawer';
  children: React.ReactNode;
}

export const Modal: React.FC<ModalProps> = ({
  open,
  title,
  description,
  onClose,
  maxWidth = 620,
  variant = 'dialog',
  children,
}) => {
  const titleId = useId();
  const descId = useId();
  const cardRef = useRef<HTMLDivElement>(null);
  const bodyRef = useRef<HTMLDivElement>(null);
  const returnFocusRef = useRef<HTMLElement | null>(null);

  useEffect(() => {
    if (!open) return;
    returnFocusRef.current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    const prevOverflow = document.body.style.overflow;
    document.body.style.overflow = 'hidden';

    const card = cardRef.current;
    if (variant === 'drawer') {
      card?.focus({ preventScroll: true });
      if (bodyRef.current) bodyRef.current.scrollTop = 0;
    } else {
      const focusables = card ? Array.from(card.querySelectorAll<HTMLElement>(FOCUSABLE)) : [];
      const initial = focusables.find((el) => !el.dataset.modalClose) || focusables[0] || card;
      initial?.focus({ preventScroll: true });
    }

    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        e.preventDefault();
        onClose();
        return;
      }
      if (e.key === 'Tab' && card) {
        const items = Array.from(card.querySelectorAll<HTMLElement>(FOCUSABLE)).filter(
          (el) => el.offsetParent !== null,
        );
        if (items.length === 0) {
          e.preventDefault();
          card.focus();
          return;
        }
        const first = items[0];
        const last = items[items.length - 1];
        if (e.shiftKey) {
          if (document.activeElement === first || !card.contains(document.activeElement)) {
            e.preventDefault();
            last.focus();
          }
        } else if (document.activeElement === last || !card.contains(document.activeElement)) {
          e.preventDefault();
          first.focus();
        }
      }
    };

    document.addEventListener('keydown', onKeyDown);
    return () => {
      document.removeEventListener('keydown', onKeyDown);
      document.body.style.overflow = prevOverflow;
      if (returnFocusRef.current && document.contains(returnFocusRef.current)) {
        returnFocusRef.current.focus();
      }
    };
  }, [open, onClose, variant]);

  if (!open) return null;

  const isDrawer = variant === 'drawer';

  return (
    <div
      className={`modal-backdrop ${isDrawer ? 'drawer-mode' : ''}`}
      role="presentation"
      onMouseDown={(e) => {
        if (e.target === e.currentTarget) onClose();
      }}
    >
      <div
        ref={cardRef}
        className={isDrawer ? 'inspector-drawer' : 'modal-card'}
        style={{ maxWidth }}
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        aria-describedby={description ? descId : undefined}
        tabIndex={-1}
      >
        <div className="modal-header">
          <div style={{ minWidth: 0 }}>
            <h2 id={titleId} className="modal-title">{title}</h2>
            {description && (
              <p id={descId} className="modal-desc">
                {description}
              </p>
            )}
          </div>
          <button
            type="button"
            className="btn btn-icon"
            data-modal-close="true"
            aria-label={`Close ${title}`}
            onClick={onClose}
          >
            <IconClose />
          </button>
        </div>
        <div ref={bodyRef} className="modal-body">{children}</div>
      </div>
    </div>
  );
};

interface ConfirmDialogProps {
  open: boolean;
  title: string;
  description: string;
  confirmLabel?: string;
  cancelLabel?: string;
  danger?: boolean;
  busy?: boolean;
  onConfirm: () => void;
  onCancel: () => void;
}

export const ConfirmDialog: React.FC<ConfirmDialogProps> = ({
  open,
  title,
  description,
  confirmLabel = 'Confirm',
  cancelLabel = 'Cancel',
  danger = true,
  busy = false,
  onConfirm,
  onCancel,
}) => (
  <Modal open={open} title={title} description={description} onClose={onCancel} maxWidth={480}>
    <div className="btn-row modal-footer-actions">
      <button type="button" className="btn" disabled={busy} onClick={onCancel}>
        {cancelLabel}
      </button>
      <button
        type="button"
        className={`btn ${danger ? 'btn-danger-solid' : 'btn-primary'}`}
        disabled={busy}
        onClick={onConfirm}
      >
        {busy ? 'Working...' : confirmLabel}
      </button>
    </div>
  </Modal>
);

export interface FormFieldError {
  fieldId: string;
  message: string;
}

export const ErrorSummary: React.FC<{
  errors: FormFieldError[];
  summaryRef?: React.RefObject<HTMLDivElement | null>;
  title?: string;
}> = ({ errors, summaryRef, title = 'Please fix the following issues' }) => {
  if (errors.length === 0) return null;
  return (
    <div ref={summaryRef} className="alert alert-error error-summary" role="alert" tabIndex={-1}>
      <IconAlert />
      <div style={{ minWidth: 0 }}>
        <strong>{title}</strong>
        <ul className="error-summary-list">
          {errors.map((err, i) => (
            <li key={`${err.fieldId}-${i}`}>
              {err.fieldId ? (
                <a
                  href={`#${err.fieldId}`}
                  onClick={(e) => {
                    e.preventDefault();
                    document.getElementById(err.fieldId)?.focus();
                  }}
                >
                  {err.message}
                </a>
              ) : (
                <span>{err.message}</span>
              )}
            </li>
          ))}
        </ul>
      </div>
    </div>
  );
};
