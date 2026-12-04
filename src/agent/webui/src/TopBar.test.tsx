import { Provider } from "jotai";
import { fireEvent, render, screen } from "@testing-library/react";
import { beforeEach, describe, expect, it } from "vitest";
import { agentWebStore, menuOpenAtom, themeAtom } from "./state";
import { TopBar } from "./TopBar";
import { runtimeActionsAtom } from "./runtime/state";
import { mockActions } from "./runtime/test-helpers";

describe("TopBar", () => {
  let actions: ReturnType<typeof mockActions>;
  beforeEach(() => {
    agentWebStore.set(themeAtom, "dark");
    agentWebStore.set(menuOpenAtom, false);
    actions = mockActions();
    agentWebStore.set(runtimeActionsAtom, actions);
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
    expect(
      screen.getByRole("link", { name: "Memory" }).getAttribute("href"),
    ).toBe("/web-ui/memory.html");

    fireEvent.click(screen.getByRole("button", { name: "Clear session" }));
    expect(actions.clear).toHaveBeenCalledOnce();
  });
});
