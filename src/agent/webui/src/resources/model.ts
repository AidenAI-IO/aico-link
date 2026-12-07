export interface Usage {
  used_bytes: number;
  total_bytes: number;
}

export interface WiFiInterface {
  name: string;
  index: number;
  ips: string[];
  rx_bytes: number;
  tx_bytes: number;
}

export interface ResourceSnapshot {
  sampled_at_ms?: number;
  boot_id?: string;
  wifi?: WiFiInterface[];
  battery?: { percent?: number; millivolts?: number } | null;
  cpu?: { total: number; idle: number } | null;
  npu_percent?: number | null;
  memory?: Usage | null;
  cma?: Usage | null;
  disks?: { path: string; usage?: Usage | null }[];
}

export interface ResourceState {
  current: ResourceSnapshot;
  previous: ResourceSnapshot | null;
  status: "loading" | "live" | "offline";
}

export function finite(value: unknown): value is number {
  return typeof value === "number" && Number.isFinite(value);
}

export function bytes(value: unknown): string {
  if (!finite(value) || value < 0) return "Unavailable";
  const units = ["B", "KiB", "MiB", "GiB", "TiB"];
  let unit = 0;
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024;
    unit++;
  }
  return `${value.toFixed(unit === 0 ? 0 : 1)} ${units[unit]}`;
}

export function validPercent(value: unknown): value is number {
  return finite(value) && value >= 0 && value <= 100;
}

export function percent(value: unknown): string {
  return validPercent(value) ? `${Math.round(value)}%` : "Unavailable";
}

export function usagePercent(usage?: Usage | null): number | null {
  if (
    !usage ||
    !finite(usage.used_bytes) ||
    !finite(usage.total_bytes) ||
    usage.total_bytes <= 0 ||
    usage.used_bytes < 0 ||
    usage.used_bytes > usage.total_bytes
  )
    return null;
  return (100 * usage.used_bytes) / usage.total_bytes;
}

export function usageText(usage?: Usage | null): string {
  const value = usagePercent(usage);
  return value === null || !usage
    ? "Unavailable"
    : `${bytes(usage.used_bytes)} / ${bytes(usage.total_bytes)} (${percent(value)})`;
}

export function previousSample(state: ResourceState): ResourceSnapshot | null {
  const { current, previous } = state;
  return previous &&
    current.boot_id === previous.boot_id &&
    finite(current.sampled_at_ms) &&
    finite(previous.sampled_at_ms) &&
    current.sampled_at_ms > previous.sampled_at_ms
    ? previous
    : null;
}

export function cpuPercent(
  current: ResourceSnapshot,
  previous: ResourceSnapshot | null,
): number | null {
  if (!current.cpu || !previous?.cpu) return null;
  const total = current.cpu.total - previous.cpu.total;
  const idle = current.cpu.idle - previous.cpu.idle;
  return total > 0 && idle >= 0 && idle <= total
    ? (100 * (total - idle)) / total
    : null;
}

export function networkRate(
  current: WiFiInterface,
  previous: ResourceSnapshot | null,
  seconds: number,
  direction: "rx_bytes" | "tx_bytes",
): string {
  if (!finite(current[direction])) return "Unavailable";
  const before = previous?.wifi?.find(
    (item) => item.name === current.name && item.index === current.index,
  );
  const old = before?.[direction];
  if (!finite(old) || seconds <= 0 || current[direction] < old)
    return "Sampling…";
  return `${bytes((current[direction] - old) / seconds)}/s`;
}
