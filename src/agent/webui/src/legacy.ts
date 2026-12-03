import type { Store } from "jotai/vanilla/store";
import { bytes } from "./resources/model";
import { createConversationFeed } from "./conversation/feed";
import { galleryAtom } from "./conversation/overlays";
import { notifyAtom } from "./notifications";
import {
  mediaURL,
  sharedURL,
  attachmentSource,
  type ConversationImage,
} from "./conversation/presentation";
import type { MessageAttachment } from "./conversation/types";
import {
  draftsAtom,
  uploadPendingAtom,
  composerHintAtom,
  clearDraftsAtom,
  attachmentPayload,
  type DraftAttachment,
} from "./composer/attachments";
import {
  conversationAtom,
  conversationLiveAtom,
  conversationPrependAtom,
  openToolMessagesAtom,
  expandedToolEntriesAtom,
  dispatchConversationAtom,
} from "./conversation/store";
import type {
  ConversationAction,
  ConversationMessage,
} from "./conversation/types";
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
      getConversation(): ConversationMessage[];
      dispatchConversation(action: ConversationAction): ConversationMessage[];
      setRuntime(patch: Partial<RuntimeSnapshot>): void;
      closeMenu(): void;
      syncUI(): void;
      formatBytes(value: number): string;
      rawConversation: true;
      reactConversation: true;
      replaceConversation(messages: ConversationMessage[], live: boolean): void;
      openImages(images: ConversationImage[], index: number): void;
      loadConversation(): Promise<void>;
      loadOlderConversation(): Promise<void>;
      hasOlderConversation(): boolean;
    };
    clearSession(): void;
    clearSessionAndMemory(): void;
    closeTopbarMenu(): void;
    renderRawConversation(messages: ConversationMessage[], live: boolean): void;
    showToast(
      text: string,
      options?: { kind?: "error" | "info"; sticky?: boolean },
    ): void;
    showErrorToast(prefix: string, error: unknown): void;
    draftAttachments: DraftAttachment[];
    fileUploadPending: boolean;
    cloneAttachmentsForTransport(
      items: DraftAttachment[],
    ): ReturnType<typeof attachmentPayload>;
    cloneAttachmentsForMessage(items: DraftAttachment[]): MessageAttachment[];
    clearDraftAttachments(): void;
    setComposerHint(text: string, error?: boolean, sticky?: boolean): void;
    resetComposerHint(): void;
    safeSharedURL(value?: string): string;
    isSharedFileURL(value: string): boolean;
    attachmentDataURL(item: MessageAttachment): string;
    setComposerState(busy: boolean): void;
  }
}

export function installLegacyBridge(store: Store): () => void {
  Object.defineProperty(window, "draftAttachments", {
    configurable: true,
    get: () => store.get(draftsAtom),
    set: (items: DraftAttachment[]) => {
      store.set(draftsAtom, items);
    },
  });
  Object.defineProperty(window, "fileUploadPending", {
    configurable: true,
    get: () => store.get(uploadPendingAtom),
    set: (pending: boolean) => {
      store.set(uploadPendingAtom, pending);
    },
  });
  window.cloneAttachmentsForTransport = attachmentPayload;
  window.cloneAttachmentsForMessage = (items) =>
    items.map((item) => ({ ...item }));
  window.clearDraftAttachments = () => store.set(clearDraftsAtom);
  window.setComposerHint = (text, error = false, sticky = false) =>
    store.set(composerHintAtom, { text, error, sticky });
  window.resetComposerHint = () => store.set(composerHintAtom, { text: "" });
  window.safeSharedURL = sharedURL;
  window.isSharedFileURL = (value) =>
    Boolean(sharedURL(value) && !sharedURL(value).endsWith("/"));
  window.attachmentDataURL = attachmentSource;
  window.showToast = (text, options) =>
    store.set(notifyAtom, text, options?.kind, options?.sticky);
  window.showErrorToast = (prefix, error) =>
    window.showToast(
      `${prefix ? prefix + ": " : ""}${error instanceof Error ? error.message : String(error || "")}`,
    );
  const feed = createConversationFeed({
    current: () => store.get(conversationAtom),
    render: (messages, live) => window.renderRawConversation(messages, live),
    status: (connected) =>
      store.set(runtimeAtom, { ...store.get(runtimeAtom), connected }),
    beforeRender: (older) => {
      store.set(conversationPrependAtom, older);
      return undefined;
    },
  });
  const bridge: Window["AicoWebUIState"] = {
    getRuntime: () => store.get(runtimeAtom),
    getComposer: () => ({
      ...store.get(composerAtom),
      attachmentCount: store.get(draftsAtom).length,
      hint: store.get(composerHintAtom).text,
    }),
    getConversation: () => store.get(conversationAtom),
    dispatchConversation: (action) =>
      store.set(dispatchConversationAtom, action),
    setRuntime: (patch) =>
      store.set(runtimeAtom, { ...store.get(runtimeAtom), ...patch }),
    closeMenu: () => store.set(menuOpenAtom, false),
    syncUI: () => syncDOMState(),
    formatBytes: bytes,
    rawConversation: true,
    reactConversation: true,
    replaceConversation: (messages, live) => {
      if (!messages.length) {
        store.set(openToolMessagesAtom, new Set());
        store.set(expandedToolEntriesAtom, new Set());
        store.set(galleryAtom, null);
      }
      store.set(conversationLiveAtom, live);
      store.set(conversationAtom, messages);
    },
    openImages: (images, index) => {
      const selected = images[index];
      const safe = images.filter((image) => mediaURL(image.src));
      if (safe.length)
        store.set(galleryAtom, {
          images: safe,
          index: Math.max(0, safe.indexOf(selected)),
        });
    },
    loadConversation: feed.load,
    loadOlderConversation: feed.loadOlder,
    hasOlderConversation: feed.hasOlder,
  };
  Object.defineProperty(window, "AicoWebUIState", {
    configurable: true,
    enumerable: false,
    value: bridge,
    writable: false,
  });
  document.documentElement.dataset.webUiState = "ready";
  // The remaining protocol scripts use this legacy global. Its accessor makes
  // Jotai the source of truth for every history, delta, clear and transcript.
  Object.defineProperty(window, "projectedMessages", {
    configurable: true,
    get: () => store.get(conversationAtom),
    set: (messages: ConversationMessage[]) => {
      store.set(conversationPrependAtom, false);
      store.set(conversationLiveAtom, true);
      store.set(conversationAtom, messages);
    },
  });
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
      attachmentCount: store.get(draftsAtom).length,
      draft: input?.value ?? "",
      hint: store.get(composerHintAtom).text,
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
  const input = document.getElementById("input");
  input?.addEventListener("input", syncDOMState);
  const refreshAttachments = () => {
    if (typeof window.setComposerState === "function")
      window.setComposerState(store.get(runtimeAtom).busy);
    syncDOMState();
  };
  const stopDrafts = store.sub(draftsAtom, refreshAttachments);
  const stopUploads = store.sub(uploadPendingAtom, refreshAttachments);
  syncDOMState();
  return () => {
    stopDrafts();
    stopUploads();
    store.set(clearDraftsAtom);
    feed.stop();
    input?.removeEventListener("input", syncDOMState);
  };
}
