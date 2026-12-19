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
export interface DeviceState {
  statusLoading: boolean;
  status: DeviceStatus | null;
  statusStale: boolean;
}
export const deviceAtom = atom<DeviceState>({
  statusLoading: true,
  status: null,
  statusStale: false,
});

deviceAtom.onMount = (set) => {
  let statusFailures = 0;
  const stopStatus = startPolling({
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
      }));
    },
    failed: () => {
      statusFailures++;
      set((current) => ({
        ...current,
        statusLoading: false,
        status: statusFailures < 3 ? current.status : null,
        statusStale: true,
      }));
    },
  });
  return () => {
    stopStatus();
    set({
      status: null,
      statusStale: false,
      statusLoading: true,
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
