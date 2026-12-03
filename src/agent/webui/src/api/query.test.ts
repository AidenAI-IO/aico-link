import { createStore } from "jotai/vanilla";
import { afterEach, expect, it, vi } from "vitest";
import { queryAtom } from "./query";

afterEach(() => {
  vi.restoreAllMocks();
  vi.useRealTimers();
});
it("shares request ownership and discards responses invalidated by refresh or unmount", async () => {
  vi.useFakeTimers();
  vi.spyOn(document, "hidden", "get").mockReturnValue(false);
  const requests: Array<{ signal: AbortSignal; resolve(value: string): void }> =
    [];
  const query = queryAtom(
    (signal) =>
      new Promise<string>((resolve) => requests.push({ signal, resolve })),
    5000,
  );
  const store = createStore();
  const first = store.sub(query, () => {});
  const second = store.sub(query, () => {});
  expect(requests).toHaveLength(1);
  store.get(query).refresh();
  expect(requests[0].signal.aborted).toBe(true);
  requests[1].resolve("after mutation");
  await vi.advanceTimersByTimeAsync(0);
  requests[0].resolve("before mutation");
  await vi.advanceTimersByTimeAsync(0);
  expect(store.get(query).data).toBe("after mutation");
  first();
  await vi.advanceTimersByTimeAsync(5000);
  expect(requests).toHaveLength(3);
  second();
  expect(requests[2].signal.aborted).toBe(true);
  requests[2].resolve("after unmount");
  await vi.advanceTimersByTimeAsync(0);
  expect(store.get(query).data).toBe("after mutation");
});
