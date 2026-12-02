import { atom, createStore } from "jotai/vanilla";

export type Theme = "dark" | "light";

export interface RuntimeSnapshot {
  busy: boolean;
  connected: boolean;
  steerPending: boolean;
  voiceActive: boolean;
}

export interface ComposerSnapshot {
  attachmentCount: number;
  draft: string;
  hint: string;
  mode: string;
}

export const themeAtom = atom<Theme>("dark");
export const menuOpenAtom = atom(false);
export const runtimeAtom = atom<RuntimeSnapshot>({
  busy: false,
  connected: true,
  steerPending: false,
  voiceActive: false,
});
export const composerAtom = atom<ComposerSnapshot>({
  attachmentCount: 0,
  draft: "",
  hint: "",
  mode: "send",
});

export const agentWebStore = createStore();
