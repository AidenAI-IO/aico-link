import { useEffect, useState, useRef } from "react";
import { readJSON, startPolling } from "../api/polling";
import type { ScreenshotResult } from "./coordinates";

const alertURL = "/api/debug/coordinate/ios-alert";
type Snapshot = {
  peer: string;
  present: boolean;
  alert_id?: string;
  text?: string;
  buttons?: string[];
};

type Bluetooth = {
  hid_ready?: boolean;
  connected_device_address?: string;
  trusted_device_address?: string;
  trusted_device_name?: string;
};

export function useIOSControl(
  active: boolean,
  source: string | undefined,
  portrait: boolean,
  monitor = active,
) {
  const wda = document.body.dataset.wda === "true";
  const [snapshot, setSnapshot] = useState<Snapshot>();
  const [sending, setSending] = useState(false);
  const [error, setError] = useState("");
  const pending = useRef(false);
  const [phone, setPhone] = useState<Bluetooth>();
  const [approved, setApproved] = useState("");
  const ready = active && portrait && !!source;
  useEffect(() => {
    const clear = () => {
      setPhone(undefined);
      setApproved("");
    };
    if (wda) {
      setSnapshot(undefined);
      if (!monitor || sending) {
        clear();
        return;
      }
      const reset = () => {
        clear();
        setSnapshot(undefined);
      };
      return startPolling({
        interval: 2000,
        timeout: 30000,
        read: (signal) => readJSON<Snapshot>(alertURL, signal),
        sample: (data) => {
          setSnapshot(data);
          setApproved((prev) => (prev === data.peer ? prev : ""));
        },
        reset,
        failed: reset,
      });
    }
    clear();
    if (!ready) {
      return;
    }
    return startPolling({
      interval: 2000,
      read: (signal) =>
        readJSON<{ bluetooth: Bluetooth }>("/api/bluetooth/status", signal),
      sample: ({ bluetooth: b }) => {
        if (
          !b.hid_ready ||
          !b.trusted_device_address ||
          b.connected_device_address !== b.trusted_device_address
        ) {
          clear();
          return;
        }
        setPhone(b);
        setApproved((prev) => (prev === b.trusted_device_address ? prev : ""));
      },
      reset: clear,
      failed: clear,
    });
  }, [ready, source, wda, monitor, sending]);
  useEffect(() => {
    setApproved("");
  }, [source, ready]);
  async function choose(button: string) {
    if (pending.current || !snapshot?.alert_id || snapshot.peer !== approved)
      return;
    pending.current = true;
    setSending(true);
    setError("");
    try {
      const result = await readJSON<{ ok: boolean }>(
        alertURL,
        AbortSignal.timeout(32000),
        {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({
            peer: approved,
            alert_id: snapshot.alert_id,
            button,
          }),
        },
      );
      if (!result.ok) throw new Error();
    } catch {
      setError("Selection unverified. Check the iPhone before retrying.");
    } finally {
      setSending(false);
      pending.current = false;
    }
  }
  const current = wda ? snapshot?.peer : phone?.trusted_device_address;
  const enabled = wda ? monitor && !!snapshot && !sending : ready && !!phone;
  const checked = enabled && !!approved && approved === current;
  const peer = ready && checked && !snapshot?.present ? approved : "";
  const label = wda
    ? sending
      ? "Checking selection…"
      : !snapshot
        ? "Waiting for WDA · unlock iPhone"
        : "Enable control · WDA"
    : !active
      ? "Waiting for phone screen"
      : !portrait
        ? "Rotate to portrait to control"
        : phone
          ? "Enable control · " +
            (phone.trusted_device_name || phone.trusted_device_address)
          : "Waiting for Bluetooth HID";
  return {
    peer,
    wda,
    alert:
      wda && monitor && (snapshot?.present || sending || error) ? (
        <section
          className="wda-alert debug-card"
          aria-label="iOS alert"
          key={snapshot?.alert_id}
        >
          <h2>iOS alert</h2>
          {error && (
            <p role="alert">
              {error}{" "}
              <button className="debug-button" onClick={() => setError("")}>
                Close
              </button>
            </p>
          )}
          {sending ? (
            <p role="status">Checking selection…</p>
          ) : (
            snapshot?.present && (
              <>
                <p dir="auto">{snapshot.text}</p>
                {Array.from(new Set(snapshot.buttons)).map((button) => {
                  const ambiguous =
                    snapshot.buttons?.filter((b) => b === button).length !== 1;
                  return (
                    <button
                      className="debug-button"
                      key={button}
                      disabled={!checked || ambiguous}
                      title={
                        ambiguous
                          ? "Multiple matching buttons. Use the phone."
                          : undefined
                      }
                      onClick={() => void choose(button)}
                    >
                      {button}
                    </button>
                  );
                })}
                {!checked && (
                  <small>
                    Enable control to select a button, or use the iPhone.
                  </small>
                )}
              </>
            )
          )}
        </section>
      ) : null,
    toggle: (
      <label className="debug-check">
        <input
          type="checkbox"
          checked={checked}
          disabled={!enabled}
          onChange={(e) =>
            setApproved(e.currentTarget.checked ? current || "" : "")
          }
        />
        <span title={label}>{label}</span>
      </label>
    ),
  };
}

export async function sendIOSControl(signal: AbortSignal, body: object) {
  const response = await fetch("/api/debug/coordinate/ios-control", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
    signal,
  });
  return (await response.json()) as {
    ok: boolean;
    error?: string;
    screenshot?: ScreenshotResult;
  };
}
