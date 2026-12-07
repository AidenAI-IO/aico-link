import { createStore } from "jotai/vanilla";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { resourcesAtom } from "./store";

beforeEach(() => {
  vi.useFakeTimers();
  vi.spyOn(document, "hidden", "get").mockReturnValue(false);
});
afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("resource polling ownership", () => {
  it("shares one request across subscribers, times out, retries and aborts on final unmount", async () => {
    let signal: AbortSignal | undefined;
    const fetch = vi.fn(
      (_url: string, options: RequestInit) =>
        new Promise<Response>((_resolve, reject) => {
          signal = options.signal as AbortSignal;
          signal.addEventListener("abort", () => reject(new Error("aborted")));
        }),
    );
    vi.stubGlobal("fetch", fetch);
    const store = createStore();
    const first = store.sub(resourcesAtom, () => {});
    const second = store.sub(resourcesAtom, () => {});
    expect(fetch).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(2500);
    expect(signal?.aborted).toBe(true);
    expect(store.get(resourcesAtom).status).toBe("offline");
    await vi.advanceTimersByTimeAsync(1000);
    expect(fetch).toHaveBeenCalledTimes(2);
    first();
    expect(signal?.aborted).toBe(false);
    second();
    expect(signal?.aborted).toBe(true);
    await vi.advanceTimersByTimeAsync(10000);
    expect(fetch).toHaveBeenCalledTimes(2);
  });

  it("discards stale responses after visibility changes and resets rate sampling", async () => {
    const pending: Array<(value: Response) => void> = [];
    const fetch = vi.fn(
      () => new Promise<Response>((resolve) => pending.push(resolve)),
    );
    vi.stubGlobal("fetch", fetch);
    const store = createStore();
    const stop = store.sub(resourcesAtom, () => {});
    vi.spyOn(document, "hidden", "get").mockReturnValue(true);
    document.dispatchEvent(new Event("visibilitychange"));
    await vi.advanceTimersByTimeAsync(5000);
    expect(fetch).toHaveBeenCalledTimes(1);
    vi.spyOn(document, "hidden", "get").mockReturnValue(false);
    document.dispatchEvent(new Event("visibilitychange"));
    pending[1]({
      ok: true,
      json: async () => ({ sampled_at_ms: 2000, boot_id: "current" }),
    } as Response);
    await vi.advanceTimersByTimeAsync(0);
    pending[0]({
      ok: true,
      json: async () => ({ boot_id: "stale" }),
    } as Response);
    await vi.advanceTimersByTimeAsync(0);
    expect(store.get(resourcesAtom)).toMatchObject({
      current: { boot_id: "current" },
      previous: null,
      status: "live",
    });
    stop();
  });
});
