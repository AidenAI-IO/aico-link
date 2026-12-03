import { createStore, Provider } from "jotai";
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
} from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createApplication } from "./application";
import { createChatRuntime } from "./chat";
import { consumeChatStream } from "./stream";
import { chatStateAtom, draftTextAtom, failedSendAtom } from "./state";
import { conversationAtom } from "../conversation/store";
import type { RawMessage } from "../conversation/feed";
import { noticesAtom } from "../notifications";
import { Composer } from "../Composer";
import { draftsAtom, type DraftAttachment } from "../composer/attachments";
import { ActivityLayer } from "../ActivityLayer";
import { Conversation } from "../conversation/Conversation";

const disposers: Array<() => void> = [];
const flush = () => act(() => vi.advanceTimersByTimeAsync(0));
const json = (value: unknown, status = 200) =>
  new Response(JSON.stringify(value), {
    status,
    headers: { "Content-Type": "application/json" },
  });
beforeEach(() => {
  vi.useFakeTimers();
  vi.spyOn(document, "hidden", "get").mockReturnValue(false);
  vi.stubGlobal("matchMedia", () => ({
    matches: true,
    addEventListener() {},
    removeEventListener() {},
  }));
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      disconnect() {}
    },
  );
});
afterEach(() => {
  for (const dispose of disposers.splice(0)) dispose();
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe("typed request runtime", () => {
  it("does not let a late Stop response abort a new run after Clear", async () => {
    const signals: AbortSignal[] = [];
    let finishStop!: (response: Response) => void;
    vi.spyOn(window, "confirm").mockReturnValue(true);
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, options: RequestInit) => {
        if (url === "/api/chat") {
          signals.push(options.signal as AbortSignal);
          return new Response(new ReadableStream({ start() {} }));
        }
        if (url === "/api/chat/cancel")
          return new Promise<Response>((resolve) => {
            finishStop = resolve;
          });
        return json({ status: "ok" });
      }),
    );
    const store = createStore();
    const chat = createChatRuntime(store, {
      load: vi.fn().mockResolvedValue(undefined),
      clear: vi.fn(),
    });
    disposers.push(chat.dispose);
    store.set(draftTextAtom, "Run A");
    const first = chat.send();
    await vi.advanceTimersByTimeAsync(0);
    await chat.stopRun();
    const stopping = chat.stopRun();
    await chat.clear();
    await first;
    store.set(draftTextAtom, "Run B");
    const second = chat.send();
    await vi.advanceTimersByTimeAsync(0);
    const run = store.get(chatStateAtom).local;
    finishStop(json({ status: "canceled" }));
    await stopping;
    expect(signals[0].aborted).toBe(true);
    expect(signals[1].aborted).toBe(false);
    expect(store.get(chatStateAtom).local).toBe(run);
    chat.dispose();
    await second;
  });

  it("keeps an offline payload and reuses its ID to reconcile an accepted retry", async () => {
    const fetch = vi
      .fn()
      .mockRejectedValueOnce(new TypeError("Offline"))
      .mockResolvedValueOnce(json({ error: "request_already_accepted" }, 409));
    vi.stubGlobal("fetch", fetch);
    const store = createStore();
    store.set(draftTextAtom, "Question lost before headers");
    const chat = createChatRuntime(store, {
      load: vi.fn().mockResolvedValue(undefined),
      clear: vi.fn(),
    });
    disposers.push(chat.dispose);
    await chat.send();
    const failed = store.get(failedSendAtom)!;
    expect(failed.content).toBe("Question lost before headers");
    expect(store.get(draftTextAtom)).toBe(failed.content);
    store.set(conversationAtom, [
      {
        id: `user:${failed.id}`,
        revision: 1,
        type: "user",
        request_id: failed.id,
        content: failed.content,
      },
    ]);
    await chat.send();
    expect(fetch.mock.calls).toHaveLength(2);
    const ids = fetch.mock.calls.map(
      ([, options]) => JSON.parse(options.body).request_id,
    );
    expect(ids).toEqual([failed.id, failed.id]);
    expect(store.get(failedSendAtom)).toBeNull();
    expect(store.get(draftTextAtom)).toBe("");
    expect(store.get(conversationAtom)).toHaveLength(1);
    expect(store.get(conversationAtom)[0].revision).toBe(1);
  });

  it("keeps the local stream and Stop available when cancellation fails", async () => {
    let signal!: AbortSignal;
    let cancelCalls = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, options: RequestInit) => {
        if (url === "/api/chat") {
          signal = options.signal as AbortSignal;
          return new Response(new ReadableStream({ start() {} }));
        }
        cancelCalls++;
        return cancelCalls === 1
          ? new Response("Unavailable", { status: 503 })
          : json({ status: "canceled" });
      }),
    );
    const store = createStore();
    store.set(draftTextAtom, "Question");
    const chat = createChatRuntime(store, {
      load: vi.fn().mockResolvedValue(undefined),
      clear: vi.fn(),
    });
    disposers.push(chat.dispose);
    const sending = chat.send();
    await vi.advanceTimersByTimeAsync(0);
    const run = store.get(chatStateAtom).local;
    await chat.stopRun();
    await chat.stopRun();
    expect(signal.aborted).toBe(false);
    expect(store.get(chatStateAtom).local).toBe(run);
    await chat.stopRun();
    await chat.stopRun();
    await sending;
    expect(signal.aborted).toBe(true);
    expect(store.get(chatStateAtom).local).toBeNull();
  });

  it("retains an external run after a failed Stop and expires the confirmation at its displayed deadline", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response("Unavailable", { status: 503 })),
    );
    const store = createStore();
    store.set(chatStateAtom, (state) => ({
      ...state,
      external: { id: "run", startedAt: 1, steerable: true },
    }));
    const chat = createChatRuntime(store, {
      load: vi.fn().mockResolvedValue(undefined),
      clear: vi.fn(),
    });
    disposers.push(chat.dispose);
    await chat.stopRun();
    await vi.advanceTimersByTimeAsync(3000);
    expect(store.get(chatStateAtom).armedUntil).toBe(0);
    await chat.stopRun();
    await chat.stopRun();
    expect(store.get(chatStateAtom).external?.id).toBe("run");
  });

  it("serializes steering with cancellation so a failed rollback cannot overwrite newer input", async () => {
    let finish!: (response: Response) => void;
    const fetch = vi.fn(
      () =>
        new Promise<Response>((resolve) => {
          finish = resolve;
        }),
    );
    vi.stubGlobal("fetch", fetch);
    const store = createStore();
    const previous = { id: "old", request_id: "run", content: "Steer A" };
    store.set(chatStateAtom, (state) => ({
      ...state,
      external: { id: "run", startedAt: 1, steerable: true },
      pending: previous,
    }));
    const chat = createChatRuntime(store, {
      load: vi.fn().mockResolvedValue(undefined),
      clear: vi.fn(),
    });
    disposers.push(chat.dispose);
    const cancelling = chat.cancelSteer();
    store.set(draftTextAtom, "Steer B");
    await chat.send();
    expect(fetch).toHaveBeenCalledTimes(1);
    finish(new Response("Unavailable", { status: 503 }));
    await cancelling;
    expect(store.get(chatStateAtom).pending).toBe(previous);
    expect(store.get(draftTextAtom)).toBe("Steer B");
  });

  it.each([false, true])(
    "recovers a rejected draft without overwriting newer input (new draft: %s)",
    async (newDraft) => {
      let reject!: (response: Response) => void;
      vi.stubGlobal(
        "fetch",
        vi.fn(
          () =>
            new Promise<Response>((resolve) => {
              reject = resolve;
            }),
        ),
      );
      const store = createStore();
      const drafts: DraftAttachment[] = [
        {
          kind: "file",
          id: 1,
          size: 10,
          name: "report.txt",
          path: "/share/report.txt",
          mime_type: "text/plain",
        },
      ];
      store.set(draftTextAtom, "Rejected question");
      store.set(draftsAtom, drafts);
      const chat = createChatRuntime(store, {
        load: vi.fn().mockResolvedValue(undefined),
        clear: vi.fn(),
      });
      disposers.push(chat.dispose);
      const sending = chat.send();
      if (newDraft) store.set(draftTextAtom, "New question");
      reject(new Response("Agent unavailable", { status: 503 }));
      await sending;
      expect(store.get(draftTextAtom)).toBe(
        newDraft ? "New question" : "Rejected question",
      );
      expect(store.get(draftsAtom)).toEqual(newDraft ? [] : drafts);
      expect(store.get(conversationAtom)).toEqual([]);
      if (newDraft) {
        render(
          <Provider store={store}>
            <Composer />
          </Provider>,
        );
        expect(
          screen
            .getByRole("button", { name: "Restore failed message" })
            .hasAttribute("disabled"),
        ).toBe(true);
        act(() => {
          store.set(draftTextAtom, "");
          store.set(draftsAtom, []);
        });
        fireEvent.click(
          screen.getByRole("button", { name: "Restore failed message" }),
        );
        expect(store.get(draftTextAtom)).toBe("Rejected question");
        expect(store.get(draftsAtom)).toEqual(drafts);
      }
    },
  );
  it("keeps raw message elements through send, streaming, completion and HTTP recovery without reading model context", async () => {
    const sources = new Map<string, Source>();
    class Source {
      onmessage: ((event: MessageEvent) => void) | null = null;
      onerror: (() => void) | null = null;
      close = vi.fn();
      constructor(url: string) {
        sources.set(url, this);
      }
      emit(value: unknown) {
        this.onmessage?.({ data: JSON.stringify(value) } as MessageEvent);
      }
    }
    vi.stubGlobal("EventSource", Source);
    let messages: RawMessage[] = [];
    let revision = 0;
    let requestId = "";
    let stream: ReadableStreamDefaultController<Uint8Array> | undefined;
    const fetch = vi.fn(async (url: string, options?: RequestInit) => {
      if (url.startsWith("/api/conversation?"))
        return json({ session_id: "raw", revision, start: 0, messages });
      if (url === "/api/chat") {
        requestId = JSON.parse(String(options?.body)).request_id;
        return new Response(
          new ReadableStream<Uint8Array>({
            start(controller) {
              stream = controller;
            },
          }),
        );
      }
      if (url.startsWith("/api/history"))
        throw new Error("Model context must not render the conversation");
      return json({ status: "idle", available: false, state: "idle" });
    });
    vi.stubGlobal("fetch", fetch);
    const store = createStore();
    const app = createApplication(store);
    disposers.push(app.dispose);
    render(
      <Provider store={store}>
        <div className="workspace-content">
          <section id="conversation">
            <Conversation />
          </section>
          <ActivityLayer />
          <Composer />
        </div>
      </Provider>,
    );
    app.start();
    await flush();
    fireEvent.change(screen.getByPlaceholderText("Message Aico"), {
      target: { value: "Question" },
    });
    let sending!: Promise<void>;
    await act(async () => {
      sending = app.actions.send();
      await vi.advanceTimersByTimeAsync(0);
    });
    const user = screen.getByText("Question").closest("article");
    expect(store.get(chatStateAtom).local?.id).toBe(requestId);
    messages = [
      {
        id: `user:${requestId}`,
        revision: ++revision,
        type: "user",
        request_id: requestId,
        content: "Question",
      },
    ];
    act(() =>
      sources
        .get("/api/conversation/events")!
        .emit({ session_id: "raw", revision, message: messages[0] }),
    );
    expect(screen.getByText("Question").closest("article")).toBe(user);
    const reply: RawMessage = {
      id: "reply",
      revision: ++revision,
      type: "assistant",
      request_id: requestId,
      content: "Received answer",
      status: "streaming",
    };
    messages.push(reply);
    act(() =>
      sources
        .get("/api/conversation/events")!
        .emit({ session_id: "raw", revision, message: reply }),
    );
    const row = screen.getByText("Received answer").closest("article");
    messages = [messages[0], { ...reply, status: "", revision: ++revision }];
    act(() =>
      sources
        .get("/api/conversation/events")!
        .emit({ session_id: "raw", revision, message: messages[1] }),
    );
    messages = [
      messages[0],
      {
        ...messages[1],
        content: "Received answer · recovered over HTTP",
        revision: ++revision,
      },
    ];
    const encoded = new TextEncoder().encode(
      '{"type":"done","response":"Rewritten model context"}\n',
    );
    await act(async () => {
      stream!.enqueue(encoded);
      stream!.close();
      await sending;
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(
      screen
        .getByText("Received answer · recovered over HTTP")
        .closest("article"),
    ).toBe(row);
    expect(screen.queryByText("Rewritten model context")).toBeNull();
    expect(store.get(chatStateAtom).local).toBeNull();
    expect(
      fetch.mock.calls.some(([url]) => url.startsWith("/api/history")),
    ).toBe(false);
    app.dispose();
    expect(
      [...sources.values()].every(
        (source) => source.close.mock.calls.length === 1,
      ),
    ).toBe(true);
  });

  it("requires two stop activations and targets the selected run", async () => {
    const fetch = vi.fn(async (_url: string, _options?: RequestInit) =>
      json({ status: "canceled" }),
    );
    vi.stubGlobal("fetch", fetch);
    const store = createStore();
    store.set(chatStateAtom, (state) => ({
      ...state,
      external: { id: "active", startedAt: Date.now(), steerable: true },
    }));
    const chat = createChatRuntime(store, {
      load: vi.fn().mockResolvedValue(undefined),
      clear: vi.fn(),
    });
    disposers.push(chat.dispose);
    await chat.stopRun();
    expect(fetch).not.toHaveBeenCalled();
    await chat.stopRun();
    expect(fetch.mock.calls[0][0]).toBe("/api/chat/cancel");
    expect(JSON.parse(String(fetch.mock.calls[0][1]?.body))).toEqual({
      request_id: "active",
    });
    expect(store.get(chatStateAtom).external).toBeNull();
  });

  it("restores a rejected steer and does not render it as a user record before delivery", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response("The run is finishing", { status: 409 })),
    );
    const store = createStore();
    store.set(chatStateAtom, (state) => ({
      ...state,
      external: { id: "active", startedAt: Date.now(), steerable: true },
    }));
    store.set(draftTextAtom, "Follow up");
    const chat = createChatRuntime(store, {
      load: vi.fn().mockResolvedValue(undefined),
      clear: vi.fn(),
    });
    disposers.push(chat.dispose);
    await chat.send();
    expect(store.get(draftTextAtom)).toBe("Follow up");
    expect(store.get(chatStateAtom).pending).toBeNull();
    expect(store.get(conversationAtom)).toEqual([]);
    expect(store.get(noticesAtom)[0].text).toContain("run is finishing");
  });

  it("clears a stale run when the chat endpoint fails but the Live Activity endpoint reports idle", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) =>
        url === "/api/chat/active"
          ? new Response("unavailable", { status: 503 })
          : json({ status: "ok", live_activity: null }),
      ),
    );
    const store = createStore();
    store.set(chatStateAtom, (state) => ({
      ...state,
      external: { id: "old", startedAt: 1, steerable: true },
    }));
    const chat = createChatRuntime(store, {
      load: vi.fn().mockResolvedValue(undefined),
      clear: vi.fn(),
    });
    disposers.push(chat.dispose);
    chat.start();
    await vi.advanceTimersByTimeAsync(0);
    expect(store.get(chatStateAtom).external).toBeNull();
  });

  it("handles UTF-8 split across chunks, detects incomplete streams and accepts JSON completion", async () => {
    const bytes = new TextEncoder().encode(
      '{"type":"message","message":{"content":"中文"}}\n{"type":"done"}\n',
    );
    const events: string[] = [];
    const response = new Response(
      new ReadableStream({
        start(controller) {
          for (const byte of bytes) controller.enqueue(new Uint8Array([byte]));
          controller.close();
        },
      }),
    );
    await consumeChatStream(response, new AbortController().signal, (event) => {
      if (event.message?.content) events.push(event.message.content);
    });
    expect(events).toEqual(["中文"]);
    await expect(
      consumeChatStream(
        new Response('{"type":"message"}\n'),
        new AbortController().signal,
        () => {},
      ),
    ).rejects.toThrow("before done");
    await expect(
      consumeChatStream(
        json({ response: "" }),
        new AbortController().signal,
        () => {},
      ),
    ).resolves.toBeUndefined();
  });
});
