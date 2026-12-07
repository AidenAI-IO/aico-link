import { Provider } from "jotai";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { Composer } from "./Composer";
import { agentWebStore } from "./state";
import { draftsAtom } from "./composer/attachments";
import {
  chatStateAtom,
  draftTextAtom,
  runtimeActionsAtom,
} from "./runtime/state";
import { mockActions } from "./runtime/test-helpers";

afterEach(cleanup);

describe("Composer", () => {
  let actions: ReturnType<typeof mockActions>;
  beforeEach(() => {
    agentWebStore.set(draftsAtom, [
      { id: 1, kind: "file", name: "notes.txt", size: 5 },
      { id: 2, kind: "file", name: "report.csv", size: 8 },
    ]);
    agentWebStore.set(draftTextAtom, "continue the task");
    agentWebStore.set(chatStateAtom, (state) => ({
      ...state,
      external: { id: "run", startedAt: Date.now(), steerable: true },
    }));
    actions = mockActions();
    agentWebStore.set(runtimeActionsAtom, actions);
  });

  it("renders the protocol-compatible controls from shared state", () => {
    const { container } = render(
      <Provider store={agentWebStore}>
        <Composer />
      </Provider>,
    );

    const form = container.querySelector("form");
    expect(form?.dataset.attachmentCount).toBe("2");
    expect(form?.dataset.draftPresent).toBe("true");
    expect(form?.dataset.primaryMode).toBe("steer");
    expect(container.querySelector("#input")).not.toBeNull();
    expect(container.querySelector("#draftAttachments")).not.toBeNull();

    fireEvent.submit(form!);
    expect(actions.send).toHaveBeenCalledOnce();
    expect(screen.getByRole("button", { name: "Add file" })).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Remove notes.txt" }));
    expect(document.activeElement).toBe(
      screen.getByRole("button", { name: "Remove report.csv" }),
    );
    fireEvent.click(screen.getByRole("button", { name: "Remove report.csv" }));
    expect(document.activeElement).toBe(container.querySelector("#input"));
  });
  it("preserves the default text paste when an active run rejects clipboard images", () => {
    render(
      <Provider store={agentWebStore}>
        <Composer />
      </Provider>,
    );
    const clipboardData = {
      files: [new File(["image"], "pasted.png", { type: "image/png" })],
      getData: () => "pasted text",
    };
    expect(
      fireEvent.paste(screen.getByRole("textbox"), { clipboardData }),
    ).toBe(true);
    expect(agentWebStore.get(draftsAtom)).toHaveLength(2);
  });
});
