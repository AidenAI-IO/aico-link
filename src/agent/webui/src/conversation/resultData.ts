import type { SharedFile } from "../files/model";

// Payloads of `result` cards, and how their values read on screen. The App
// mirrors this file in src/utils/resultData.ts; keep the two in step.

export type Point = { label: string; value: number };
export type ListItem = { label: string; detail: string };
export type ResultImage = { file: SharedFile; source?: string };
export type ResultData =
  | { view: "file"; file: SharedFile }
  | { view: "images"; images: ResultImage[] }
  | { view: "line" | "bar"; points: Point[]; unit: string }
  | { view: "list"; items: ListItem[] };

const MAX_POINTS = 96;
const MAX_IMAGES = 9;

function validFile(file?: SharedFile): file is SharedFile {
  return Boolean(
    file &&
    typeof file.name === "string" &&
    typeof file.size === "number" &&
    typeof file.download_url === "string" &&
    file.download_url.startsWith("/share/"),
  );
}

/** The payload when it is complete and known, else null for the text fallback. */
export function parseResult(raw: unknown): ResultData | null {
  if (!raw || typeof raw !== "object") return null;
  const { view, file, images, points, unit, items } = raw as {
    view?: unknown;
    file?: SharedFile;
    images?: ResultImage[];
    points?: Point[];
    unit?: unknown;
    items?: ListItem[];
  };
  if (view === "file") return validFile(file) ? { view, file } : null;
  if (view === "images")
    return Array.isArray(images) &&
      images.length > 0 &&
      images.length <= MAX_IMAGES &&
      images.every(
        (image) =>
          validFile(image?.file) &&
          ["undefined", "string"].includes(typeof image.source),
      )
      ? { view, images }
      : null;
  if (view === "list")
    return Array.isArray(items) &&
      items.length > 0 &&
      items.every(
        (i) => typeof i?.label === "string" && typeof i.detail === "string",
      )
      ? { view, items }
      : null;
  if (view === "line" || view === "bar")
    return Array.isArray(points) &&
      points.length > 0 &&
      points.length <= MAX_POINTS &&
      points.every(
        (p) => typeof p?.label === "string" && Number.isFinite(p.value),
      ) &&
      typeof unit === "string"
      ? { view, points, unit }
      : null;
  return null;
}

const UNITS: Record<string, [string, string]> = {
  count: ["步", "steps"],
  bpm: ["次/分", "bpm"],
  kcal: ["千卡", "kcal"],
  m: ["米", "m"],
  km: ["公里", "km"],
  kg: ["公斤", "kg"],
};

/** A value split into numbers and units, so units can be set smaller. */
export function valueParts(value: number, unit: string, zh: boolean) {
  if (unit === "minutes") {
    const total = Math.round(value);
    const parts = [
      { number: String(Math.floor(total / 60)), unit: zh ? "小时" : "h" },
      { number: String(total % 60), unit: zh ? "分" : "m" },
    ];
    return total < 60 ? parts.slice(1) : parts;
  }
  if (unit === "m" && value >= 1000) {
    value /= 1000;
    unit = "km";
  }
  const number = (Math.round(value * 10) / 10).toLocaleString("en-US");
  return [{ number, unit: UNITS[unit]?.[zh ? 0 : 1] ?? unit }];
}
export function valueText(value: number, unit: string, zh: boolean) {
  const space = unit === "minutes" ? "" : " ";
  return valueParts(value, unit, zh)
    .map((part) => part.number + space + part.unit)
    .join(" ");
}

/** Shorter text for a value tick: the headline already names most units. */
export function tickText(value: number, unit: string, zh: boolean) {
  if (!value) return "0";
  const parts = valueParts(value, unit, zh);
  if (unit === "minutes")
    return parts
      .filter((part) => part.number !== "0")
      .map((part) => part.number + part.unit)
      .join(" ");
  return unit === "m" ? valueText(value, unit, zh) : parts[0].number;
}

const MONTHS = "Jan Feb Mar Apr May Jun Jul Aug Sep Oct Nov Dec".split(" ");
const DAYS = "Sun Mon Tue Wed Thu Fri Sat".split(" ");

// Read the digits as written: the phone and the board already used the user's
// time zone.
function dateParts(label: string) {
  const match = /^(\d{4})-(\d\d)-(\d\d)(?:T(\d\d:\d\d))?/.exec(label);
  if (!match || !MONTHS[Number(match[2]) - 1]) return null;
  const [, year, month, day, time] = match;
  return {
    key: `${year}-${month}-${day}`,
    month: Number(month),
    day: Number(day),
    weekday: new Date(
      Date.UTC(Number(year), Number(month) - 1, Number(day)),
    ).getUTCDay(),
    time,
  };
}
function dayText({ month, day }: { month: number; day: number }, zh: boolean) {
  return zh ? `${month}月${day}日` : `${MONTHS[month - 1]} ${day}`;
}

/** Labels for the points; the time shows only when the series is sub-daily. */
export function pointStamps(points: Point[], zh: boolean) {
  const dates = points.map((p) => dateParts(p.label));
  const timed = dates.some((d) => d?.time && d.time !== "00:00");
  return dates.map((d, i) =>
    d
      ? dayText(d, zh) + (timed && d.time ? ` ${d.time}` : "")
      : points[i].label,
  );
}

/** Events under their day, in the order given. No time means all day. */
export function groupByDay(items: ListItem[], zh: boolean) {
  const groups: {
    day: string;
    rows: { label: string; time: string }[];
  }[] = [];
  for (const { label, detail } of items) {
    const date = dateParts(detail);
    const day = !date
      ? detail
      : zh
        ? `${dayText(date, zh)} 周${"日一二三四五六"[date.weekday]}`
        : `${DAYS[date.weekday]}, ${dayText(date, zh)}`;
    if (groups[groups.length - 1]?.day !== day) groups.push({ day, rows: [] });
    groups[groups.length - 1].rows.push({
      label,
      time: date ? (date.time ?? (zh ? "全天" : "All day")) : "",
    });
  }
  return groups;
}

/**
 * The websites pictures came from, each with its distinct pages. A page carries
 * the number of the first picture it belongs to.
 */
export function imageSources(images: ResultImage[]) {
  const sites = new Map<string, { url: string; picture: number }[]>();
  images.forEach(({ source: url }, index) => {
    const host = /^https?:\/\/(?:www\.)?([^/?#:@\s]+)/i.exec(url ?? "")?.[1];
    if (!url || !host) return;
    const pages = sites.get(host) ?? [];
    if (!pages.some((page) => page.url === url))
      pages.push({ url, picture: index + 1 });
    sites.set(host, pages);
  });
  return [...sites].map(([host, pages]) => ({ host, pages }));
}

export type Plot = { left: number; right: number; top: number; bottom: number };
export const PLOT = {
  width: 300,
  height: 96,
  left: 0,
  right: 300,
  top: 6,
  bottom: 90,
};

/** Room for value labels on the left and half a date label on the right. */
export function fullPlot(width: number, height: number): Plot {
  return { left: 64, right: width - 48, top: 12, bottom: height - 32 };
}

/** Round values that span the series: from zero for bars, near the low for lines. */
export function valueTicks(points: Point[], line: boolean, unit: string) {
  const values = points.map((p) => p.value);
  const max = Math.max(...values);
  const min = line ? Math.min(...values) : 0;
  const rough = (max - min || Math.abs(max) || 1) / 4;
  let step: number;
  if (unit === "minutes")
    step =
      [5, 15, 30, 60, 120, 240].find((s) => s >= rough) ??
      Math.ceil(rough / 240) * 240;
  else {
    const power = 10 ** Math.floor(Math.log10(rough));
    // Values read to one decimal, so finer ticks would repeat a label.
    step = Math.max(
      0.1,
      power * ([1, 2, 5].find((s) => s * power >= rough) ?? 10),
    );
  }
  const first = Math.floor(min / step + 1e-9);
  const last = Math.max(first + 1, Math.ceil(max / step - 1e-9));
  return Array.from(
    { length: last - first + 1 },
    (_, i) => Math.round((first + i) * step * 1e6) / 1e6,
  );
}

/** Date labels at least `gap` apart; whole days once the series spans several. */
export function timeTicks(
  points: Point[],
  coords: { x: number }[],
  gap: number,
  zh: boolean,
) {
  const dates = points.map((p) => dateParts(p.label));
  const stamps = pointStamps(points, zh);
  const starts = points
    .map((_, i) => i)
    .filter((i) => i === 0 || dates[i]?.key !== dates[i - 1]?.key);
  const daily = starts.length >= 3;
  const ticks: { x: number; label: string }[] = [];
  for (const i of daily ? starts : points.keys()) {
    const { x } = coords[i];
    if (ticks.length && x - ticks[ticks.length - 1].x < gap) continue;
    const date = dates[i];
    ticks.push({ x, label: daily && date ? dayText(date, zh) : stamps[i] });
  }
  return ticks;
}

/**
 * Plot coordinates. Points sit at their real time, because the phone leaves out
 * empty days and even spacing would hide them. `ticks` widens the value range.
 */
export function plotPoints(
  points: Point[],
  line: boolean,
  plot: Plot = PLOT,
  ticks: number[] = [],
) {
  const values = points.map((p) => p.value);
  const max = Math.max(...values, ...ticks);
  const min = line ? Math.min(...values, ...ticks) : 0;
  const times = points.map((p) => Date.parse(p.label));
  const gaps = times.slice(1).map((time, i) => time - times[i]);
  const timed = gaps.every((gap) => gap > 0);
  const interval = Math.min(...gaps);
  const at = points.map((_, i) =>
    timed ? (times[i] - times[0]) / interval : i,
  );
  const last = at[at.length - 1] || 1;
  const width = plot.right - plot.left;
  const height = plot.bottom - plot.top;
  const step = width / (last + 1);
  const inset = 6;
  const y = (value: number) =>
    max > min
      ? plot.bottom - (height * (value - min)) / (max - min)
      : line
        ? plot.top + height / 2
        : plot.bottom;
  return {
    min,
    max,
    y,
    barWidth: Math.max(1, Math.min(24, step * 0.7)),
    coords: values.map((value, i) => ({
      x:
        plot.left +
        (line
          ? inset + ((width - 2 * inset) * at[i]) / last
          : step * (at[i] + 0.5)),
      y: y(value),
    })),
  };
}

/** The point nearest a horizontal position in the plot. */
export function nearestPoint(coords: { x: number }[], x: number) {
  const distance = coords.map((c) => Math.abs(c.x - x));
  return distance.indexOf(Math.min(...distance));
}

/** A column with a rounded top and a square foot on the baseline. */
export function barPath(
  x: number,
  y: number,
  width: number,
  bottom = PLOT.bottom,
) {
  const r = Math.min(4, width / 2, bottom - y);
  const left = x - width / 2;
  const right = x + width / 2;
  return `M${left},${bottom}V${y + r}Q${left},${y} ${left + r},${y}H${right - r}Q${right},${y} ${right},${y + r}V${bottom}Z`;
}
