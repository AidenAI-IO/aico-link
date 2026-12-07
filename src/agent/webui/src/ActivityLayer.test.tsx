import { Provider } from "jotai";
import { cleanup, render } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { ActivityLayer } from "./ActivityLayer";
import { agentWebStore } from "./state";
import { chatStateAtom, voiceStateAtom } from "./runtime/state";
afterEach(cleanup);

describe("ActivityLayer", () => {
  beforeEach(() => {
    agentWebStore.set(chatStateAtom, (state) => ({
      ...state,
      external: { id: "active", startedAt: Date.now(), steerable: true },
      pending: { content: "Follow up" },
    }));
    agentWebStore.set(voiceStateAtom, (state) => ({
      ...state,
      status: {
        ...state.status,
        available: true,
        state: "running",
        route: "device",
      },
    }));
  });

  it("projects runtime state without changing protocol element ids", () => {
    const { container } = render(
      <Provider store={agentWebStore}>
        <ActivityLayer />
      </Provider>,
    );

    expect(
      container.querySelector("#loading")?.getAttribute("data-shared-busy"),
    ).toBe("true");
    expect(
      container
        .querySelector("#pendingSteer")
        ?.getAttribute("data-shared-pending"),
    ).toBe("true");
    expect(
      container
        .querySelector("#voiceStage")
        ?.getAttribute("data-shared-active"),
    ).toBe("true");
    expect(container.querySelector("#stopRunBtn")).not.toBeNull();
  });
});
