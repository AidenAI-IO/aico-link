import { createStore } from "jotai/vanilla";
import { afterEach, describe, expect, it } from "vitest";
import { installLegacyBridge } from "./legacy";
import { composerAtom, runtimeAtom } from "./state";
import { conversationAtom } from "./conversation/store";

afterEach(() => {
  document.body.replaceChildren();
  Reflect.deleteProperty(window, "projectedMessages");
  Reflect.deleteProperty(window, "AicoWebUIState");
});

describe("protocol bridge", () => {
  it("connects actual input and explicit protocol state changes to Jotai and detaches on cleanup", () => {
    document.body.innerHTML =
      '<textarea id="input"></textarea><div id="loading"></div><div id="pendingSteer" class="hidden"></div><section id="voiceStage" class="hidden"></section><div id="draftAttachments"></div><div id="composerHint"></div><button id="sendBtn" data-mode="send"></button>';
    const store = createStore();
    const cleanup = installLegacyBridge(store);
    const input = document.querySelector("textarea")!;
    input.value = "draft";
    input.dispatchEvent(new Event("input"));
    expect(store.get(composerAtom).draft).toBe("draft");
    window.setComposerHint("Voice is unavailable", true, true);
    expect(window.AicoWebUIState.getComposer().hint).toBe(
      "Voice is unavailable",
    );
    window.resetComposerHint();
    expect(window.AicoWebUIState.getComposer().hint).toBe("");

    document.getElementById("loading")!.classList.add("active");
    document.getElementById("pendingSteer")!.classList.remove("hidden");
    window.AicoWebUIState.syncUI();
    expect(store.get(runtimeAtom)).toMatchObject({
      busy: true,
      steerPending: true,
    });
    const snapshot = store.get(runtimeAtom);
    window.AicoWebUIState.syncUI();
    expect(store.get(runtimeAtom)).toBe(snapshot);

    Reflect.set(window, "projectedMessages", [
      { type: "user", content: "legacy update" },
    ]);
    expect(store.get(conversationAtom)[0].content).toBe("legacy update");
    window.AicoWebUIState.dispatchConversation({
      type: "history",
      messages: [],
    });
    expect(Reflect.get(window, "projectedMessages")).toEqual([]);
    cleanup();
    input.value = "detached";
    input.dispatchEvent(new Event("input"));
    expect(store.get(composerAtom).draft).toBe("draft");
  });
});
