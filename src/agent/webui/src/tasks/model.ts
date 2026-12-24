import { atom } from "jotai/vanilla";
import { queryAtom } from "../api/query";
import { HTTPError, requestJSON } from "../api/client";
import { notifyAtom } from "../notifications";

export interface Task {
  id: string;
  prompt?: string;
  status: string;
  started_at?: string;
  result?: string;
  error?: string;
  progress?: string;
}
export interface TaskStep {
  id?: string;
  at?: string;
  kind?: string;
  title?: string;
  status?: string;
  detail?: string;
  is_error?: boolean;
}
export interface Timeline {
  steps?: TaskStep[];
  omitted?: number;
}
export interface TaskDetail {
  archived?: boolean;
  task: Task;
  timeline?: Timeline;
}
export interface TaskList {
  enabled?: boolean;
  tasks?: Task[];
  has_history?: boolean;
}
export const tasksAtom = queryAtom(
  (signal) => requestJSON<TaskList>("/api/agent-tasks", { signal }),
  2000,
);
export const selectedTaskAtom = atom("");
export const taskDragAtom = atom<{ id: string; tasks: Task[] } | null>(null);
export const taskOrderBusyAtom = atom(false);

export const reorderTasksAtom = atom(
  null,
  async (get, set, order: string[]) => {
    if (get(taskOrderBusyAtom)) return;
    set(taskOrderBusyAtom, true);
    try {
      const data = await requestJSON<TaskList>("/api/agent-tasks/order", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ task_ids: order }),
      });
      if (Array.isArray(data.tasks))
        set(tasksAtom, (state) => ({
          ...state,
          data: { ...state.data, tasks: data.tasks },
        }));
    } catch (error) {
      set(
        notifyAtom,
        error instanceof HTTPError && error.status === 409
          ? "The queue changed before your reorder was saved."
          : `Reorder failed: ${error instanceof Error ? error.message : error}`,
        error instanceof HTTPError && error.status === 409 ? "info" : "error",
      );
    } finally {
      get(tasksAtom).refresh();
      set(taskOrderBusyAtom, false);
      set(taskDragAtom, null);
    }
  },
);
export const cancelTaskAtom = atom(null, async (get, set, task: Task) => {
  if (
    task.status === "running" &&
    !window.confirm(
      `Stop "${taskTitle(task)}"? Steps it already completed are not undone.`,
    )
  )
    return;
  try {
    await requestJSON(`/api/agent-tasks/${encodeURIComponent(task.id)}`, {
      method: "DELETE",
    });
  } catch (error) {
    set(
      notifyAtom,
      `Cancel task failed: ${error instanceof Error ? error.message : error}`,
    );
  }
  get(tasksAtom).refresh();
});
export function answerTakeover(taskID: string, optionID: string) {
  return requestJSON<{ task?: Task }>(
    `/api/agent-tasks/${encodeURIComponent(taskID)}/takeover`,
    {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ option_id: optionID }),
    },
  );
}
export function taskTitle(task: Pick<Task, "prompt" | "id">) {
  const first = String(task.prompt || "")
    .trim()
    .split("\n")[0];
  return first.length > 80 ? first.slice(0, 79) + "…" : first || task.id;
}
export function taskStatus(task: Pick<Task, "status">) {
  return (
    (
      {
        created: "Queued",
        queued: "Queued",
        running: "Working",
        cancelling: "Cancelling",
        completed: "Done",
        failed: "Failed",
        cancelled: "Cancelled",
        tool_error: "Tool error",
        interrupted: "Interrupted",
      } as Record<string, string>
    )[task.status] || task.status
  );
}
export function taskTime(value?: string) {
  const date = new Date(value || "");
  return Number.isNaN(date.getTime())
    ? ""
    : date.toLocaleTimeString([], {
        hour: "2-digit",
        minute: "2-digit",
        second: "2-digit",
      });
}
