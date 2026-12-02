import type { Store } from "jotai/vanilla/store";
import {
  composerAtom,
  menuOpenAtom,
  runtimeAtom,
  type ComposerSnapshot,
  type RuntimeSnapshot,
} from "./state";

declare global {
  interface Window {
    AicoWebUIState: {
      getRuntime(): RuntimeSnapshot;
      getComposer(): ComposerSnapshot;
      setRuntime(patch: Partial<RuntimeSnapshot>): void;
      closeMenu(): void;
    };
    clearSession(): void;
    clearSessionAndMemory(): void;
    closeTopbarMenu(): void;
  }
}

export function installLegacyBridge(store: Store): () => void {
  const bridge: Window["AicoWebUIState"] = {
    getRuntime: () => store.get(runtimeAtom),
    getComposer: () => store.get(composerAtom),
    setRuntime: (patch) =>
      store.set(runtimeAtom, { ...store.get(runtimeAtom), ...patch }),
    closeMenu: () => store.set(menuOpenAtom, false),
  };
  Object.defineProperty(window, "AicoWebUIState", {
    configurable: false,
    enumerable: false,
    value: bridge,
    writable: false,
  });
  document.documentElement.dataset.webUiState = "ready";
  window.closeTopbarMenu = () => store.set(menuOpenAtom, false);

  const syncDOMState = () => {
    const loading = document.getElementById("loading");
    const voice = document.getElementById("voiceStage");
    const runtime = {
      ...store.get(runtimeAtom),
      busy: Boolean(loading?.classList.contains("active")),
      steerPending: Boolean(
        document.getElementById("pendingSteer") &&
        !document.getElementById("pendingSteer")?.classList.contains("hidden"),
      ),
      voiceActive: Boolean(voice && !voice.classList.contains("hidden")),
    };
    const input = document.getElementById(
      "input",
    ) as HTMLTextAreaElement | null;
    const composer = {
      attachmentCount:
        document.getElementById("draftAttachments")?.children.length ?? 0,
      draft: input?.value ?? "",
      hint: document.getElementById("composerHint")?.textContent ?? "",
      mode: document.getElementById("sendBtn")?.dataset.mode ?? "send",
    };
    const previousRuntime = store.get(runtimeAtom);
    if (
      runtime.busy !== previousRuntime.busy ||
      runtime.connected !== previousRuntime.connected ||
      runtime.steerPending !== previousRuntime.steerPending ||
      runtime.voiceActive !== previousRuntime.voiceActive
    ) {
      store.set(runtimeAtom, runtime);
    }
    const previousComposer = store.get(composerAtom);
    if (JSON.stringify(composer) !== JSON.stringify(previousComposer)) {
      store.set(composerAtom, composer);
    }
  };
  const observer = new MutationObserver(syncDOMState);
  observer.observe(document.body, {
    attributes: true,
    childList: true,
    characterData: true,
    subtree: true,
  });
  const input = document.getElementById("input");
  input?.addEventListener("input", syncDOMState);
  syncDOMState();
  return () => {
    observer.disconnect();
    input?.removeEventListener("input", syncDOMState);
  };
}
