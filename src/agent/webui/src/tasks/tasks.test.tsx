import { Provider, createStore } from "jotai";
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
} from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { TasksPanel, TaskModal } from "./TasksPanel";
import { TaskHistoryPanel } from "./TaskHistory";
import { Notifications } from "../notifications";
import { selectedTaskAtom, tasksAtom, type Task } from "./model";

const json = (value: unknown) =>
  ({ ok: true, json: async () => value }) as Response;
const flush = () => act(() => vi.advanceTimersByTimeAsync(0));
beforeEach(() => {
  vi.useFakeTimers();
  vi.spyOn(document, "hidden", "get").mockReturnValue(false);
  Object.defineProperty(HTMLDialogElement.prototype, "showModal", {
    configurable: true,
    value: function (this: HTMLDialogElement) {
      this.open = true;
    },
  });
  Object.defineProperty(HTMLDialogElement.prototype, "close", {
    configurable: true,
    value: function (this: HTMLDialogElement) {
      this.open = false;
    },
  });
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("tasks and history", () => {
  it("keeps focused rows and expanded timeline steps on refresh, refreshes after reorder, and restores the opener", async () => {
    let tasks: Task[] = [
      { id: "a", status: "queued", prompt: "First task" },
      { id: "b", status: "queued", prompt: "Second task" },
    ];
    let detail = "tool output ".repeat(30);
    const fetch = vi.fn(async (url: string, options?: RequestInit) => {
      if (options?.method === "PUT") {
        const order = JSON.parse(String(options.body)).task_ids as string[];
        tasks = order.map((id) => tasks.find((task) => task.id === id)!);
        return json({ tasks });
      }
      return json(
        url === "/api/agent-tasks"
          ? { enabled: true, tasks }
          : {
              task: tasks[0],
              timeline: {
                steps: [
                  {
                    id: "step",
                    kind: "tool",
                    title: "read_file",
                    status: "done",
                    detail,
                  },
                ],
              },
            },
      );
    });
    vi.stubGlobal("fetch", fetch);
    const store = createStore();
    render(
      <Provider store={store}>
        <div className="app-shell">
          <TasksPanel />
        </div>
        <TaskModal />
        <Notifications />
      </Provider>,
    );
    await flush();
    const first = screen.getByRole("button", { name: /First task Queued/ });
    first.focus();
    act(() => store.get(tasksAtom).refresh());
    await flush();
    expect(document.activeElement).toBe(first);
    fireEvent.keyDown(first, { altKey: true, key: "ArrowDown" });
    await flush();
    expect(
      fetch.mock.calls.find(([, options]) => options?.method === "PUT")?.[1]
        ?.body,
    ).toBe('{"task_ids":["b","a"]}');
    expect(screen.getAllByTitle("Show task details")[1]).toBe(first);
    const target = screen
      .getByRole("button", { name: /Second task Queued/ })
      .closest("li")!;
    const source = first.closest("li")!;
    const dataTransfer = { effectAllowed: "", setData: vi.fn() };
    for (const drop of [false, true]) {
      fireEvent.dragStart(source, { dataTransfer });
      fireEvent.dragOver(target, { clientY: -1 });
      if (drop) fireEvent.drop(target);
      fireEvent.dragEnd(source);
      await flush();
      expect(
        fetch.mock.calls.filter(([, options]) => options?.method === "PUT"),
      ).toHaveLength(drop ? 2 : 1);
    }
    fireEvent.click(first);
    await flush();
    const disclosure = screen.getByText("Tool result");
    fireEvent.click(disclosure);
    const details = disclosure.closest("details")!;
    details.open = true;
    disclosure.focus();
    detail += " more";
    await act(() => vi.advanceTimersByTimeAsync(2000));
    expect(screen.getByText("Tool result")).toBe(disclosure);
    expect(details.open).toBe(true);
    expect(document.activeElement).toBe(disclosure);
    expect(document.querySelector<HTMLElement>(".app-shell")?.inert).toBe(true);
    fireEvent.keyDown(disclosure, { key: "Escape" });
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(document.activeElement).toBe(first);
    expect(document.querySelector<HTMLElement>(".app-shell")?.inert).toBe(
      false,
    );
  });

  it("confirms a stop for the open task and reads its history after restart", async () => {
    const task = { id: "run", prompt: "Weather", status: "running" };
    let stopped = false;
    const fetch = vi.fn(async (url: string, options?: RequestInit) => {
      if (options?.method === "DELETE") {
        stopped = true;
        return json({ ...task, status: "cancelling" });
      }
      if (url === "/api/agent-tasks/history/run")
        return json({
          ...task,
          status: "cancelled",
          steps: [{ tool: "forecast" }],
        });
      return stopped
        ? new Response("Missing", { status: 404 })
        : json({ task });
    });
    vi.stubGlobal("fetch", fetch);
    vi.spyOn(window, "confirm")
      .mockReturnValueOnce(false)
      .mockReturnValueOnce(true);
    const store = createStore();
    store.set(selectedTaskAtom, task.id);
    render(
      <Provider store={store}>
        <TaskModal />
      </Provider>,
    );
    await flush();
    const stop = screen.getByRole("button", { name: "Stop task" });
    fireEvent.click(stop);
    await flush();
    expect(stopped).toBe(false);
    fireEvent.click(stop);
    await flush();
    expect(
      fetch.mock.calls
        .filter(([, options]) => options?.method === "DELETE")
        .map(([url]) => url),
    ).toEqual(["/api/agent-tasks/run"]);
    expect(screen.getByText("Cancelled")).toBeTruthy();
    expect(screen.getByText("forecast")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Stop task" })).toBeNull();
  });

  it("continues a stopped task from its history detail", async () => {
    const task = {
      id: "one",
      status: "cancelled",
      prompt: "Check order",
      can_resume: true,
    };
    const fetch = vi.fn(async (url: string) => {
      if (url.endsWith("/resume")) return json({ id: "new" });
      if (url.endsWith("/one")) return json(task);
      return json({ tasks: [task], has_history: true });
    });
    vi.stubGlobal("fetch", fetch);
    render(
      <Provider store={createStore()}>
        <TaskHistoryPanel />
      </Provider>,
    );
    fireEvent.click(screen.getByRole("button", { name: /Task history/ }));
    await flush();
    fireEvent.click(screen.getByRole("button", { name: "Check order" }));
    await flush();
    fireEvent.click(screen.getByRole("button", { name: "Continue" }));
    await flush();
    expect(fetch).toHaveBeenCalledWith(
      "/api/agent-tasks/history/one/resume",
      expect.objectContaining({ method: "POST" }),
    );
    expect(screen.queryByRole("dialog")).toBeNull();
  });
  it("paginates history without duplicate rows and aborts a detail request when closing", async () => {
    let detailSignal: AbortSignal | undefined;
    const first = {
      id: "one",
      prompt: "Older run",
      status: "completed",
      duration_ms: 2000,
      tokens: { input: 100, cached_input: 25, output: 20, total: 120 },
    };
    const fetch = vi.fn(async (url: string, options?: RequestInit) => {
      if (url === "/api/agent-tasks")
        return json({ tasks: [], has_history: true });
      if (url === "/api/agent-tasks/history")
        return json({ tasks: [first], next_cursor: "next" });
      if (url.includes("?before="))
        return json({
          tasks: [first, { ...first, id: "two", prompt: "Earlier run" }],
        });
      if (url.endsWith("/two"))
        return json({
          ...first,
          id: "two",
          steps: [
            { kind: "progress", detail: "Found the order." },
            { tool: "lookup", status: "done", detail: "Shipped" },
          ],
        });
      detailSignal = options?.signal as AbortSignal;
      return new Promise<Response>((_resolve, reject) =>
        detailSignal?.addEventListener("abort", () =>
          reject(new Error("aborted")),
        ),
      );
    });
    vi.stubGlobal("fetch", fetch);
    render(
      <Provider store={createStore()}>
        <TaskHistoryPanel />
      </Provider>,
    );
    const opener = screen.getByRole("button", { name: /Task history/ });
    fireEvent.click(opener);
    await flush();
    fireEvent.click(screen.getByRole("button", { name: "Load more" }));
    await flush();
    expect(screen.getAllByRole("button", { name: "Older run" })).toHaveLength(
      1,
    );
    fireEvent.click(screen.getByRole("button", { name: "Earlier run" }));
    await flush();
    expect(screen.getByText("Progress").closest("li")?.textContent).toContain(
      "Found the order.",
    );
    expect(screen.getByText("lookup").closest("li")?.textContent).toContain(
      "Shipped",
    );
    fireEvent.click(
      screen.getByRole("button", { name: "Back to task history" }),
    );
    fireEvent.click(screen.getByRole("button", { name: "Older run" }));
    await flush();
    expect(detailSignal?.aborted).toBe(false);
    fireEvent.click(screen.getByRole("button", { name: "Close task history" }));
    expect(detailSignal?.aborted).toBe(true);
    expect(document.activeElement).toBe(opener);
  });
});
