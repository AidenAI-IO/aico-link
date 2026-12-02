import { Provider } from "jotai";
import { fireEvent, render, screen } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { agentWebStore, menuOpenAtom, themeAtom } from "./state";
import { TopBar } from "./TopBar";

describe("TopBar", () => {
  beforeEach(() => {
    agentWebStore.set(themeAtom, "dark");
    agentWebStore.set(menuOpenAtom, false);
    window.clearSession = vi.fn();
    window.clearSessionAndMemory = vi.fn();
  });

  it("shares menu state and invokes the existing session service", () => {
    render(
      <Provider store={agentWebStore}>
        <TopBar />
      </Provider>,
    );

    const menu = screen.getByLabelText("More actions").closest("details");
    expect(menu?.hasAttribute("open")).toBe(false);
    menu!.open = true;
    fireEvent(menu!, new Event("toggle"));
    expect(agentWebStore.get(menuOpenAtom)).toBe(true);

    fireEvent.click(screen.getByRole("button", { name: "Clear session" }));
    expect(window.clearSession).toHaveBeenCalledOnce();
  });
});
