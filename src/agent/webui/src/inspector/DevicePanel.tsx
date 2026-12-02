import { useAtom, useAtomValue } from "jotai";
import { useEffect, useLayoutEffect, useState } from "react";
import {
  deviceAtom,
  deviceExpandedAtom,
  deviceFacts,
  deviceName,
} from "./device";
import { timeLabel } from "../conversation/presentation";

export function DevicePanel() {
  const { status, statusStale, frame } = useAtomValue(deviceAtom);
  const [expanded, setExpanded] = useAtom(deviceExpandedAtom);
  const [source, setSource] = useState("");
  const blob = frame?.blob;
  useLayoutEffect(() => {
    if (!blob) {
      setSource("");
      return;
    }
    const url = URL.createObjectURL(blob);
    setSource(url);
    return () => URL.revokeObjectURL(url);
  }, [blob]);
  useLayoutEffect(() => {
    const inspector = document.getElementById("inspector");
    inspector?.classList.toggle("screen-expanded", expanded);
    return () => inspector?.classList.remove("screen-expanded");
  }, [expanded]);
  useEffect(() => {
    const escape = (event: KeyboardEvent) => {
      if (
        event.key === "Escape" &&
        !document.querySelector(
          ".state-modal:not(.hidden), .image-viewer:not(.hidden), dialog[open]",
        )
      )
        setExpanded(false);
    };
    document.addEventListener("keydown", escape);
    return () => document.removeEventListener("keydown", escape);
  }, [setExpanded]);
  const environment = status?.environment || {};
  const connected = status?.connected;
  return (
    <section
      className="inspector-section device-card"
      aria-label="Connected device"
    >
      <figure
        className="device-screen"
        id="deviceScreen"
        data-state={source ? "live" : "empty"}
        role="button"
        tabIndex={0}
        aria-pressed={expanded}
        title={expanded ? "Shrink screen" : "Enlarge screen"}
        onClick={() => setExpanded((value) => !value)}
        onKeyDown={(event) => {
          if (event.key === "Enter" || event.key === " ") {
            event.preventDefault();
            setExpanded((value) => !value);
          }
        }}
      >
        <img
          id="deviceScreenImage"
          src={source || undefined}
          alt="Latest screen of the connected device"
          hidden={!source}
        />
        <figcaption className="device-overlay">
          <div className="device-info">
            <h2 className="device-name" id="deviceName">
              {connected && status ? deviceName(status) : ""}
            </h2>
            <div className="device-subtitle" id="deviceSubtitle">
              {statusStale
                ? "Connection status unavailable"
                : connected
                  ? `Connected · ${[environment.system_name || status.platform, environment.system_version].filter(Boolean).join(" ") || "phone"}`
                  : ""}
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
          <span className="device-screen-caption" id="deviceScreenCaption">
            {source && frame
              ? frame.stale
                ? "Stale frame"
                : `Updated ${timeLabel(frame.receivedAt)}`
              : "No screen"}
          </span>
        </figcaption>
      </figure>
    </section>
  );
}
