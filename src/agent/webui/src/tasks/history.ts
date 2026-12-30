import { atom } from "jotai/vanilla";
import { pagedAtom } from "../api/paged";
import { requestJSON } from "../api/client";
import type { Task, TaskStep } from "./model";

export interface HistoryTask extends Task {
  can_resume?: boolean;
  duration_ms?: number;
  execution_ms?: number;
  tokens?: {
    input: number;
    cached_input: number;
    output: number;
    total: number;
  };
  cost?: { usd: number; source?: string; partial?: boolean };
  pricing?: string[];
  providers?: string[];
  models?: string[];
  omitted?: number;
  steps?: (TaskStep & { tool?: string })[];
}
export const historyOpenAtom = atom(false);
export const historyAtom = pagedAtom<HistoryTask>(async (cursor, signal) => {
  const page = await requestJSON<{
    tasks?: HistoryTask[];
    next_cursor?: string;
  }>(
    `/api/agent-tasks/history${cursor ? `?before=${encodeURIComponent(cursor)}` : ""}`,
    { signal },
  );
  return { items: page.tasks || [], cursor: page.next_cursor || "" };
});
export function duration(ms?: number) {
  if (typeof ms !== "number" || !Number.isFinite(ms) || ms < 0) return "—";
  if (ms > 0 && ms < 1000) return "<1s";
  const seconds = Math.floor(ms / 1000);
  const hours = Math.floor(seconds / 3600);
  const minutes = Math.floor((seconds % 3600) / 60);
  return [
    hours ? `${hours}h` : "",
    minutes ? `${minutes}m` : "",
    `${seconds % 60}s`,
  ]
    .filter(Boolean)
    .join(" ");
}
export function historyDate(value?: string) {
  const date = new Date(value || "");
  if (Number.isNaN(date.getTime()) || date.getFullYear() < 1970) return "—";
  const time = date.toLocaleTimeString([], {
    hour: "2-digit",
    minute: "2-digit",
  });
  return date.toDateString() === new Date().toDateString()
    ? time
    : `${date.toLocaleDateString([], { month: "short", day: "numeric" })} · ${time}`;
}
export function tokens(value?: number) {
  return Number.isFinite(value) ? value!.toLocaleString() : "—";
}
export function cacheRate(input?: number, cached?: number) {
  return Number.isFinite(input) && input! > 0 && Number.isFinite(cached)
    ? (cached! / input!).toLocaleString(undefined, {
        style: "percent",
        maximumFractionDigits: 2,
      })
    : "—";
}
export function cost(value?: HistoryTask["cost"]) {
  return value && Number.isFinite(value.usd)
    ? `${value.usd > 0 && value.usd < 0.00001 ? "<$0.00001" : `$${value.usd.toFixed(5)}`}${value.partial ? "+" : ""}`
    : "—";
}

export function historyTimeline(data: HistoryTask) {
  return {
    omitted: data.omitted,
    steps: (data.steps || []).map((step) => ({
      kind: step.kind || "tool",
      title: step.kind === "progress" ? "Progress" : step.tool,
      at: step.at,
      status: step.status,
      detail: step.detail,
    })),
  };
}
