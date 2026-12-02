import { atom, createStore } from "jotai/vanilla";

export type Theme = "dark" | "light";

export interface RuntimeSnapshot {
  busy: boolean;
  connected: boolean;
  voiceActive: boolean;
}

export const themeAtom = atom<Theme>("dark");
export const menuOpenAtom = atom(false);
export const runtimeAtom = atom<RuntimeSnapshot>({
  busy: false,
  connected: true,
  voiceActive: false,
});

export const agentWebStore = createStore();
