import { atom } from "jotai/vanilla";
import { readJSON, startPolling } from "../api/polling";

export interface DeviceStatus {
  connected?: boolean;
  device_type?: string;
  platform?: string;
  app_state?: string;
  pointer_mode?: string;
  environment?: {
    device_name?: string;
    brand?: string;
    manufacturer?: string;
    model?: string;
    system_name?: string;
    system_version?: string;
    battery?: { level?: number; charging?: boolean };
  };
}
interface DeviceFrame {
  blob: Blob;
  stale: boolean;
  receivedAt: string;
}
export interface DeviceState {
  statusLoading: boolean;
  frameLoading: boolean;
  status: DeviceStatus | null;
  statusStale: boolean;
  frame: DeviceFrame | null;
}
export const deviceAtom = atom<DeviceState>({
  statusLoading: true,
  frameLoading: true,
  status: null,
  statusStale: false,
  frame: null,
});
export const deviceExpandedAtom = atom(false);

deviceAtom.onMount = (set) => {
  let statusFailures = 0;
  let frameFailures = 0;
  const stopStatus = startPolling({
    pending: () => set((current) => ({ ...current, statusLoading: true })),
    interval: 5000,
    read: (signal) =>
      readJSON<DeviceStatus>("/api/phone-bridge/status", signal),
    sample: (status) => {
      statusFailures = 0;
      set((current) => ({
        ...current,
        statusLoading: false,
        status,
        statusStale: false,
        frame: status.connected === false ? null : current.frame,
      }));
    },
    failed: () => {
      statusFailures++;
      set((current) => ({
        ...current,
        statusLoading: false,
        status: statusFailures < 3 ? current.status : null,
        statusStale: true,
        frame: statusFailures < 3 ? current.frame : null,
      }));
    },
  });
  const stopFrame = startPolling({
    pending: () => set((current) => ({ ...current, frameLoading: true })),
    interval: 5000,
    async read(signal) {
      const response = await readJSON<{
        data?: { image?: string; meta?: { stale?: boolean } };
      }>("/api/providers/screenshot", signal, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ format: "jpeg", quality: 55, crop_black: true }),
      });
      if (!response.data?.image) throw new Error("No frame");
      const bytes = Uint8Array.from(atob(response.data.image), (character) =>
        character.charCodeAt(0),
      );
      return {
        blob: new Blob([bytes], { type: "image/jpeg" }),
        stale: Boolean(response.data.meta?.stale),
        receivedAt: new Date().toISOString(),
      };
    },
    sample: (frame) => {
      frameFailures = 0;
      set((current) => ({
        ...current,
        frameLoading: false,
        // A concurrent screen response must not revive a disconnected preview.
        frame:
          current.status?.connected === false ||
          (current.statusStale && !current.status)
            ? null
            : frame,
      }));
    },
    failed: () => {
      frameFailures++;
      set((current) => ({
        ...current,
        frameLoading: false,
        frame:
          frameFailures < 3 && current.frame
            ? { ...current.frame, stale: true }
            : null,
      }));
    },
  });
  return () => {
    stopStatus();
    stopFrame();
    set({
      status: null,
      statusStale: false,
      frame: null,
      statusLoading: true,
      frameLoading: true,
    });
  };
};

export function deviceName(status: DeviceStatus) {
  const environment = status.environment || {};
  return (
    environment.device_name ||
    [environment.brand || environment.manufacturer, environment.model]
      .filter(Boolean)
      .join(" ") ||
    (status.device_type ? `${status.device_type} device` : "Phone")
  );
}

export function deviceFacts(status: DeviceStatus): [string, string][] {
  const battery = status.environment?.battery;
  return [
    [
      "Battery",
      typeof battery?.level === "number" && Number.isFinite(battery.level)
        ? `${Math.round(battery.level <= 1 ? battery.level * 100 : battery.level)}%${battery.charging ? " · charging" : ""}`
        : "",
    ],
    ["App", status.app_state || ""],
    ["Control", status.pointer_mode || ""],
  ].filter((row): row is [string, string] => Boolean(row[1]));
}
