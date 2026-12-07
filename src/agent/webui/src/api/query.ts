import { atom } from "jotai/vanilla";
import { startPolling } from "./polling";

export interface QueryState<T> {
  data: T | null;
  error: string;
  loading: boolean;
  refresh(): void;
}

// Each store owns one request loop for all mounted consumers. Refresh cancels
// the preceding generation, including reads that started before a mutation.
export function queryAtom<T>(
  read: (signal: AbortSignal) => Promise<T>,
  interval: number | null = null,
) {
  const query = atom<QueryState<T>>({
    data: null,
    error: "",
    loading: true,
    refresh() {},
  });
  query.onMount = (set) => {
    set((state) => ({ ...state, loading: true, error: "" }));
    const stop = startPolling({
      interval,
      read,
      pending: () => set((state) => ({ ...state, loading: true, error: "" })),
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
        set((current) => ({ ...current, loading: true, error: "" }));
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
