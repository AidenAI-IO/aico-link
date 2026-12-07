import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  createConversationFeed,
  mergeRawMessages,
  type ConversationPage,
  type RawMessage,
} from "./feed";
import { messageIdentity } from "./projection";
import type { ConversationMessage } from "./types";

class MockSource {
  static current: MockSource;
  onmessage: ((event: MessageEvent) => void) | null = null;
  onerror: (() => void) | null = null;
  closed = false;
  constructor(readonly url: string) {
    MockSource.current = this;
  }
  close() {
    this.closed = true;
  }
  send(value: unknown) {
    this.onmessage?.({ data: JSON.stringify(value) } as MessageEvent);
  }
}

function raw(
  id: string,
  revision: number,
  content: string,
  type = "assistant",
): RawMessage {
  return {
    id,
    revision,
    content,
    type,
    request_id: "run",
    timestamp: "2026-12-02T08:00:00Z",
  };
}

function page(
  messages: RawMessage[],
  revision: number,
  extra: Partial<ConversationPage> = {},
): ConversationPage {
  return { session_id: "session", start: 0, messages, revision, ...extra };
}
const response = (value: ConversationPage) =>
  ({ ok: true, json: async () => value }) as Response;

beforeEach(() => {
  vi.useFakeTimers();
  vi.stubGlobal("EventSource", MockSource);
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe("raw conversation feed", () => {
  it.each([false, true])(
    "keeps HTTP row order and newer live revisions when SSE arrives before recovery completes (already live: %s)",
    async (alreadyLive) => {
      const pending: Array<(value: Response) => void> = [];
      vi.stubGlobal(
        "fetch",
        vi.fn(() => new Promise<Response>((resolve) => pending.push(resolve))),
      );
      let messages: ConversationMessage[] = [];
      const feed = createConversationFeed({
        current: () => messages,
        render: (value) => {
          messages = value;
        },
        status: vi.fn(),
      });
      const initial = feed.load();
      pending[0](response(page([raw("user", 1, "question", "user")], 1)));
      await initial;
      const live = {
        session_id: "session",
        message: raw("tool", 4, "newer result", "tool_result"),
      };
      if (alreadyLive) MockSource.current.send(live);
      const refresh = feed.load();
      MockSource.current.send(live);
      pending[1](
        response(
          page(
            [
              raw("assistant", 2, "prose"),
              raw("tool", 3, "older result", "tool_result"),
            ],
            3,
            { changes: true },
          ),
        ),
      );
      await refresh;
      expect(messages.map((item) => item.id)).toEqual([
        "user",
        "assistant",
        "tool",
      ]);
      expect(messages[2].content).toBe("newer result");
      feed.stop();
    },
  );

  it("rejects an initial snapshot captured before SSE established a new session", async () => {
    const pending: Array<(value: Response) => void> = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(() => new Promise<Response>((resolve) => pending.push(resolve))),
    );
    let messages: ConversationMessage[] = [];
    const feed = createConversationFeed({
      current: () => messages,
      render: (value) => {
        messages = value;
      },
      status: vi.fn(),
    });
    const initial = feed.load();
    MockSource.current.send({ session_id: "new", revision: 0 });
    pending[0](response(page([raw("old", 1, "cleared")], 1)));
    await initial;
    expect(messages).toEqual([]);
    expect(pending).toHaveLength(2);
    pending[1](
      response(page([raw("new", 1, "fresh")], 1, { session_id: "new" })),
    );
    await vi.advanceTimersByTimeAsync(0);
    expect(messages.map((item) => item.content)).toEqual(["fresh"]);
    feed.stop();
  });

  it("coalesces older-page requests made during a refresh", async () => {
    const pending: Array<(value: Response) => void> = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(() => new Promise<Response>((resolve) => pending.push(resolve))),
    );
    let messages: ConversationMessage[] = [];
    const feed = createConversationFeed({
      current: () => messages,
      render: (value) => {
        messages = value;
      },
      status: vi.fn(),
    });
    const initial = feed.load();
    pending[0](response(page([raw("recent", 2, "recent")], 2, { start: 50 })));
    await initial;
    const refresh = feed.load();
    void feed.loadOlder();
    void feed.loadOlder();
    pending[1](response(page([], 2, { changes: true })));
    await refresh;
    expect(pending).toHaveLength(3);
    pending[2](response(page([raw("old", 1, "older")], 2)));
    await vi.advanceTimersByTimeAsync(0);
    expect(messages.map((item) => item.id)).toEqual(["old", "recent"]);
    expect(pending).toHaveLength(3);
    feed.stop();
  });

  it("preserves row identity, order and tool prose across streaming and final snapshots", () => {
    const user = raw("user:run", 1, "question", "user");
    const draft = raw("answer", 2, "par");
    const tool = raw("call", 3, "tool prose", "tool_call");
    const streamed = [user, draft, tool];
    const completed = mergeRawMessages(streamed, [
      raw("answer", 4, "partial answer"),
    ]);
    expect(completed.map(messageIdentity)).toEqual(
      streamed.map(messageIdentity),
    );
    expect(completed[1].content).toBe("partial answer");
    expect(completed[1].timestamp).toBe(draft.timestamp);
    const replayed = mergeRawMessages(completed, streamed);
    expect(replayed[1].content).toBe("partial answer");
    const transcript = {
      ...raw("voice-input", 5, "spoken question", "user"),
      before_id: "answer",
    };
    expect(
      mergeRawMessages(completed, [transcript]).map(messageIdentity),
    ).toEqual(["user:run", "voice-input", "answer", "call"]);
  });

  it("merges live updates received during the initial snapshot and uses the HTTP watermark for recovery", async () => {
    let finish!: (value: Response) => void;
    const fetch = vi.fn(
      (_url: string) =>
        new Promise<Response>((resolve) => {
          finish = resolve;
        }),
    );
    vi.stubGlobal("fetch", fetch);
    let messages: ConversationMessage[] = [];
    const feed = createConversationFeed({
      current: () => messages,
      render: (value) => {
        messages = value;
      },
      status: vi.fn(),
    });
    const initial = feed.load();
    messages = [raw("user:local", 0, "just sent", "user")];
    MockSource.current.send({
      session_id: "session",
      revision: 3,
      message: raw("answer", 3, "latest"),
    });
    finish(response(page([raw("answer", 2, "old")], 2)));
    await initial;
    expect(messages).toHaveLength(2);
    expect(messages[0].content).toBe("latest");
    expect(messages[1].content).toBe("just sent");
    const refresh = feed.load();
    expect(String(fetch.mock.calls[1][0])).toContain("since=2");
    finish(
      response(
        page(
          [
            raw("answer", 3, "latest"),
            raw("user:local", 4, "just sent", "user"),
          ],
          4,
          { changes: true },
        ),
      ),
    );
    await refresh;
    expect(messages).toHaveLength(2);
    expect(messages[1].revision).toBe(4);
    expect(
      fetch.mock.calls.every(([url]) =>
        String(url).startsWith("/api/conversation?"),
      ),
    ).toBe(true);
    feed.stop();
    expect(MockSource.current.closed).toBe(true);
  });

  it("drops a pre-clear snapshot even when it resolves after a new conversation", async () => {
    const pending: Array<(value: Response) => void> = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(() => new Promise<Response>((resolve) => pending.push(resolve))),
    );
    let messages: ConversationMessage[] = [];
    const feed = createConversationFeed({
      current: () => messages,
      render: (value) => {
        messages = value;
      },
      status: vi.fn(),
    });
    const initial = feed.load();
    pending[0](response(page([raw("old", 1, "old session")], 1)));
    await initial;
    const stale = feed.load();
    MockSource.current.send({ session_id: "new", revision: 0, reset: true });
    pending[2](response(page([], 0, { session_id: "new" })));
    await vi.advanceTimersByTimeAsync(0);
    pending[1](response(page([raw("old", 2, "late stale text")], 2)));
    await stale;
    expect(messages).toEqual([]);
    feed.stop();
  });

  it("recovers the gap when SSE connects after an in-flight snapshot was taken", async () => {
    const pending: Array<(value: Response) => void> = [];
    const fetch = vi.fn(
      () => new Promise<Response>((resolve) => pending.push(resolve)),
    );
    vi.stubGlobal("fetch", fetch);
    let messages: ConversationMessage[] = [];
    const feed = createConversationFeed({
      current: () => messages,
      render: (value) => {
        messages = value;
      },
      status: vi.fn(),
    });
    const initial = feed.load();
    MockSource.current.send({ session_id: "session", revision: 3 });
    pending[0](response(page([raw("answer", 2, "old")], 2)));
    await initial;
    expect(fetch).toHaveBeenCalledTimes(2);
    pending[1](
      response(
        page([raw("answer", 3, "missed before connection")], 3, {
          changes: true,
        }),
      ),
    );
    await vi.advanceTimersByTimeAsync(0);
    expect(messages[0].content).toBe("missed before connection");
    feed.stop();
  });

  it("retries a failed snapshot while SSE remains connected and preserves only the latest pending text", async () => {
    let messages: ConversationMessage[] = [];
    const fetch = vi
      .fn()
      .mockRejectedValueOnce(new Error("network"))
      .mockResolvedValue(
        response(page([raw("answer", 1, "old")], 1, { start: 50 })),
      );
    vi.stubGlobal("fetch", fetch);
    const beforeRender = vi.fn();
    const feed = createConversationFeed({
      beforeRender,
      current: () => messages,
      render: (value) => {
        messages = value;
      },
      status: vi.fn(),
    });
    await feed.load();
    MockSource.current.send({
      session_id: "session",
      message: raw("answer", 2, "partial"),
    });
    MockSource.current.send({
      session_id: "session",
      message: raw("answer", 3, "latest"),
    });
    await vi.advanceTimersByTimeAsync(2000);
    expect(fetch).toHaveBeenCalledTimes(2);
    expect(messages).toHaveLength(1);
    expect(messages[0].content).toBe("latest");
    expect(feed.hasOlder()).toBe(true);
    fetch.mockResolvedValueOnce(response(page([raw("older", 1, "oldest")], 1)));
    await feed.loadOlder();
    expect(String(fetch.mock.calls[2][0])).toContain("before_id=answer");
    expect(messages.map((item) => item.content)).toEqual(["oldest", "latest"]);
    expect(feed.hasOlder()).toBe(false);
    expect(beforeRender).toHaveBeenLastCalledWith(true);
    MockSource.current.send({
      session_id: "session",
      message: raw("appended", 5, "new message"),
    });
    expect(beforeRender).toHaveBeenLastCalledWith(false);
    feed.stop();
    await vi.advanceTimersByTimeAsync(5000);
    expect(fetch).toHaveBeenCalledTimes(3);
  });
});
