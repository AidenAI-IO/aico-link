import { atom, createStore } from "jotai/vanilla";
import {
  activeRunAtom,
  chatStateAtom,
  connectedAtom,
  voiceViewAtom,
} from "./runtime/state";

export type Theme = "dark" | "light";

export interface RuntimeSnapshot {
  busy: boolean;
  connected: boolean;
  steerPending: boolean;
  voiceActive: boolean;
}

export const themeAtom = atom<Theme>("dark");
export const menuOpenAtom = atom(false);
export const runtimeAtom = atom<RuntimeSnapshot>((get) => ({
  busy: Boolean(get(activeRunAtom)) || get(chatStateAtom).stopping,
  connected: get(connectedAtom),
  steerPending: Boolean(get(chatStateAtom).pending),
  voiceActive: get(voiceViewAtom).active,
}));
export const agentWebStore = createStore();
