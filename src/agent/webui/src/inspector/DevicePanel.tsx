import { useAtomValue } from "jotai";
import { useCallback, useLayoutEffect, useRef, useState } from "react";
import { deviceAtom, deviceFacts, deviceName } from "./device";
import { Loading } from "../ui/Loading";

declare global {
  interface Window {
    AicoVideoPreview?: (signal: AbortSignal) => void;
  }
}

function LiveScreen({ close }: { close: () => void }) {
  const closeButton = useRef<HTMLButtonElement>(null);
  useLayoutEffect(() => {
    const lifetime = new AbortController();
    const { signal } = lifetime;
    const inspector = document.getElementById("inspector");
    inspector?.classList.add("screen-expanded");
    closeButton.current?.focus();
    const stop = () => {
      lifetime.abort();
      close();
    };
    document.addEventListener(
      "keydown",
      (event) => {
        if (
          event.key === "Escape" &&
          !document.querySelector(
            ".state-modal:not(.hidden), .image-viewer:not(.hidden), dialog[open]",
          )
        )
          stop();
      },
      { signal },
    );
    document.addEventListener(
      "visibilitychange",
      () => {
        if (document.hidden) stop();
      },
      { signal },
    );
    window.addEventListener("pagehide", stop, { signal });
    window.AicoVideoPreview?.(signal);
    return () => {
      lifetime.abort();
      inspector?.classList.remove("screen-expanded");
    };
  }, [close]);
  return (
    <div className="device-live" id="videoPanel">
      <div className="device-toolbar">
        <span id="videoStatus" role="status">
          {window.AicoVideoPreview ? "Connecting…" : "Video unavailable"}
        </span>
        <button
          ref={closeButton}
          onClick={close}
          type="button"
          aria-label="Stop video and shrink screen"
          title="Stop and shrink (Esc)"
        >
          <svg
            width="18"
            height="18"
            viewBox="0 0 24 24"
            fill="none"
            stroke="currentColor"
            strokeWidth="2"
            aria-hidden="true"
          >
            <path d="M3 9h6V3m12 6h-6V3M3 15h6v6m12-6h-6v6" />
          </svg>
        </button>
      </div>
      <div className="device-stage">
        <div className="device-surface">
          <video
            id="videoCanvas"
            aria-label="Live device screen"
            tabIndex={0}
            title="Click to type on the device; Escape releases control"
            autoPlay
            muted
            playsInline
            disablePictureInPicture
          />
          <div id="videoPinchOverlay" hidden aria-hidden="true">
            <span id="videoPinchFirst" />
            <span id="videoPinchSecond" />
            <span id="videoPinchCenter" />
          </div>
        </div>
        <span id="videoViewOnly" role="status" hidden>
          Agent in control · View only
        </span>
      </div>
      <input type="checkbox" hidden defaultChecked id="videoControlEnabled" />
      <div id="videoNavigation" hidden>
        <button type="button" id="videoBack" disabled>
          Back
        </button>
        <button type="button" id="videoHome" disabled>
          Home
        </button>
        <button type="button" id="videoAppSwitch" disabled>
          App switcher
        </button>
      </div>
      <div id="videoControlStatus" role="status" />
      <span id="videoStats" hidden />
    </div>
  );
}

export function DevicePanel() {
  const { status, statusStale, statusLoading } = useAtomValue(deviceAtom);
  const [expanded, setExpanded] = useState(false);
  const stopPreview = useCallback(() => setExpanded(false), []);
  const play = useRef<HTMLButtonElement>(null);
  const restoreFocus = useRef(false);
  useLayoutEffect(() => {
    if (!expanded && restoreFocus.current)
      play.current?.focus({ preventScroll: true });
    restoreFocus.current = expanded;
  }, [expanded]);
  const environment = status?.environment || {};
  const connected = status?.connected;
  return (
    <section
      className="inspector-section device-card"
      aria-label="Connected device"
    >
      <figure className="device-screen" id="deviceScreen">
        {expanded ? (
          <LiveScreen close={stopPreview} />
        ) : (
          <>
            <button
              ref={play}
              className="device-play"
              type="button"
              aria-label="Play and control device"
              title="Play and control device"
              onClick={() => setExpanded(true)}
            >
              <svg
                width="44"
                height="44"
                viewBox="0 0 44 44"
                aria-hidden="true"
              >
                <circle
                  cx="22"
                  cy="22"
                  r="21"
                  fill="currentColor"
                  fillOpacity=".14"
                  stroke="currentColor"
                  strokeOpacity=".4"
                />
                <path
                  fill="currentColor"
                  d="M18 13.5a1 1 0 0 0-1 1v15a1 1 0 0 0 1.5.87l13-7.5a1 1 0 0 0 0-1.74l-13-7.5z"
                />
              </svg>
            </button>
            <figcaption className="device-overlay">
              <div className="device-info">
                <h2 className="device-name" id="deviceName">
                  {connected && status ? deviceName(status) : ""}
                </h2>
                <div className="device-subtitle" id="deviceSubtitle">
                  {statusLoading && !status ? (
                    <Loading label="Loading device status" variant="line" />
                  ) : statusStale ? (
                    "Connection status unavailable"
                  ) : connected ? (
                    `Connected · ${[environment.system_name || status.platform, environment.system_version].filter(Boolean).join(" ") || "phone"}`
                  ) : (
                    ""
                  )}
                </div>
                <dl className="device-facts" id="deviceFacts">
                  {connected &&
                    status &&
                    deviceFacts(status).map(([label, value]) => (
                      <div className="device-fact" key={label}>
                        <dt>{label}</dt>
                        <dd>{value}</dd>
                      </div>
                    ))}
                </dl>
              </div>
            </figcaption>
          </>
        )}
      </figure>
    </section>
  );
}
