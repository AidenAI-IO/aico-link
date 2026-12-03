import { Provider } from "jotai";
import { fireEvent, render, screen } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { Composer } from "./Composer";
import { agentWebStore, composerAtom } from "./state";
import { draftsAtom } from "./composer/attachments";

describe("Composer", () => {
  beforeEach(() => {
    agentWebStore.set(draftsAtom, [
      { id: 1, kind: "file", name: "notes.txt", size: 5 },
      { id: 2, kind: "file", name: "report.csv", size: 8 },
    ]);
    agentWebStore.set(composerAtom, {
      attachmentCount: 2,
      draft: "continue the task",
      hint: "",
      mode: "steer",
    });
    window.sendMessage = vi.fn();
    window.toggleRealtimeVoiceMute = vi.fn();
    window.toggleRealtimeVoiceSpeaker = vi.fn();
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
    expect(window.sendMessage).toHaveBeenCalledOnce();
    expect(screen.getByRole("button", { name: "Add file" })).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Remove notes.txt" }));
    expect(document.activeElement).toBe(
      screen.getByRole("button", { name: "Remove report.csv" }),
    );
    fireEvent.click(screen.getByRole("button", { name: "Remove report.csv" }));
    expect(document.activeElement).toBe(container.querySelector("#input"));
  });
});
