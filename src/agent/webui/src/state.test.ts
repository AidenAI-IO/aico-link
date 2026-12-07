import { beforeEach, describe, expect, it, vi } from "vitest";
import { agentWebStore, menuOpenAtom, themeAtom } from "./state";
import { toggleTheme } from "./theme";

describe("shared Agent Web UI state", () => {
  beforeEach(() => {
    localStorage.clear();
    agentWebStore.set(themeAtom, "dark");
    agentWebStore.set(menuOpenAtom, false);
  });

  it("persists an explicit theme choice", () => {
    vi.stubGlobal("matchMedia", () => ({ matches: false }));
    toggleTheme(agentWebStore);
    expect(agentWebStore.get(themeAtom)).toBe("light");
    expect(document.documentElement.dataset.theme).toBe("light");
    expect(localStorage.getItem("aico.webui.theme")).toBe("light");
  });
});
