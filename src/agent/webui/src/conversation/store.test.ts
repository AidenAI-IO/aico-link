import { describe, expect, it } from "vitest";
import { groupConversationItems, toolGroupEntries } from "./projection";

describe("conversation grouping", () => {
  it("finishes an interrupted turn's tool in its original group", () => {
    const call = { type: "tool_call", request_id: "old", tool_call_id: "a" };
    const speech = { type: "user", content: "Can you hear me?" };
    const next = { ...call, request_id: "new" };
    const result = { ...call, type: "tool_result", content: "done" };
    const groups = groupConversationItems([call, speech, next, result]);
    expect(groups).toMatchObject([
      { type: "tools", messages: [call, result] },
      { type: "message", message: speech },
      { type: "tools", messages: [next] },
    ]);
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
});

describe("tool invocation correlation", () => {
  it("pairs same-name calls by invocation and request IDs when results finish in reverse order", () => {
    const entries = toolGroupEntries([
      {
        id: "a",
        type: "tool_call",
        request_id: "run",
        tool_call_id: "a",
        tool_name: "search",
        tool_input: "first",
      },
      {
        id: "b",
        type: "tool_call",
        request_id: "run",
        tool_call_id: "b",
        tool_name: "search",
        tool_input: "second",
      },
      {
        id: "foreign",
        type: "tool_result",
        request_id: "other",
        tool_call_id: "a",
        tool_name: "search",
        content: "unrelated",
      },
      {
        id: "br",
        type: "tool_result",
        request_id: "run",
        tool_call_id: "b",
        tool_name: "search",
        content: "second result",
      },
      {
        id: "ar",
        type: "tool_result",
        request_id: "run",
        tool_call_id: "a",
        tool_name: "search",
        content: "first result",
      },
    ]);
    expect(entries[0]).toMatchObject({
      call: { tool_input: "first" },
      result: { content: "first result" },
    });
    expect(entries[1]).toMatchObject({
      call: { tool_input: "second" },
      result: { content: "second result" },
    });
    expect(entries[2]).toMatchObject({
      call: null,
      result: { content: "unrelated" },
    });
  });
});
