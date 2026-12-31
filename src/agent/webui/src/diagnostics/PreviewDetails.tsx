import { useEffect, useRef, type ReactNode } from "react";
import type { ReceiverStats } from "./adbVideo";

// Match the HDMI preview's disclosure and the workspace menu's dismissal
// behavior. The panel is outside the control bar's layout.
function PreviewDetails({
  label,
  title,
  icon,
  children,
}: {
  label: string;
  title: string;
  icon: ReactNode;
  children: ReactNode;
}) {
  const root = useRef<HTMLDetailsElement>(null);
  useEffect(() => {
    const details = root.current!;
    const outside = (event: Event) => {
      if (details.open && !details.contains(event.target as Node))
        details.open = false;
    };
    const escape = (event: KeyboardEvent) => {
      if (details.open && event.key === "Escape") {
        details.open = false;
        details.querySelector("summary")?.focus();
      }
    };
    document.addEventListener("pointerdown", outside);
    document.addEventListener("focusin", outside);
    document.addEventListener("keydown", escape);
    return () => {
      document.removeEventListener("pointerdown", outside);
      document.removeEventListener("focusin", outside);
      document.removeEventListener("keydown", escape);
    };
  }, []);
  return (
    <details className="preview-details" ref={root}>
      <summary className="topbar-icon-btn" aria-label={label} title={title}>
        <svg viewBox="0 0 24 24" aria-hidden="true">
          {icon}
        </svg>
      </summary>
      <div className="preview-popover">
        <h2>{title}</h2>
        {children}
      </div>
    </details>
  );
}

export function PreviewHelp() {
  return (
    <PreviewDetails
      label="Preview help"
      title="Controls and shortcuts"
      icon={
        <>
          <circle cx="12" cy="12" r="9" />
          <path d="M12 11v6m0-10v1" />
        </>
      }
    >
      {document.body.dataset.wda === "true" ? (
        <>
          <p>
            Confirm that the paired WDA runner and the shared screen belong to
            the same iPhone. Enable control to tap, hold or drag in portrait.
          </p>
          <p>
            Paste Unicode text or use the text box for an input method. WDA
            supports Enter, Tab and Backspace. Use the phone for pinch gestures.
          </p>
          <p>
            Review system alerts here even when they are hidden from the screen
            share.
          </p>
        </>
      ) : (
        <>
          <p>
            <strong>Control.</strong> Pair Bluetooth HID, turn the phone upright
            and enable control. Click, hold or drag on the phone image.
          </p>
          <p>
            <strong>Keyboard.</strong> Click a text field on the phone image to
            type or paste up to 128 printable ASCII characters. Press Esc to
            release keyboard focus. Use the phone keyboard for other languages.
          </p>
          <p>
            <strong>Zoom.</strong> Pinch with two fingers, use Ctrl + wheel, or
            hold Option / Alt and drag up to zoom in or down to zoom out.
          </p>
        </>
      )}
      <p>
        <strong>Playback.</strong> Pausing the preview keeps screen sharing
        active on the phone.
      </p>
    </PreviewDetails>
  );
}

export type PreviewStats = {
  source: string;
  size?: string;
  fps?: string;
  receiver?: ReceiverStats;
};

export function StreamStatus({ stats }: { stats: PreviewStats }) {
  const { source, size, fps, receiver } = stats;
  return (
    <div className="preview-stream">
      <PreviewDetails
        label="Stream statistics"
        title="Stream statistics"
        icon={<path d="M4 19v-5m5 5V9m5 10V5m5 14V3" />}
      >
        <dl>
          <dt>Source</dt>
          <dd>{source}</dd>
          <dt>Resolution</dt>
          <dd>{size ?? "—"}</dd>
          <dt>Frame rate</dt>
          <dd>{fps ? fps + " fps" : "—"}</dd>
          {receiver && (
            <>
              <dt>Decoded frames</dt>
              <dd>{receiver.decoded ?? "—"}</dd>
              <dt>Dropped frames</dt>
              <dd>{receiver.dropped ?? "—"}</dd>
              <dt>Lost packets</dt>
              <dd>{receiver.lost ?? "—"}</dd>
              <dt>Jitter buffer</dt>
              <dd>
                {receiver.bufferMs === undefined
                  ? "—"
                  : receiver.bufferMs + " ms"}
              </dd>
            </>
          )}
        </dl>
      </PreviewDetails>
      <div className="preview-readout" role="status" aria-live="off">
        <span>{source}</span>
        <span>{size ?? "—"}</span>
        <span>{fps ? fps + " fps" : "—"}</span>
      </div>
    </div>
  );
}
