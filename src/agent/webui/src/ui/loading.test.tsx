import { Provider, createStore } from "jotai";
import { act, cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { FilesPanel } from "../files/FilesPanel";
import { TasksPanel } from "../tasks/TasksPanel";
import { DevicePanel } from "../inspector/DevicePanel";
import { CoreServicesPanel } from "../inspector/CoreServicesPanel";
import {
  coreIncidentsExpandedAtom,
  coreServicesExpandedAtom,
} from "../inspector/services";
import { ResourcesPanel } from "../resources/ResourcesPanel";
import { ContextPage } from "../diagnostics/Context";
import { MemoryPage } from "../diagnostics/Memory";
import { UTGPanel } from "../diagnostics/UTG";

beforeEach(() => {
  vi.useFakeTimers();
  vi.spyOn(document, "hidden", "get").mockReturnValue(false);
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

it.each([
  { name: "files", Component: FilesPanel, poll: 5000 },
  { name: "tasks", Component: TasksPanel, poll: 2000 },
  { name: "device", Component: DevicePanel, poll: 5000 },
  { name: "services", Component: CoreServicesPanel, poll: 5000 },
  { name: "resources", Component: ResourcesPanel, poll: 1000 },
  { name: "context", Component: ContextPage },
  { name: "memory", Component: MemoryPage },
  { name: "UTG", Component: UTGPanel },
])(
  "handles delayed initial $name reads, failures, and refreshes",
  async ({ name, Component, poll }) => {
    const pending: Array<(value: Response) => void> = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(() => new Promise<Response>((resolve) => pending.push(resolve))),
    );
    const store = createStore();
    store.set(coreServicesExpandedAtom, true);
    store.set(coreIncidentsExpandedAtom, true);
    const view = render(
      <Provider store={store}>
        <Component />
      </Provider>,
    );
    const failure = /unavailable|offline|Request failed|Could not load/i;
    expect(view.container.textContent).not.toMatch(failure);
    expect(view.container.textContent).not.toMatch(
      /No screen|No shared files|No background tasks|No recent episodes|No messages in this context|no active session/,
    );
    expect(view.container.querySelector(".loading-placeholder")).not.toBeNull();
    await act(async () => {
      for (const finish of pending.splice(0))
        finish(new Response("offline", { status: 503 }));
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(view.container.textContent).toMatch(failure);
    act(() => document.dispatchEvent(new Event("visibilitychange")));
    expect(pending.length).toBeGreaterThan(0);
    if (poll) {
      expect(view.container.textContent).toMatch(failure);
      expect(view.container.querySelector(".loading-placeholder")).toBeNull();
    } else {
      expect(view.container.textContent).not.toMatch(failure);
      expect(
        view.container.querySelector(".loading-placeholder"),
      ).not.toBeNull();
    }
    await act(async () => {
      for (const finish of pending.splice(0))
        finish(
          new Response(
            JSON.stringify({
              connected: false,
              enabled: true,
              available: true,
              tasks: [],
              files: [],
              items: [],
              episodes: [],
              services: [],
              events: [],
              nodes: [],
              edges: [],
              intents: [],
              tips: [],
            }),
            { headers: { "Content-Type": "application/json" } },
          ),
        );
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(screen.queryByRole("status", { name: /^Loading/ })).toBeNull();
    if (name === "files")
      expect(screen.getByText("No shared files.")).toBeTruthy();
    if (name === "tasks")
      expect(screen.getByText("No background tasks.")).toBeTruthy();
    if (poll) {
      const settled = view.container.textContent;
      await act(() => vi.advanceTimersByTimeAsync(poll));
      expect(pending.length).toBeGreaterThan(0);
      expect(view.container.querySelector(".loading-placeholder")).toBeNull();
      expect(view.container.textContent).toBe(settled);
    }
  },
);
