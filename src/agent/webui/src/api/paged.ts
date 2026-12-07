import { atom } from "jotai/vanilla";

interface PageState<T> {
  items: T[];
  cursor: string;
  loading: boolean;
  error: string;
  more(): void;
}
export function pagedAtom<T extends { id: string }>(
  read: (
    cursor: string,
    signal: AbortSignal,
  ) => Promise<{ items: T[]; cursor: string }>,
) {
  const state = atom<PageState<T>>({
    items: [],
    cursor: "",
    loading: true,
    error: "",
    more() {},
  });
  state.onMount = (set) => {
    let stopped = false;
    let active: AbortController | null = null;
    let cursor = "";
    async function more() {
      if (active || stopped) return;
      const controller = new AbortController();
      active = controller;
      const timeout = setTimeout(() => controller.abort(), 10000);
      set((current) => ({ ...current, loading: true, error: "" }));
      try {
        const page = await read(cursor, controller.signal);
        if (stopped) return;
        if (controller.signal.aborted) throw new Error("Unavailable");
        cursor = page.cursor;
        set((current) => ({
          ...current,
          items: [
            ...new Map(
              [...current.items, ...page.items].map((item) => [item.id, item]),
            ).values(),
          ],
          cursor,
          loading: false,
        }));
      } catch {
        if (!stopped)
          set((current) => ({
            ...current,
            error: "Unavailable",
            loading: false,
          }));
      } finally {
        clearTimeout(timeout);
        active = null;
      }
    }
    set({
      items: [],
      cursor: "",
      loading: true,
      error: "",
      more: () => void more(),
    });
    void more();
    return () => {
      stopped = true;
      active?.abort();
    };
  };
  return state;
}
