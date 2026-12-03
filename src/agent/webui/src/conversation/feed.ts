import type { ConversationMessage } from "./types";

export interface RawMessage extends ConversationMessage {
  id: string;
  revision: number;
  before_id?: string;
}

export interface ConversationPage {
  session_id: string;
  revision: number;
  start: number;
  messages: RawMessage[];
  changes?: boolean;
  reset?: boolean;
}

interface FeedCallbacks {
  current(): ConversationMessage[];
  render(messages: ConversationMessage[], live: boolean): void;
  status(connected: boolean): void;
  beforeRender?(older: boolean): (() => void) | undefined;
}

// Applying a stream update and reading a completed history row follow exactly
// the same merge path. Neither operation re-keys or re-appends a finalized row.
export function mergeRawMessages(
  current: ConversationMessage[],
  incoming: RawMessage[],
): ConversationMessage[] {
  const result = current.slice();
  for (const message of incoming) {
    const index = result.findIndex((item) => item.id === message.id);
    if (index >= 0) {
      const previous = result[index];
      if (
        typeof previous.revision === "number" &&
        previous.revision >= message.revision
      )
        continue;
      result[index] = message;
    } else {
      const before = message.before_id
        ? result.findIndex((item) => item.id === message.before_id)
        : -1;
      if (before < 0) result.push(message);
      else result.splice(before, 0, message);
    }
  }
  return result;
}

export function createConversationFeed(callbacks: FeedCallbacks) {
  let session = "";
  let stopped = false;
  // Only HTTP snapshots advance this watermark. SSE delivery is best-effort;
  // a reconnect must fetch updates even if later notifications were received.
  let revision = 0;
  let recoveryRevision = 0;
  let start = 0;
  let beforeID = "";
  let initialized = false;
  let generation = 0;
  let source: EventSource | null = null;
  let request: Promise<void> | null = null;
  let controller: AbortController | null = null;
  let retry: ReturnType<typeof setTimeout> | undefined;
  let pending = new Map<string, RawMessage>();

  function reset(nextSession: string) {
    generation++;
    controller?.abort();
    clearTimeout(retry);
    request = null;
    session = nextSession;
    revision = 0;
    recoveryRevision = 0;
    start = 0;
    beforeID = "";
    initialized = false;
    pending = new Map();
    callbacks.render([], false);
  }

  function connect() {
    if (source) return;
    source = new EventSource("/api/conversation/events");
    source.onmessage = (event) => {
      if (stopped) return;
      let update: {
        session_id: string;
        revision?: number;
        message?: RawMessage;
        reset?: boolean;
      };
      try {
        update = JSON.parse(event.data);
      } catch {
        return;
      }
      if (session && session !== update.session_id) reset(update.session_id);
      if (!session) session = update.session_id;
      if (update.message) {
        if (initialized) {
          callbacks.beforeRender?.(false);
          callbacks.render(
            mergeRawMessages(callbacks.current(), [update.message]),
            true,
          );
        } else pending.set(update.message.id, update.message);
      } else {
        if (update.reset) reset(update.session_id);
        recoveryRevision = Math.max(recoveryRevision, update.revision ?? 0);
        void load();
      }
      callbacks.status(true);
    };
    source.onerror = () => callbacks.status(false);
  }

  async function read(older: boolean) {
    const started = generation;
    const abort = new AbortController();
    controller = abort;
    const timeout = setTimeout(() => abort.abort(), 10000);
    let received = false;
    const params = new URLSearchParams({ limit: older ? "50" : "200" });
    if (session) params.set("session_id", session);
    if (older) params.set("before_id", beforeID);
    else if (initialized) params.set("since", String(revision));
    else params.set("limit", "50");
    try {
      const response = await fetch(`/api/conversation?${params}`, {
        cache: "no-store",
        signal: abort.signal,
      });
      if (!response.ok) throw new Error("Conversation request failed");
      const page: ConversationPage = await response.json();
      if (started !== generation || abort.signal.aborted) return;
      if (!Array.isArray(page.messages) || !page.session_id)
        throw new Error("Invalid conversation page");
      const sameSession = session === page.session_id;
      const full = !page.changes && !older;
      let messages: ConversationMessage[];
      if (!sameSession || page.reset || full) {
        // Keep unacknowledged local input as well as newer live rows while a
        // same-session snapshot is in flight. A session reset discards both.
        const live =
          !page.reset && (sameSession || !session)
            ? callbacks
                .current()
                .filter(
                  (item): item is RawMessage =>
                    typeof item.revision === "number" &&
                    (item.revision === 0 || item.revision > page.revision) &&
                    typeof item.id === "string",
                )
            : [];
        messages = mergeRawMessages(page.messages, live);
      } else if (older) {
        messages = mergeRawMessages(
          page.messages,
          callbacks.current() as RawMessage[],
        );
      } else {
        messages = mergeRawMessages(callbacks.current(), page.messages);
      }
      messages = mergeRawMessages(messages, [...pending.values()]);
      pending.clear();
      session = page.session_id;
      if (!older || !sameSession || page.reset) revision = page.revision;
      if (!page.changes) {
        start = page.start;
        beforeID = page.messages[0]?.id ?? "";
      }
      initialized = true;
      received = true;
      const afterRender = callbacks.beforeRender?.(
        older && sameSession && !page.reset,
      );
      callbacks.render(messages, !full && sameSession);
      afterRender?.();
      callbacks.status(true);
      clearTimeout(retry);
    } catch {
      if (started === generation) {
        callbacks.status(false);
        clearTimeout(retry);
        retry = setTimeout(() => void load(), 2000);
      }
    } finally {
      clearTimeout(timeout);
      if (started === generation) {
        controller = null;
        request = null;
        // The SSE subscription may have connected after this HTTP snapshot
        // was taken. Recover that gap even when its watermark arrived during
        // the in-flight request, without retrying failed fetches in a loop.
        if (received && recoveryRevision > revision) void load();
      }
    }
  }

  function load(): Promise<void> {
    if (stopped) return Promise.resolve();
    connect();
    if (request) return request;
    request = read(false);
    return request;
  }

  function loadOlder(): Promise<void> {
    if (stopped) return Promise.resolve();
    if (!initialized || start <= 0 || request)
      return request ?? Promise.resolve();
    request = read(true);
    return request;
  }

  return {
    load,
    loadOlder,
    hasOlder: () => initialized && start > 0,
    reset: () => reset(""),
    stop() {
      stopped = true;
      generation++;
      controller?.abort();
      clearTimeout(retry);
      source?.close();
      source = null;
    },
  };
}
