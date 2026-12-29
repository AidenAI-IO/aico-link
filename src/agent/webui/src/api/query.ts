import { atom } from "jotai/vanilla";
import { startPolling, type PollingOptions } from "./polling";

export interface QueryState<T> {
  data: T | null;
  error: string;
  loading: boolean;
  refresh(): void;
}

// Each store owns one request loop for all mounted consumers. Refresh cancels
// the preceding generation, including reads that started before a mutation.
export function queryAtom<T>(
  read: PollingOptions<T>["read"],
  interval: number | null = null,
) {
  const query = atom<QueryState<T>>({
    data: null,
    error: "",
    loading: true,
    refresh() {},
  });
  query.onMount = (set) => {
    // Polling queries keep their last result (including empty and error
    // states) visible while a new request is in flight.
    const pending =
      interval === null
        ? () => set((state) => ({ ...state, loading: true, error: "" }))
        : undefined;
    pending?.();
    const stop = startPolling({
      interval,
      read,
      pending,
      sample: (data) =>
        set((state) => ({ ...state, data, loading: false, error: "" })),
      failed: (error) =>
        set((state) => ({
          ...state,
          loading: false,
          error: error instanceof Error ? error.message : "Unavailable",
        })),
    });
    set((state) => ({
      ...state,
      refresh() {
        pending?.();
        stop.refresh();
      },
    }));
    return () => {
      stop();
      set((state) => ({ ...state, refresh() {} }));
    };
  };
  return query;
}
