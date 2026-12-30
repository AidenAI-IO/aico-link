import { useEffect, useState } from "react";
import { readJSON, startPolling } from "../api/polling";
import type { ScreenshotResult } from "./coordinates";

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
) {
  const [phone, setPhone] = useState<Bluetooth>();
  const [approved, setApproved] = useState("");
  const ready = active && portrait && !!source;
  useEffect(() => {
    const clear = () => {
      setPhone(undefined);
      setApproved("");
    };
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
  }, [ready, source]);
  const peer =
    ready && approved === phone?.trusted_device_address ? approved : "";
  const label = !active
    ? "Waiting for phone screen"
    : !portrait
      ? "Rotate to portrait to control"
      : phone
        ? "Enable control · " +
          (phone.trusted_device_name || phone.trusted_device_address)
        : "Waiting for Bluetooth HID";
  return {
    peer,
    toggle: (
      <label className="debug-check">
        <input
          type="checkbox"
          checked={!!peer}
          disabled={!ready || !phone}
          onChange={(e) =>
            setApproved(
              e.currentTarget.checked
                ? phone?.trusted_device_address || ""
                : "",
            )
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
