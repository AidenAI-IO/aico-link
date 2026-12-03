import type { Store } from "jotai/vanilla/store";
import { HTTPError, requestJSON } from "../api/client";
import { startPolling } from "../api/polling";
import {
  attachmentPayload,
  clearDraftsAtom,
  draftsAtom,
  type DraftAttachment,
} from "../composer/attachments";
import {
  conversationAtom,
  conversationLiveAtom,
  conversationPrependAtom,
} from "../conversation/store";
import type { ConversationMessage } from "../conversation/types";
import { notifyAtom } from "../notifications";
import { menuOpenAtom } from "../state";
import {
  activeRunAtom,
  chatStateAtom,
  draftTextAtom,
  steerableRunAtom,
  type ActiveRun,
  type PendingSteer,
  type ChatState,
  failedSendAtom,
} from "./state";
import { consumeChatStream } from "./stream";

interface ChatCallbacks {
  load(): Promise<void>;
  clear(): void;
}
export function createChatRuntime(store: Store, callbacks: ChatCallbacks) {
  let disposed = false;
  let epoch = 0;
  let requestController: AbortController | null = null;
  let armedRequest = "";
  let armTimer: ReturnType<typeof setTimeout> | undefined;
  let poll: ReturnType<typeof startPolling> | null = null;
  const operations = new Set<AbortController>();
  const update = (patch: Partial<ChatState>) =>
    store.set(chatStateAtom, (state) => ({ ...state, ...patch }));
  const notify = (prefix: string, error: unknown) => {
    if (!disposed)
      store.set(
        notifyAtom,
        `${prefix}: ${error instanceof Error ? error.message : error}`,
      );
  };
  const id = () =>
    crypto.randomUUID?.() ||
    `web-${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}`;
  function disarm() {
    clearTimeout(armTimer);
    armedRequest = "";
    update({ armedUntil: 0 });
  }
  async function post<T>(
    url: string,
    body?: unknown,
    keepalive = false,
  ): Promise<T> {
    const controller = new AbortController();
    if (!keepalive) operations.add(controller);
    const timeout = setTimeout(() => controller.abort(), 10000);
    try {
      return await requestJSON<T>(url, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: body === undefined ? undefined : JSON.stringify(body),
        signal: controller.signal,
        keepalive,
      });
    } finally {
      clearTimeout(timeout);
      operations.delete(controller);
    }
  }
  async function readActive(signal: AbortSignal) {
    const started = epoch;
    if (store.get(chatStateAtom).local)
      return { run: undefined, pending: null, started };
    let run: ActiveRun | null | undefined;
    let pending: PendingSteer | null = null;
    try {
      const data = await requestJSON<{
        status?: string;
        request_id?: string;
        elapsed_ms?: number;
        steerable?: boolean;
        steer?: PendingSteer;
      }>("/api/chat/active", { signal });
      run =
        data.status === "running" && data.request_id
          ? {
              id: data.request_id,
              startedAt: Date.now() - Math.max(0, Number(data.elapsed_ms) || 0),
              steerable: data.steerable === true,
            }
          : null;
      if (run?.steerable) pending = data.steer || null;
    } catch {
      run = undefined;
    }
    if (!run) {
      try {
        const data = await requestJSON<{
          status?: string;
          live_activity?: {
            status?: string;
            request_id?: string;
            started_at?: string;
          };
        }>("/api/live-activity/current", { signal });
        const activity = data.live_activity;
        const active =
          data.status === "ok" &&
          activity &&
          (activity.status === "needs_app" ||
            (run === undefined && activity.status === "running"));
        if (active && activity.request_id) {
          const time = Date.parse(activity.started_at || "");
          run = {
            id: activity.request_id,
            startedAt: Number.isFinite(time)
              ? Math.min(time, Date.now())
              : Date.now(),
            steerable: false,
          };
        } else run = null;
      } catch {
        /* Keep the last state if neither endpoint could be read. */
      }
    }
    return { run, pending, started };
  }
  function refresh() {
    poll?.refresh();
  }
  function start() {
    if (poll || disposed) return;
    poll = startPolling({
      interval: 2000,
      timeout: 11000,
      read: readActive,
      sample: ({ run, pending, started }) => {
        const state = store.get(chatStateAtom);
        if (
          started !== epoch ||
          state.local ||
          state.submitting ||
          state.cancellingSteer ||
          state.clearing ||
          state.stopping ||
          run === undefined
        )
          return;
        if (run?.id !== state.external?.id) disarm();
        update({
          external:
            run && state.external?.id === run.id
              ? { ...run, startedAt: state.external.startedAt }
              : run,
          pending,
        });
      },
      failed() {},
    });
  }
  function received(message: ConversationMessage) {
    const pending = store.get(chatStateAtom).pending;
    if (message.type !== "user" || !pending) return;
    if (
      message.id === `user:${message.request_id}` ||
      Date.parse(message.timestamp || "") < Date.parse(pending.timestamp || "")
    )
      return;
    if (
      message.request_id &&
      pending.request_id &&
      message.request_id !== pending.request_id
    )
      return;
    update({ pending: null });
  }
  async function steer() {
    const run = store.get(steerableRunAtom);
    const state = store.get(chatStateAtom);
    const text = store.get(draftTextAtom).trim();
    if (!run || state.submitting || state.cancellingSteer || !text) return;
    if (store.get(draftsAtom).length) {
      store.set(
        notifyAtom,
        "Attachments can be sent after the current run finishes.",
        "info",
      );
      return;
    }
    epoch++;
    const pending: PendingSteer = {
      id: `local-${id()}`,
      request_id: run.id,
      content: text,
      timestamp: new Date().toISOString(),
    };
    update({ pending, submitting: true });
    store.set(draftTextAtom, "");
    const restore = () => {
      const active = store.get(steerableRunAtom);
      if ((!active || active.id === run.id) && !store.get(draftTextAtom).trim())
        store.set(draftTextAtom, text);
      if (store.get(chatStateAtom).pending === pending)
        update({ pending: null });
    };
    try {
      const data = await post<{ steer?: PendingSteer }>("/api/chat/steer", {
        request_id: run.id,
        message: text,
      });
      if (
        !disposed &&
        store.get(chatStateAtom).pending === pending &&
        data.steer
      )
        update({ pending: data.steer });
    } catch (error) {
      if (!disposed) {
        restore();
        if (error instanceof HTTPError && error.status === 409)
          store.set(
            notifyAtom,
            "The run is finishing. Send this after it ends.",
            "info",
          );
        else notify("Steer failed", error);
      }
    } finally {
      epoch++;
      if (!disposed) {
        update({ submitting: false });
        refresh();
      }
    }
  }
  async function send() {
    const state = store.get(chatStateAtom);
    if (state.clearing || state.stopping || disposed) return;
    if (store.get(steerableRunAtom)) return steer();
    if (store.get(activeRunAtom)) return;
    const text = store.get(draftTextAtom).trim();
    const drafts = store.get(draftsAtom);
    const attachments = attachmentPayload(drafts);
    if (!text && !attachments.length) return;
    const failed = store.get(failedSendAtom);
    const samePayload =
      failed?.content === text &&
      JSON.stringify(attachmentPayload(failed.attachments)) ===
        JSON.stringify(attachments);
    const run: ActiveRun = {
      id: samePayload ? failed.id : id(),
      startedAt: Date.now(),
      steerable: true,
    };
    const controller = new AbortController();
    requestController = controller;
    epoch++;
    disarm();
    update({ local: run, external: null, pending: null });
    store.set(draftTextAtom, "");
    store.set(clearDraftsAtom);
    store.set(conversationPrependAtom, false);
    store.set(conversationLiveAtom, true);
    store.set(conversationAtom, (messages) =>
      messages.some((message) => message.id === `user:${run.id}`)
        ? messages
        : [
            ...messages,
            {
              id: `user:${run.id}`,
              revision: 0,
              type: "user",
              request_id: run.id,
              content: text,
              attachments: drafts.map((item) => ({ ...item })),
              timestamp: new Date().toISOString(),
            },
          ],
    );
    let accepted = false;
    try {
      const response = await fetch("/api/chat", {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          Accept: "application/x-ndjson",
          "X-Aico-Stream": "ndjson",
          "Idempotency-Key": run.id,
        },
        signal: controller.signal,
        body: JSON.stringify({
          message: text,
          attachments,
          request_id: run.id,
        }),
      });
      if (!response.ok) {
        const error = await response.text();
        let code = "";
        try {
          code = JSON.parse(error).error;
        } catch {
          /* Plain error. */
        }
        if (response.status === 409 && code === "request_already_accepted") {
          accepted = true;
          if (samePayload) store.set(failedSendAtom, null);
          return;
        }
        throw new Error(error || "Request failed");
      }
      accepted = true;
      if (samePayload) store.set(failedSendAtom, null);
      await consumeChatStream(response, controller.signal, (event) => {
        if (event.type === "message" && event.message) received(event.message);
      });
    } catch (error) {
      if (!controller.signal.aborted && !store.get(chatStateAtom).clearing)
        notify("Message failed", error);
      if (
        !accepted &&
        !disposed &&
        !controller.signal.aborted &&
        !store.get(chatStateAtom).clearing
      ) {
        store.set(failedSendAtom, {
          id: run.id,
          content: text,
          attachments: drafts as DraftAttachment[],
        });
        if (!store.get(draftTextAtom).trim() && !store.get(draftsAtom).length) {
          store.set(draftTextAtom, text);
          store.set(draftsAtom, drafts);
        }
        store.set(conversationAtom, (messages) =>
          messages.filter(
            (message) =>
              message.id !== `user:${run.id}` || message.revision !== 0,
          ),
        );
      }
    } finally {
      if (requestController === controller) requestController = null;
      if (!disposed && store.get(chatStateAtom).local?.id === run.id) {
        update({ local: null, pending: null });
        disarm();
      }
      if (!disposed) {
        void callbacks.load();
        refresh();
      }
    }
  }
  async function stopRun() {
    const run = store.get(activeRunAtom);
    if (!run || disposed || store.get(chatStateAtom).stopping) return;
    if (
      Date.now() >= store.get(chatStateAtom).armedUntil ||
      armedRequest !== run.id
    ) {
      armedRequest = run.id;
      update({ armedUntil: Date.now() + 3000 });
      clearTimeout(armTimer);
      armTimer = setTimeout(disarm, 3000);
      return;
    }
    disarm();
    epoch++;
    update({ stopping: true });
    const controller = requestController;
    let stopped = false;
    try {
      await post("/api/chat/cancel", { request_id: run.id }, true);
      stopped = true;
      controller?.abort();
      if (!disposed && store.get(activeRunAtom)?.id === run.id)
        update({ pending: null });
    } catch (error) {
      notify("Stop failed", error);
    } finally {
      epoch++;
      if (!disposed) {
        if (stopped && store.get(chatStateAtom).external?.id === run.id)
          update({ external: null });
        const current = store.get(activeRunAtom);
        if (!current || current.id === run.id) update({ stopping: false });
        refresh();
      }
    }
  }
  async function cancelSteer() {
    const run = store.get(steerableRunAtom);
    const previous = store.get(chatStateAtom).pending;
    if (
      !run ||
      !previous ||
      store.get(chatStateAtom).cancellingSteer ||
      store.get(chatStateAtom).submitting ||
      store.get(chatStateAtom).stopping ||
      disposed
    )
      return;
    epoch++;
    update({ cancellingSteer: true, pending: null });
    try {
      const data = await post<{ status?: string }>("/api/chat/steer/cancel", {
        request_id: run.id,
      });
      if (!disposed && data.status !== "canceled")
        store.set(notifyAtom, "The steer was already delivered.", "info");
    } catch (error) {
      notify("Cancel failed", error);
      if (!disposed && store.get(steerableRunAtom)?.id === run.id)
        update({ pending: previous });
    } finally {
      epoch++;
      if (!disposed) {
        update({ cancellingSteer: false });
        refresh();
      }
    }
  }
  async function clear(memory = false) {
    store.set(menuOpenAtom, false);
    if (store.get(chatStateAtom).clearing || disposed) return;
    const prompt = memory
      ? "Stop any running agent, clear the current session, and permanently delete ALL memory, including long-term memories and the user profile?"
      : "Stop any running agent and clear the current conversation?";
    if (!window.confirm(prompt)) return;
    epoch++;
    update({ clearing: true });
    try {
      await post(memory ? "/api/clear-all" : "/api/clear");
      if (disposed) return;
      requestController?.abort();
      disarm();
      store.set(clearDraftsAtom);
      store.set(failedSendAtom, null);
      callbacks.clear();
      update({ local: null, external: null, pending: null, stopping: false });
      await callbacks.load();
    } catch (error) {
      notify("Clear failed", error);
    } finally {
      epoch++;
      if (!disposed) {
        update({ clearing: false });
        refresh();
      }
    }
  }
  return {
    start,
    refresh,
    send,
    stopRun,
    cancelSteer,
    clear,
    received,
    dispose() {
      disposed = true;
      poll?.();
      poll = null;
      requestController?.abort();
      for (const operation of operations) operation.abort();
      operations.clear();
      clearTimeout(armTimer);
      update({
        local: null,
        external: null,
        pending: null,
        submitting: false,
        cancellingSteer: false,
        stopping: false,
        clearing: false,
        armedUntil: 0,
      });
    },
  };
}
