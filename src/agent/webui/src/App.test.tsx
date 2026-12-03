import { Provider } from "jotai";
import { render } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { App, type AppTargets } from "./App";
import { agentWebStore } from "./state";

vi.mock("./resources/polling", () => ({
  startResourcePolling: () => () => {},
}));

describe("App", () => {
  let targets: AppTargets;

  beforeEach(() => {
    document.body.innerHTML = `
      <div id="topbar-target"></div>
      <div id="activity-target"></div>
      <div id="composer-target"></div>
      <div id="resources-target"></div>
      <div id="conversation"></div>
      <div id="state-target"></div>
      <div id="device-target"></div>
      <div id="services-target"></div>
      <div id="workspace-target"></div>
    `;
    targets = {
      topbar: document.getElementById("topbar-target")!,
      activity: document.getElementById("activity-target")!,
      composer: document.getElementById("composer-target")!,
      resources: document.getElementById("resources-target")!,
      conversation: document.getElementById("conversation")!,
      state: document.getElementById("state-target")!,
      device: document.getElementById("device-target")!,
      services: document.getElementById("services-target")!,
      workspace: document.getElementById("workspace-target")!,
    };
    window.clearSession = vi.fn();
    window.clearSessionAndMemory = vi.fn();
    window.cancelCurrentRun = vi.fn();
    window.cancelPendingSteer = vi.fn();
    window.markStopRunPointer = vi.fn();
    window.sendMessage = vi.fn();
    window.toggleRealtimeVoiceMute = vi.fn();
    window.toggleRealtimeVoiceSpeaker = vi.fn();
  });

  it("renders all migrated surfaces from one provider", () => {
    render(
      <Provider store={agentWebStore}>
        <App targets={targets} />
      </Provider>,
    );

    expect(targets.topbar.querySelector(".topbar")).not.toBeNull();
    expect(targets.activity.querySelector("#loading")).not.toBeNull();
    expect(targets.composer.querySelector("#input")).not.toBeNull();
  });
});
