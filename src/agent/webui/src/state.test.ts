import { beforeEach, describe, expect, it, vi } from "vitest";
import { agentWebStore, menuOpenAtom, runtimeAtom, themeAtom } from "./state";
import { toggleTheme } from "./theme";

describe("shared Agent Web UI state", () => {
  beforeEach(() => {
    localStorage.clear();
    agentWebStore.set(themeAtom, "dark");
    agentWebStore.set(menuOpenAtom, false);
    agentWebStore.set(runtimeAtom, {
      busy: false,
      connected: true,
      steerPending: false,
      voiceActive: false,
    });
  });

  it("shares runtime updates through one Jotai store", () => {
    agentWebStore.set(runtimeAtom, {
      busy: true,
      connected: false,
      steerPending: true,
      voiceActive: true,
    });
    expect(agentWebStore.get(runtimeAtom)).toEqual({
      busy: true,
      connected: false,
      steerPending: true,
      voiceActive: true,
    });
  });

  it("persists an explicit theme choice", () => {
    vi.stubGlobal("matchMedia", () => ({ matches: false }));
    toggleTheme(agentWebStore);
    expect(agentWebStore.get(themeAtom)).toBe("light");
    expect(document.documentElement.dataset.theme).toBe("light");
    expect(localStorage.getItem("aico.webui.theme")).toBe("light");
  });
});
