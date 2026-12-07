import { Provider } from "jotai";
import { createStore } from "jotai/vanilla";
import { act, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ResourcesPanel } from "./ResourcesPanel";
import {
  cpuPercent,
  networkRate,
  previousSample,
  usagePercent,
  type ResourceSnapshot,
} from "./model";
import { resourcesAtom } from "./store";

vi.mock("./polling", () => ({ startResourcePolling: () => () => {} }));

function sample(overrides: Partial<ResourceSnapshot> = {}): ResourceSnapshot {
  return {
    sampled_at_ms: 1000,
    boot_id: "boot-a",
    wifi: [
      {
        name: "wlan0",
        index: 3,
        ips: ["2001:db8::122", "192.0.2.122"],
        rx_bytes: 1024,
        tx_bytes: 2048,
      },
    ],
    battery: { percent: 0, millivolts: 3700 },
    cpu: { total: 100, idle: 50 },
    npu_percent: 0,
    memory: { used_bytes: 1024, total_bytes: 2048 },
    cma: { used_bytes: 1024, total_bytes: 4096 },
    disks: [
      { path: "/userdata", usage: { used_bytes: 1024, total_bytes: 4096 } },
    ],
    ...overrides,
  };
}

afterEach(() => vi.restoreAllMocks());

describe("hardware resources", () => {
  it("renders zero values, IPv4 summaries, details and live differences while preserving expanded panels", () => {
    const store = createStore();
    store.set(resourcesAtom, {
      current: sample(),
      previous: null,
      status: "live",
    });
    const { container } = render(
      <Provider store={store}>
        <ResourcesPanel />
      </Provider>,
    );
    fireEvent.click(screen.getByText("Hardware resources"));
    const panel = container.querySelector("details")!;
    expect(panel.open).toBe(true);
    expect(screen.getByText("192.0.2.122").title).toContain("2001:db8::122");
    expect(
      container
        .querySelector('meter[aria-label="Battery level"]')
        ?.getAttribute("value"),
    ).toBe("0");
    expect(screen.getByText("1.0 KiB / 2.0 KiB (50%)")).toBeTruthy();
    expect(screen.getByText("Open terminal ↗").getAttribute("href")).toBe(
      "/webtty/",
    );
    act(() =>
      store.set(resourcesAtom, {
        previous: sample(),
        current: sample({
          sampled_at_ms: 3000,
          cpu: { total: 300, idle: 100 },
          wifi: [
            {
              name: "wlan0",
              index: 3,
              ips: [],
              rx_bytes: 5120,
              tx_bytes: 4096,
            },
          ],
        }),
        status: "live",
      }),
    );
    expect(screen.getByText("CPU 75% · MEM 50%")).toBeTruthy();
    expect(screen.getByText("2.0 KiB/s")).toBeTruthy();
    expect(panel.open).toBe(true);
    act(() =>
      store.set(resourcesAtom, {
        current: {},
        previous: null,
        status: "offline",
      }),
    );
    expect(screen.getByRole("status").textContent).toBe("Offline · retrying");
    expect(
      container
        .querySelector('meter[aria-label="Memory usage"]')
        ?.hasAttribute("hidden"),
    ).toBe(true);
  });

  it("rejects invalid usages and restarts sampling after counters roll back, interfaces change or the device reboots", () => {
    const first = sample();
    expect(usagePercent({ used_bytes: 20, total_bytes: 10 })).toBeNull();
    expect(usagePercent({ used_bytes: -1, total_bytes: 10 })).toBeNull();
    expect(
      cpuPercent(sample({ cpu: { total: 20, idle: 5 } }), first),
    ).toBeNull();
    expect(
      networkRate({ ...first.wifi![0], rx_bytes: 1 }, first, 1, "rx_bytes"),
    ).toBe("Sampling…");
    expect(
      networkRate({ ...first.wifi![0], index: 4 }, first, 1, "rx_bytes"),
    ).toBe("Sampling…");
    for (const change of [
      { boot_id: "boot-b", sampled_at_ms: 2000 },
      { sampled_at_ms: 500 },
    ]) {
      expect(
        previousSample({
          current: sample(change),
          previous: first,
          status: "live",
        }),
      ).toBeNull();
    }
  });
});
