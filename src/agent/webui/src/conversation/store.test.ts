import { describe, expect, it } from "vitest";
import { groupConversationItems, toolGroupEntries } from "./projection";

describe("conversation grouping", () => {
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
