import { atom, type SetStateAction } from "jotai/vanilla";
import { atomFamily } from "jotai/utils";
import { readJSON, startPolling } from "../api/polling";

export interface Service {
  unit: string;
  label?: string;
  active_state?: string;
  sub_state?: string;
  result?: string;
  n_restarts?: number;
  main_pid?: number;
  severity?: string;
  load_error?: string;
  proc?: { pid?: number; cpu_total?: number; mem_rss_bytes?: number };
}
export interface ServicesSnapshot {
  sampled_at_ms?: number;
  services?: Service[];
}
export interface Incident {
  unit: string;
  ts?: string;
  severity?: string;
  result?: string;
  active_state?: string;
  sub_state?: string;
  exec_main_status?: string | number;
  exec_main_code?: string;
  board?: {
    loadavg?: number[];
    cpu_percent?: number;
    mem_available_kb?: number;
    mem_total_kb?: number;
  };
}
export const coreServicesExpandedAtom = atom(false);
export const coreIncidentsExpandedAtom = atom(false);
export const selectedIncidentAtom = atom("");
interface ServicesState {
  loading: boolean;
  current: ServicesSnapshot;
  previous: ServicesSnapshot | null;
  sampledAt: number | null;
  error: boolean;
}
export const servicesSnapshotAtom = atom<ServicesState>({
  loading: true,
  current: {},
  previous: null,
  sampledAt: null,
  error: false,
});
export const servicesAtom = atom(
  (get) => get(servicesSnapshotAtom),
  (_get, set, value: SetStateAction<ServicesState>) =>
    set(servicesSnapshotAtom, value),
);
export const incidentsAtom = atom<{
  events: Incident[];
  error: boolean;
  loading: boolean;
}>({
  loading: true,
  events: [],
  error: false,
});

servicesAtom.onMount = (set) => {
  const reset = () =>
    set((state) => ({
      ...state,
      current: { ...state.current, sampled_at_ms: undefined },
      previous: null,
    }));
  reset();
  const stop = startPolling({
    pending: () => set((state) => ({ ...state, loading: true, error: false })),
    interval: 5000,
    read: (signal) =>
      readJSON<ServicesSnapshot>("/api/diagnostics/services", signal),
    sample: (value) =>
      set((state) => ({
        loading: false,
        current: {
          sampled_at_ms: value?.sampled_at_ms,
          services: Array.isArray(value?.services)
            ? value.services.filter(
                (service) => service && typeof service.unit === "string",
              )
            : [],
        },
        previous: state.error ? null : state.current,
        sampledAt:
          typeof value?.sampled_at_ms === "number" &&
          Number.isFinite(value.sampled_at_ms)
            ? value.sampled_at_ms
            : Date.now(),
        error: false,
      })),
    failed: () =>
      set({
        current: {},
        previous: null,
        sampledAt: null,
        error: true,
        loading: false,
      }),
    reset,
  });
  return () => {
    stop();
    reset();
  };
};
incidentsAtom.onMount = (set) =>
  startPolling({
    pending: () => set((state) => ({ ...state, loading: true, error: false })),
    interval: 5000,
    read: (signal) =>
      readJSON<{ events?: Incident[] }>(
        "/api/diagnostics/incidents?limit=20",
        signal,
      ),
    sample: (value) =>
      set({
        loading: false,
        events: Array.isArray(value?.events)
          ? value.events.filter(realIncident)
          : [],
        error: false,
      }),
    failed: () => set({ events: [], error: true, loading: false }),
  });

export interface UnitLog {
  status: "loading" | "ready" | "error";
  text: string;
}
// Unit-scoped atoms share requests between subscribers. Reopening a log reads
// its latest tail again: the Agent overwrites that file per unit, not incident.
export const unitLogAtom = atomFamily((unit: string) => {
  const log = atom<UnitLog>({ status: "loading", text: "" });
  log.onMount = (set) => {
    const controller = new AbortController();
    let active = true;
    const timeout = setTimeout(() => controller.abort(), 4000);
    set({ status: "loading", text: "" });
    void readJSON<{ log?: string }>(
      "/api/diagnostics/incident-log?unit=" + encodeURIComponent(unit),
      controller.signal,
    )
      .then((value) => {
        if (active && !controller.signal.aborted)
          set({
            status: "ready",
            text:
              value.log?.trim() ||
              `No latest unit log captured for ${serviceLabel(unit)}.`,
          });
      })
      .catch(() => {
        if (active)
          set({
            status: "error",
            text: `Failed to load latest unit log for ${serviceLabel(unit)}.`,
          });
      })
      .finally(() => clearTimeout(timeout));
    return () => {
      active = false;
      clearTimeout(timeout);
      controller.abort();
    };
  };
  return log;
});
unitLogAtom.setShouldRemove((created) => Date.now() - created > 30 * 60 * 1000);

export function serviceBytes(value?: number) {
  if (typeof value !== "number" || !Number.isFinite(value) || value < 0)
    return "—";
  const units = ["B", "KiB", "MiB", "GiB"];
  let unit = 0;
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024;
    unit++;
  }
  return `${value.toFixed(unit === 0 ? 0 : 1)} ${units[unit]}`;
}
export function serviceCPU(
  service: Service,
  previous: Service | undefined,
  seconds: number,
) {
  const current = service.proc?.cpu_total;
  const before = previous?.proc?.cpu_total;
  if (
    typeof current !== "number" ||
    typeof before !== "number" ||
    !Number.isFinite(current) ||
    !Number.isFinite(before) ||
    seconds <= 0 ||
    current < before
  )
    return null;
  const pid = service.proc?.pid ?? service.main_pid;
  const oldPID = previous?.proc?.pid ?? previous?.main_pid;
  if (pid != null && oldPID != null && pid !== oldPID) return null;
  const percent = (current - before) / seconds; // Linux USER_HZ = 100.
  return Number.isFinite(percent) && percent >= 0
    ? Math.min(percent, 999)
    : null;
}
export function serviceSeverity(service: Service) {
  return service.load_error ? "unavailable" : service.severity || "ok";
}
export function severityLabel(severity?: string) {
  return (
    (
      {
        failed: "Failed",
        degraded: "Watch",
        unavailable: "Unavailable",
      } as Record<string, string>
    )[severity || ""] || "OK"
  );
}
export function serviceLabel(unit: string) {
  return (
    (
      {
        "aico-agent.service": "Agent",
        "aico-frame.service": "Frame",
        "aico-audio.service": "Audio",
        "aico-ble.service": "BLE",
        "aico-config-web.service": "Config Web",
        "aico-mcu-event.service": "MCU",
        "aico-wifi-proxy.service": "Wi-Fi Proxy",
        "aico-ttyd.service": "Terminal",
      } as Record<string, string>
    )[unit] || unit.replace(/\.service$/, "").replace(/^aico-/, "")
  );
}
export function incidentKey(event: Incident) {
  return `${event.unit}|${event.ts || ""}`;
}
export function realIncident(
  event: Incident | null | undefined,
): event is Incident {
  return (
    Boolean(event && typeof event.unit === "string") &&
    (event?.severity === "failed" || event?.severity === "degraded") &&
    !(event?.result === "success" && event?.active_state === "active")
  );
}
export function incidentReason(event: Incident) {
  return event.result && event.result !== "success"
    ? event.result
    : event.active_state && event.active_state !== "active"
      ? event.active_state
      : severityLabel(event.severity);
}
export function incidentTime(value?: string) {
  if (!value) return "";
  const date = new Date(value);
  return Number.isNaN(date.getTime())
    ? value
    : date.toISOString().slice(0, 19).replace("T", " ") + " UTC";
}
export function incidentExit(event: Incident) {
  const raw = event.exec_main_status;
  if (raw == null || raw === "") return "";
  if (typeof raw === "string" && /[A-Za-z_]/.test(raw))
    return raw.startsWith("SIG") ? raw : "SIG" + raw;
  const code = Number(raw);
  if (!Number.isFinite(code)) return "exit " + raw;
  if (
    event.result === "signal" ||
    event.exec_main_code === "killed" ||
    event.exec_main_code === "dumped"
  ) {
    const name = (
      { 1: "SIGHUP", 2: "SIGINT", 9: "SIGKILL", 15: "SIGTERM" } as Record<
        number,
        string
      >
    )[code];
    return name ? `${name} (${code})` : `signal ${code}`;
  }
  return `exit ${code}`;
}
export function incidentBoard(board: Incident["board"]) {
  if (!board) return "";
  const parts: string[] = [];
  if (Array.isArray(board.loadavg) && board.loadavg.length)
    parts.push(
      "load " +
        board.loadavg.map((value) => Number(value).toFixed(2)).join("/"),
    );
  if (Number.isFinite(board.cpu_percent))
    parts.push(`cpu ${Math.round(board.cpu_percent!)}%`);
  if (Number.isFinite(board.mem_available_kb) && Number(board.mem_total_kb) > 0)
    parts.push("mem free " + serviceBytes(board.mem_available_kb! * 1024));
  return parts.join(" · ");
}
