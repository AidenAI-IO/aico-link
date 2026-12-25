import type { Store } from "jotai/vanilla/store";
import { createConversationFeed } from "../conversation/feed";
import {
  conversationAtom,
  conversationLiveAtom,
  conversationPrependAtom,
  openToolMessagesAtom,
  expandedToolEntriesAtom,
} from "../conversation/store";
import { galleryAtom, activeStateAtom } from "../conversation/overlays";
import { clearDraftsAtom } from "../composer/attachments";
import { composerViewAtom } from "../composer/view";
import { createVoiceRuntime } from "../voice/controller";
import { proactiveFeedAtom } from "../feed/model";
import { createChatRuntime } from "./chat";
import {
  connectedAtom,
  conversationPagingAtom,
  runtimeActionsAtom,
  type RuntimeActions,
} from "./state";

// One application lifetime owns transport resources. React views consume atoms
// and invoke typed actions; no protocol service reads or mutates UI state in DOM.
export function createApplication(store: Store) {
  let started = false;
  let disposed = false;
  let semantic: EventSource | null = null;
  let fallback: ReturnType<typeof setInterval> | undefined;
  let fillFrame = 0;
  let chat: ReturnType<typeof createChatRuntime>;
  const feed = createConversationFeed({
    current: () => store.get(conversationAtom),
    beforeRender: (older) => {
      store.set(conversationPrependAtom, older);
      return undefined;
    },
    render: (messages, live) => {
      if (disposed) return;
      if (!messages.length) {
        store.set(openToolMessagesAtom, new Set());
        store.set(expandedToolEntriesAtom, new Set());
        store.set(galleryAtom, null);
        store.set(activeStateAtom, "");
      }
      store.set(conversationLiveAtom, live);
      store.set(conversationAtom, messages);
      for (const message of messages) chat?.received(message);
      cancelAnimationFrame(fillFrame);
      fillFrame = requestAnimationFrame(fillOlder);
    },
    status: (connected) => {
      if (!disposed) store.set(connectedAtom, connected);
    },
  });
  const voice = createVoiceRuntime(store);
  chat = createChatRuntime(store, { load: feed.load, clear: feed.reset });
  const actions: RuntimeActions = {
    async send(keyboard = false) {
      const view = store.get(composerViewAtom);
      if (view.disabled) return;
      if (view.mode === "voice" || view.mode === "end") {
        if (keyboard) return;
        return view.mode === "voice" ? voice.startVoice() : voice.endVoice();
      }
      return chat.send();
    },
    stopRun: chat.stopRun,
    cancelSteer: chat.cancelSteer,
    clear: chat.clear,
    startVoice: voice.startVoice,
    endVoice: voice.endVoice,
    toggleMute: voice.toggleMute,
    toggleSpeaker: voice.toggleSpeaker,
  };
  store.set(runtimeActionsAtom, actions);
  store.set(conversationPagingAtom, {
    loadOlder: feed.loadOlder,
    hasOlder: feed.hasOlder,
  });
  function fillOlder() {
    if (disposed || document.hidden || !feed.hasOlder()) return;
    const element = document.getElementById("conversation");
    if (element && element.scrollHeight <= element.clientHeight + 110)
      void feed.loadOlder();
  }
  const visible = () => {
    if (!document.hidden) {
      void feed.load();
      chat.refresh();
      voice.refresh();
      fillOlder();
    }
  };
  return {
    actions,
    start() {
      if (started || disposed) return;
      started = true;
      void feed.load();
      chat.start();
      voice.start();
      semantic = new EventSource("/api/events?version=2&since=latest");
      semantic.onopen = () => {
        if (!disposed) store.get(proactiveFeedAtom).refresh();
      };
      semantic.onmessage = (message) => {
        if (disposed) return;
        try {
          const event = JSON.parse(message.data) as {
            kind?: string;
            type?: string;
          };
          if (!event || typeof event !== "object") return;
          voice.event(event);
          if (event.kind === "feed.updated" || event.type === "resync_required")
            store.get(proactiveFeedAtom).refresh();
          if (
            ["run.terminal", "response.terminal", "session.closed"].includes(
              event.kind || "",
            ) ||
            event.type === "resync_required"
          ) {
            chat.refresh();
            void feed.load();
          }
        } catch {
          /* Ignore malformed events; HTTP polling recovers state. */
        }
      };
      document.addEventListener("visibilitychange", visible);
      fallback = setInterval(() => {
        if (!document.hidden) void feed.load();
      }, 2000);
    },
    dispose() {
      if (disposed) return;
      disposed = true;
      clearInterval(fallback);
      cancelAnimationFrame(fillFrame);
      document.removeEventListener("visibilitychange", visible);
      feed.stop();
      semantic?.close();
      chat.dispose();
      voice.dispose();
      store.set(clearDraftsAtom);
      store.set(runtimeActionsAtom, null);
      store.set(conversationPagingAtom, null);
    },
  };
}
