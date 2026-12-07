import { useRef, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { trapOverlayKey, useOverlay } from "../conversation/overlays";

export function Modal({
  id,
  titleId,
  className = "",
  close,
  children,
}: {
  id: string;
  titleId: string;
  className?: string;
  close(): void;
  children: ReactNode;
}) {
  const root = useRef<HTMLDivElement>(null);
  useOverlay(true, root);
  return createPortal(
    <div
      id={id}
      className="state-modal"
      role="dialog"
      aria-modal="true"
      aria-labelledby={titleId}
      ref={root}
      onKeyDown={(event) => trapOverlayKey(event, close)}
      onMouseDown={(event) => {
        if (event.target === event.currentTarget) close();
      }}
    >
      <section className={`state-modal-card ${className}`}>{children}</section>
    </div>,
    document.body,
  );
}
