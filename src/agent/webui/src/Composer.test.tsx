import { Provider } from "jotai";
import { fireEvent, render, screen } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { Composer } from "./Composer";
import { agentWebStore, composerAtom } from "./state";

describe("Composer", () => {
  beforeEach(() => {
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
  });
});
