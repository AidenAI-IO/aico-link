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

  it("shares device requests and discards an old screenshot after resuming a hidden tab", async () => {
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
    expect(requests).toHaveLength(2);
    vi.spyOn(document, "hidden", "get").mockReturnValue(true);
    document.dispatchEvent(new Event("visibilitychange"));
    expect(requests.every((request) => request.signal.aborted)).toBe(true);
    vi.spyOn(document, "hidden", "get").mockReturnValue(false);
    document.dispatchEvent(new Event("visibilitychange"));
    requests[2].resolve(
      response({
        connected: true,
        environment: { device_name: "Current phone" },
      }),
    );
    requests[3].resolve(
      response({ data: { image: "aGVsbG8=", meta: { stale: false } } }),
    );
    await vi.advanceTimersByTimeAsync(0);
    requests[0].resolve(response({ connected: false }));
    requests[1].resolve(
      response({ data: { image: "b2xk", meta: { stale: true } } }),
    );
    await vi.advanceTimersByTimeAsync(0);
    expect(store.get(deviceAtom).status?.environment?.device_name).toBe(
      "Current phone",
    );
    expect(store.get(deviceAtom).frame?.blob.size).toBe(5);
    expect(store.get(deviceAtom).frame?.stale).toBe(false);
    first();
    await vi.advanceTimersByTimeAsync(5000);
    expect(requests).toHaveLength(6);
    second();
    expect(requests[4].signal.aborted).toBe(true);
    expect(requests[5].signal.aborted).toBe(true);
    expect(store.get(deviceAtom).frame).toBeNull();
  });

  it.each(["status", "screenshot"])(
    "retains device data across transient %s failures and recovers after repeated failures",
    async (endpoint) => {
      let unavailable = false;
      vi.stubGlobal(
        "fetch",
        vi.fn(async (url: string) => {
          if (unavailable && url.endsWith(endpoint))
            throw new Error("Temporarily unavailable");
          return response(
            url.endsWith("status")
              ? { connected: true, environment: { device_name: "Phone" } }
              : { data: { image: "aGVsbG8=" } },
          );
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
      if (endpoint === "status") expect(retained.statusStale).toBe(true);
      else {
        expect(retained.frame?.blob).toBe(original.frame?.blob);
        expect(retained.frame?.stale).toBe(true);
      }
      await vi.advanceTimersByTimeAsync(5000);
      if (endpoint === "status") {
        expect(store.get(deviceAtom).status).toBeNull();
        expect(store.get(deviceAtom).frame?.stale).toBe(false);
      } else expect(store.get(deviceAtom).frame).toBeNull();
      unavailable = false;
      await vi.advanceTimersByTimeAsync(5000);
      expect(store.get(deviceAtom).status?.connected).toBe(true);
      expect(store.get(deviceAtom).statusStale).toBe(false);
      expect(store.get(deviceAtom).frame?.stale).toBe(false);
      stop();
    },
  );

  it("keeps the current frame and accepts new screenshots while the app is disconnected", async () => {
    let connected = true;
    let releaseFrame: ((value: Response) => void) | undefined;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => {
        if (url.endsWith("status")) return response({ connected });
        if (!connected)
          return new Promise<Response>((resolve) => {
            releaseFrame = resolve;
          });
        return response({ data: { image: "aGVsbG8=" } });
      }),
    );
    const store = createStore();
    const stop = store.sub(deviceAtom, () => {});
    await vi.advanceTimersByTimeAsync(0);
    const initial = store.get(deviceAtom).frame;
    expect(initial?.blob.size).toBe(5);
    connected = false;
    await vi.advanceTimersByTimeAsync(5000);
    expect(store.get(deviceAtom).status?.connected).toBe(false);
    expect(store.get(deviceAtom).frame).toBe(initial);
    expect(releaseFrame).toBeTypeOf("function");
    releaseFrame!(response({ data: { image: "b2xk" } }));
    await vi.advanceTimersByTimeAsync(0);
    expect(store.get(deviceAtom).frame?.blob.size).toBe(3);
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
