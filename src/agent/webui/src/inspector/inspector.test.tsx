import { createStore, Provider } from "jotai";
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { DevicePanel } from "./DevicePanel";
import { CoreServicesPanel } from "./CoreServicesPanel";
import { deviceAtom } from "./device";
import {
  coreServicesExpandedAtom,
  incidentsAtom,
  selectedIncidentAtom,
  servicesSnapshotAtom,
} from "./services";

beforeEach(() => {
  vi.spyOn(document, "hidden", "get").mockReturnValue(false);
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("React inspector", () => {
  it("reuses the device frame element, releases replaced blob URLs and supports keyboard expansion", () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(
        (_url: string, options: RequestInit) =>
          new Promise((_resolve, reject) =>
            options.signal?.addEventListener("abort", () =>
              reject(new Error("aborted")),
            ),
          ),
      ),
    );
    const create = vi
      .fn()
      .mockReturnValueOnce("blob:first")
      .mockReturnValueOnce("blob:second");
    const revoke = vi.fn();
    vi.stubGlobal(
      "URL",
      class extends URL {
        static createObjectURL = create;
        static revokeObjectURL = revoke;
      },
    );
    const store = createStore();
    const view = render(
      <Provider store={store}>
        <aside id="inspector" className="inspector">
          <DevicePanel />
        </aside>
      </Provider>,
    );
    act(() =>
      store.set(deviceAtom, {
        statusLoading: false,
        frameLoading: false,
        status: {
          connected: true,
          environment: {
            device_name: "Phone",
            battery: { level: 0.8, charging: true },
          },
        },
        statusStale: false,
        frame: {
          blob: new Blob(["first"]),
          stale: false,
          receivedAt: "2026-12-02T12:00:00Z",
        },
      }),
    );
    const frame = screen.getByRole("img", {
      name: "Latest screen of the connected device",
    });
    expect(frame.getAttribute("src")).toBe("blob:first");
    expect(screen.getByText("80% · charging")).toBeTruthy();
    act(() =>
      store.set(deviceAtom, (current) => ({
        ...current,
        statusStale: true,
        frame: { ...current.frame!, stale: true },
      })),
    );
    expect(screen.getByText("Connection status unavailable")).toBeTruthy();
    expect(screen.getByText("Phone")).toBeTruthy();
    expect(screen.getByText("Stale frame")).toBeTruthy();
    expect(create).toHaveBeenCalledTimes(1);
    expect(revoke).not.toHaveBeenCalled();
    const button = screen.getByRole("button");
    fireEvent.keyDown(button, { key: "Enter" });
    expect(
      view.container
        .querySelector("aside")
        ?.classList.contains("screen-expanded"),
    ).toBe(true);
    fireEvent.keyDown(document, { key: "Escape" });
    expect(button.getAttribute("aria-pressed")).toBe("false");
    act(() =>
      store.set(deviceAtom, {
        statusLoading: false,
        frameLoading: false,
        status: null,
        statusStale: false,
        frame: {
          blob: new Blob(["second"]),
          stale: true,
          receivedAt: "2026-12-02T12:00:01Z",
        },
      }),
    );
    expect(
      screen.getByRole("img", {
        name: "Latest screen of the connected device",
      }),
    ).toBe(frame);
    expect(frame.getAttribute("src")).toBe("blob:second");
    expect(revoke).toHaveBeenCalledWith("blob:first");
    expect(screen.queryByText("Phone")).toBeNull();
    expect(screen.getByText("Stale frame")).toBeTruthy();
    view.unmount();
    expect(revoke).toHaveBeenCalledWith("blob:second");
  });

  it("keeps service and incident controls stable while refreshing, and displays one latest unit log", async () => {
    const fetch = vi.fn(async (url: string) => ({
      ok: true,
      json: async () =>
        url.includes("incident-log")
          ? { log: "latest unit log" }
          : url.includes("incidents?")
            ? {
                events: [
                  {
                    unit: "aico-agent.service",
                    ts: "2026-12-02T12:00:00Z",
                    severity: "failed",
                    result: "signal",
                    exec_main_status: 9,
                  },
                ],
              }
            : {
                sampled_at_ms: 1000,
                services: [
                  {
                    unit: "aico-agent.service",
                    label: "Agent",
                    severity: "failed",
                    proc: { pid: 1, cpu_total: 10 },
                  },
                ],
              },
    }));
    vi.stubGlobal("fetch", fetch);
    const copy = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", {
      value: { writeText: copy },
      configurable: true,
    });
    const store = createStore();
    const view = render(
      <Provider store={store}>
        <CoreServicesPanel />
      </Provider>,
    );
    expect(fetch).not.toHaveBeenCalled();
    act(() => store.set(coreServicesExpandedAtom, true));
    const service = await screen.findByRole("button", {
      name: /Agent.*Failed/,
    });
    service.focus();
    fireEvent.click(service);
    await screen.findByText("latest unit log");
    expect(screen.getByText(/SIGKILL/)).toBeTruthy();
    const logCopy = screen.getByRole("button", { name: "Copy" });
    logCopy.focus();
    act(() => {
      store.set(servicesSnapshotAtom, (state) => ({
        ...state,
        sampledAt: 6000,
        current: {
          sampled_at_ms: 6000,
          services: [
            {
              unit: "aico-agent.service",
              label: "Agent",
              severity: "ok",
              proc: { pid: 2, cpu_total: 15 },
            },
            { unit: "aico-frame.service", label: "Frame", severity: "ok" },
          ],
        },
      }));
      store.set(incidentsAtom, (state) => ({
        ...state,
        events: state.events.map((event) => ({
          ...event,
          sub_state: "updated",
        })),
      }));
    });
    expect(screen.getByRole("button", { name: /Agent.*OK/ })).toBe(service);
    expect(screen.getByRole("button", { name: "Copy" })).toBe(logCopy);
    expect(document.activeElement).toBe(logCopy);
    expect(
      view.container.querySelector<HTMLDetailsElement>(".core-incident-item")
        ?.open,
    ).toBe(true);
    expect(
      fetch.mock.calls.filter(([url]) => url.includes("incident-log")),
    ).toHaveLength(1);
    fireEvent.click(logCopy);
    await waitFor(() => expect(copy).toHaveBeenCalledWith("latest unit log"));
    fireEvent.click(screen.getByRole("button", { name: /Frame.*OK/ }));
    expect(store.get(selectedIncidentAtom)).toBe("");
    expect(screen.queryByText("latest unit log")).toBeNull();
    act(() => store.set(coreServicesExpandedAtom, false));
    expect(screen.getByText("2 ok").title).toBe(
      `Last updated ${new Date(6000).toLocaleString()}. Updates pause while collapsed.`,
    );
  });
});
