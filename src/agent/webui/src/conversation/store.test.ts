import { createStore } from "jotai/vanilla";
import { describe, expect, it } from "vitest";
import { conversationAtom, dispatchConversationAtom } from "./store";
import {
  groupConversationItems,
  messageIdentity,
  toolGroupEntries,
} from "./projection";

describe("conversation state", () => {
  it("keeps completed tool prose separate from the next streamed response and deduplicates history", () => {
    const store = createStore();
    const draft = {
      type: "assistant",
      request_id: "run",
      content: "Searching",
    };
    store.set(dispatchConversationAtom, { type: "live", message: draft });
    // Transports append to their own draft objects; published state is a snapshot.
    draft.content += " the web";
    expect(store.get(conversationAtom)[0].content).toBe("Searching");
    store.set(dispatchConversationAtom, { type: "live", message: draft });
    expect(store.get(conversationAtom)).toHaveLength(1);

    const call = {
      type: "tool_call",
      request_id: "run",
      tool_name: "search",
      tool_input: "{}",
      content: draft.content,
    };
    store.set(dispatchConversationAtom, {
      type: "history",
      messages: [call, call],
    });
    store.set(dispatchConversationAtom, {
      type: "live",
      message: { ...draft, content: "Found a result" },
    });
    const messages = store.get(conversationAtom);
    expect(messages.map((message) => message.content)).toEqual([
      "Searching the web",
      "Searching the web",
      "Found a result",
    ]);
    expect(messageIdentity(messages[0])).not.toBe(messageIdentity(messages[2]));
  });

  it("pairs repeated tool calls in arrival order and leaves user-turn context outside the tool group", () => {
    const messages = [
      { type: "tool_call", tool_name: "search", request_id: "first" },
      { type: "tool_call", tool_name: "search", request_id: "second" },
      { type: "tool_result", tool_name: "search", content: "first result" },
      { type: "state", content: "screen" },
      { type: "user", content: "next task" },
    ];
    const groups = groupConversationItems(messages);
    expect(groups.map((item) => item.type)).toEqual([
      "tools",
      "message",
      "message",
    ]);
    const entries = toolGroupEntries(messages.slice(0, 3));
    expect(entries[0]).toMatchObject({
      call: { request_id: "first" },
      result: { content: "first result" },
    });
    expect(entries[1]).toMatchObject({
      call: { request_id: "second" },
      result: null,
    });
  });

  it("moves final replies behind tool output and clears both live and historical state", () => {
    const store = createStore();
    const draft = { type: "assistant", request_id: "run", content: "partial" };
    store.set(dispatchConversationAtom, { type: "live", message: draft });
    store.set(dispatchConversationAtom, {
      type: "live",
      message: { type: "tool_call", tool_name: "weather" },
    });
    store.set(dispatchConversationAtom, {
      type: "final",
      message: { ...draft, content: "done" },
    });
    expect(store.get(conversationAtom).map((message) => message.type)).toEqual([
      "tool_call",
      "assistant",
    ]);
    store.set(dispatchConversationAtom, { type: "history", messages: [] });
    expect(store.get(conversationAtom)).toEqual([]);
  });
});
