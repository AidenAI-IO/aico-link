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
  it("starts interactive video only on Play and releases it on shrink, Escape, hiding or unmount", () => {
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
    const preview = vi.fn((_signal: AbortSignal) => {});
    vi.stubGlobal("AicoVideoPreview", preview);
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
        status: {
          connected: true,
          environment: {
            device_name: "Phone",
            battery: { level: 0.8, charging: true },
          },
        },
        statusStale: false,
      }),
    );
    expect(preview).not.toHaveBeenCalled();
    expect(view.container.querySelector("video")).toBeNull();
    expect(screen.getByText("80% · charging")).toBeTruthy();
    act(() =>
      store.set(deviceAtom, (current) => ({
        ...current,
        statusStale: true,
      })),
    );
    expect(screen.getByText("Connection status unavailable")).toBeTruthy();
    expect(screen.getByText("Phone")).toBeTruthy();
    const play = () =>
      fireEvent.click(screen.getByRole("button", { name: /Play and control/ }));
    play();
    expect(preview).toHaveBeenCalledTimes(1);
    expect(
      view.container.querySelector<HTMLInputElement>("#videoControlEnabled")
        ?.checked,
    ).toBe(true);
    fireEvent.click(screen.getByLabelText("Live device screen"));
    expect(preview.mock.calls[0][0].aborted).toBe(false);
    expect(
      view.container
        .querySelector("aside")
        ?.classList.contains("screen-expanded"),
    ).toBe(true);
    fireEvent.click(screen.getByRole("button", { name: /shrink screen/ }));
    expect(preview.mock.calls[0][0].aborted).toBe(true);
    play();
    fireEvent.keyDown(document, { key: "Escape" });
    expect(preview.mock.calls[1][0].aborted).toBe(true);
    play();
    vi.spyOn(document, "hidden", "get").mockReturnValue(true);
    fireEvent(document, new Event("visibilitychange"));
    expect(preview.mock.calls[2][0].aborted).toBe(true);
    vi.spyOn(document, "hidden", "get").mockReturnValue(false);
    fireEvent(document, new Event("visibilitychange"));
    expect(preview).toHaveBeenCalledTimes(3);
    play();
    view.unmount();
    expect(preview.mock.calls[3][0].aborted).toBe(true);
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
