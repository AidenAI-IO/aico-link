import type { ConversationItem, ConversationMessage, ToolEntry } from "./types";

function normalizeType(type?: string) {
  return type || "assistant";
}

function contextMarkerType(message: ConversationMessage) {
  return message.type === "notice" || message.role === "notice"
    ? "notice"
    : "state";
}

export function messageIdentity(message: ConversationMessage = {}): string {
  if (message.id) return message.id;
  const type = isContextMarkerMessage(message)
    ? contextMarkerType(message)
    : normalizeType(message.type);
  if (type === "assistant" && message.tool_text_key)
    return ["tool-text", message.tool_text_key].join("\u001f");
  const content = message.content || "";
  const requestId = message.request_id || "";
  if (requestId && (type === "tool_call" || type === "tool_result")) {
    return [
      "request",
      requestId,
      type,
      message.tool_name || "",
      message.tool_input || "",
      content,
      message.timestamp || "",
    ].join("\u001f");
  }
  if (
    requestId &&
    (type === "assistant" || type === "state" || type === "notice")
  )
    return ["request", requestId, type].join("\u001f");
  if (requestId && type === "user")
    return ["request", requestId, type, content].join("\u001f");
  const episodeId = message.episode_id || "";
  if (episodeId && type === "assistant")
    return ["episode", episodeId, type].join("\u001f");
  if (episodeId)
    return [
      "episode",
      episodeId,
      type,
      message.role || "",
      message.tool_name || "",
      message.tool_input || "",
      content,
      message.timestamp || "",
    ].join("\u001f");
  return ["local", type, content, message.timestamp || ""].join("\u001f");
}

export function isControlMessage(message: ConversationMessage): boolean {
  return message.type === "todo_closed";
}

export function isContextMarkerMessage(
  message: ConversationMessage = {},
): boolean {
  return (
    message.type === "state" ||
    message.type === "notice" ||
    message.role === "state" ||
    message.role === "notice"
  );
}

export function isToolMessage(message: ConversationMessage): boolean {
  return message.type === "tool_call" || message.type === "tool_result";
}

export function startsUserTurnContext(
  messages: ConversationMessage[],
  index: number,
): boolean {
  for (let at = index; at < messages.length; at++) {
    if (!isContextMarkerMessage(messages[at]))
      return messages[at].type === "user" || messages[at].type === "steer";
  }
  return false;
}

export function groupConversationItems(
  messages: ConversationMessage[],
): ConversationItem[] {
  const items: ConversationItem[] = [];
  const pending = new Map<string, ConversationMessage[]>();
  let group: Extract<ConversationItem, { type: "tools" }> | null = null;
  messages.forEach((message, index) => {
    // A voice turn can separate a running tool from its result. Keep the
    // original row without moving the intervening messages or changing the log.
    const invocation = message.tool_call_id
      ? JSON.stringify([message.request_id, message.tool_call_id])
      : undefined;
    if (invocation && message.type === "tool_result") {
      const original = pending.get(invocation);
      if (original) {
        original.push(message);
        pending.delete(invocation);
        return;
      }
    }
    if (
      isToolMessage(message) ||
      (group &&
        isContextMarkerMessage(message) &&
        contextMarkerType(message) === "state" &&
        !startsUserTurnContext(messages, index))
    ) {
      if (!group) {
        group = { type: "tools", key: messageIdentity(message), messages: [] };
        items.push(group);
      }
      group.messages.push(message);
      if (invocation && message.type === "tool_call")
        pending.set(invocation, group.messages);
    } else {
      group = null;
      items.push({ type: "message", message });
    }
  });
  return items;
}

export function toolGroupEntries(messages: ConversationMessage[]): ToolEntry[] {
  const entries: ToolEntry[] = [];
  for (const message of messages) {
    const type = normalizeType(message.type);
    if (type === "tool_result") {
      const name = message.tool_name || "";
      const entry = entries.find(
        (candidate): candidate is Extract<ToolEntry, { kind: "tool" }> =>
          candidate.kind === "tool" &&
          Boolean(candidate.call) &&
          !candidate.result &&
          (message.tool_call_id
            ? candidate.call?.tool_call_id === message.tool_call_id &&
              candidate.call?.request_id === message.request_id
            : !candidate.call?.tool_call_id &&
              (!name || candidate.call?.tool_name === name)),
      );
      if (entry) entry.result = message;
      else
        entries.push({
          kind: "tool",
          key: messageIdentity(message),
          call: null,
          result: message,
        });
    } else if (type === "tool_call") {
      entries.push({
        kind: "tool",
        key: messageIdentity(message),
        call: message,
        result: null,
      });
    } else {
      entries.push({ kind: "marker", key: messageIdentity(message), message });
    }
  }
  return entries;
}
