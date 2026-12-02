import { Provider } from "jotai";
import { render } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { ActivityLayer } from "./ActivityLayer";
import { agentWebStore, runtimeAtom } from "./state";

describe("ActivityLayer", () => {
  beforeEach(() => {
    agentWebStore.set(runtimeAtom, {
      busy: true,
      connected: true,
      steerPending: true,
      voiceActive: true,
    });
    window.cancelCurrentRun = vi.fn();
    window.cancelPendingSteer = vi.fn();
    window.markStopRunPointer = vi.fn();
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
