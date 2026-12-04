import { atom } from "jotai/vanilla";
import type { ResourceState } from "./model";
import { startResourcePolling } from "./polling";

export const resourcesAtom = atom<ResourceState>({
  current: {},
  previous: null,
  status: "loading",
});

// Jotai starts this once for the first mounted subscriber and cleans it up
// after the last subscriber leaves, including React StrictMode remounts.
resourcesAtom.onMount = (set) =>
  startResourcePolling({
    pending: () =>
      set((state) =>
        Object.keys(state.current).length
          ? state
          : { ...state, status: "loading" },
      ),
    sample: (snapshot) =>
      set((state) => ({
        current: snapshot,
        previous: state.status === "live" ? state.current : null,
        status: "live",
      })),
    offline: () => set({ current: {}, previous: null, status: "offline" }),
    reset: () =>
      set((state) => ({ ...state, previous: null, status: "loading" })),
  });
