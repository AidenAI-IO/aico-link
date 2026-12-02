import type { Store } from "jotai/vanilla/store";
import { menuOpenAtom, runtimeAtom, type RuntimeSnapshot } from "./state";

declare global {
  interface Window {
    AicoWebUIState: {
      getRuntime(): RuntimeSnapshot;
      setRuntime(patch: Partial<RuntimeSnapshot>): void;
      closeMenu(): void;
    };
    clearSession(): void;
    clearSessionAndMemory(): void;
    closeTopbarMenu(): void;
  }
}

export function installLegacyBridge(store: Store): () => void {
  window.AicoWebUIState = {
    getRuntime: () => store.get(runtimeAtom),
    setRuntime: (patch) =>
      store.set(runtimeAtom, { ...store.get(runtimeAtom), ...patch }),
    closeMenu: () => store.set(menuOpenAtom, false),
  };
  window.closeTopbarMenu = () => store.set(menuOpenAtom, false);

  const observer = new MutationObserver(() => {
    const loading = document.getElementById("loading");
    const voice = document.getElementById("voiceStage");
    store.set(runtimeAtom, {
      ...store.get(runtimeAtom),
      busy: Boolean(loading?.classList.contains("active")),
      voiceActive: Boolean(voice && !voice.classList.contains("hidden")),
    });
  });
  observer.observe(document.body, {
    attributes: true,
    attributeFilter: ["class"],
    subtree: true,
  });
  return () => observer.disconnect();
}
