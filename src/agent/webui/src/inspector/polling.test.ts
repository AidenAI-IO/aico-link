import { createStore } from "jotai/vanilla";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { startPolling } from "../api/polling";
import { deviceAtom } from "./device";
import {
  serviceCPU,
  servicesAtom,
  servicesSnapshotAtom,
  unitLogAtom,
} from "./services";

const response = (value: unknown) =>
  ({ ok: true, json: async () => value }) as Response;
beforeEach(() => {
  vi.useFakeTimers();
  vi.spyOn(document, "hidden", "get").mockReturnValue(false);
});
afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("inspector request ownership", () => {
  it("times out a request, retries without overlap, and rejects obsolete responses after visibility changes", async () => {
    const requests: Array<{
      signal: AbortSignal;
      resolve(value: string): void;
    }> = [];
    const sample = vi.fn();
    const failed = vi.fn();
    const stop = startPolling({
      interval: 5000,
      timeout: 1000,
      sample,
      failed,
      read: (signal) =>
        new Promise<string>((resolve, reject) => {
          requests.push({ signal, resolve });
          signal.addEventListener("abort", () => reject(new Error("aborted")));
        }),
    });
    await vi.advanceTimersByTimeAsync(1000);
    expect(failed).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(5000);
    expect(requests).toHaveLength(2);
    vi.spyOn(document, "hidden", "get").mockReturnValue(true);
    document.dispatchEvent(new Event("visibilitychange"));
    requests[1].resolve("stale");
    await vi.advanceTimersByTimeAsync(10000);
    expect(sample).not.toHaveBeenCalled();
    expect(requests).toHaveLength(2);
    vi.spyOn(document, "hidden", "get").mockReturnValue(false);
    document.dispatchEvent(new Event("visibilitychange"));
    requests[2].resolve("current");
    await vi.advanceTimersByTimeAsync(0);
    expect(sample).toHaveBeenLastCalledWith("current");
    stop();
    await vi.advanceTimersByTimeAsync(10000);
    expect(requests).toHaveLength(3);
  });

  it("shares only status requests and discards obsolete responses after resuming a hidden tab", async () => {
    const requests: Array<{
      url: string;
      signal: AbortSignal;
      resolve(value: Response): void;
    }> = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(
        (url: string, options: RequestInit) =>
          new Promise<Response>((resolve) =>
            requests.push({
              url,
              signal: options.signal as AbortSignal,
              resolve,
            }),
          ),
      ),
    );
    const store = createStore();
    const first = store.sub(deviceAtom, () => {});
    const second = store.sub(deviceAtom, () => {});
    expect(requests).toHaveLength(1);
    vi.spyOn(document, "hidden", "get").mockReturnValue(true);
    document.dispatchEvent(new Event("visibilitychange"));
    expect(requests.every((request) => request.signal.aborted)).toBe(true);
    vi.spyOn(document, "hidden", "get").mockReturnValue(false);
    document.dispatchEvent(new Event("visibilitychange"));
    requests[1].resolve(
      response({
        connected: true,
        environment: { device_name: "Current phone" },
      }),
    );
    await vi.advanceTimersByTimeAsync(0);
    requests[0].resolve(response({ connected: false }));
    await vi.advanceTimersByTimeAsync(0);
    expect(store.get(deviceAtom).status?.environment?.device_name).toBe(
      "Current phone",
    );
    first();
    await vi.advanceTimersByTimeAsync(5000);
    expect(requests).toHaveLength(3);
    expect(
      requests.every(({ url }) => url === "/api/phone-bridge/status"),
    ).toBe(true);
    second();
    expect(requests[2].signal.aborted).toBe(true);
    expect(store.get(deviceAtom).status).toBeNull();
  });

  it("retains device data across transient status failures and recovers after repeated failures", async () => {
    let unavailable = false;
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => {
        if (unavailable) throw new Error("Temporarily unavailable");
        return response({
          connected: true,
          environment: { device_name: "Phone" },
        });
      }),
    );
    const store = createStore();
    const stop = store.sub(deviceAtom, () => {});
    await vi.advanceTimersByTimeAsync(0);
    const original = store.get(deviceAtom);
    unavailable = true;
    await vi.advanceTimersByTimeAsync(10000);
    const retained = store.get(deviceAtom);
    expect(retained.status).toEqual(original.status);
    expect(retained.statusStale).toBe(true);
    await vi.advanceTimersByTimeAsync(5000);
    expect(store.get(deviceAtom).status).toBeNull();
    unavailable = false;
    await vi.advanceTimersByTimeAsync(5000);
    expect(store.get(deviceAtom).status?.connected).toBe(true);
    expect(store.get(deviceAtom).statusStale).toBe(false);
    stop();
  });

  it("keeps a collapsed service summary without polling and resets CPU baselines after reopening or a process restart", async () => {
    let sample = 0;
    const fetch = vi.fn(async () =>
      response({
        sampled_at_ms: 1000 + sample++ * 5000,
        services: [
          { unit: "agent", proc: { pid: 10, cpu_total: 100 + sample * 50 } },
        ],
      }),
    );
    vi.stubGlobal("fetch", fetch);
    const store = createStore();
    const summary = store.sub(servicesSnapshotAtom, () => {});
    expect(fetch).not.toHaveBeenCalled();
    const first = store.sub(servicesAtom, () => {});
    const second = store.sub(servicesAtom, () => {});
    await vi.advanceTimersByTimeAsync(0);
    expect(fetch).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(5000);
    let state = store.get(servicesAtom);
    expect(
      serviceCPU(state.current.services![0], state.previous?.services?.[0], 5),
    ).toBe(10);
    expect(
      serviceCPU(
        { ...state.current.services![0], proc: { pid: 11, cpu_total: 250 } },
        state.previous?.services?.[0],
        5,
      ),
    ).toBeNull();
    first();
    second();
    await vi.advanceTimersByTimeAsync(10000);
    expect(fetch).toHaveBeenCalledTimes(2);
    expect(store.get(servicesSnapshotAtom).current.services).toHaveLength(1);
    expect(store.get(servicesSnapshotAtom).sampledAt).toBe(6000);
    const reopened = store.sub(servicesAtom, () => {});
    await vi.advanceTimersByTimeAsync(0);
    state = store.get(servicesAtom);
    expect(state.previous?.sampled_at_ms).toBeUndefined();
    reopened();
    summary();
  });

  it("shares a unit log while mounted and reads its latest tail again after reopening", async () => {
    let version = 0;
    const fetch = vi.fn(async () => response({ log: `latest ${++version}` }));
    vi.stubGlobal("fetch", fetch);
    const store = createStore();
    const log = unitLogAtom("aico-agent.service");
    const first = store.sub(log, () => {});
    const second = store.sub(log, () => {});
    await vi.advanceTimersByTimeAsync(0);
    expect(fetch).toHaveBeenCalledTimes(1);
    expect(store.get(log).text).toBe("latest 1");
    first();
    second();
    const reopened = store.sub(log, () => {});
    await vi.advanceTimersByTimeAsync(0);
    expect(store.get(log).text).toBe("latest 2");
    reopened();
  });
});
