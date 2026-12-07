export interface ChatEvent {
  type?: string;
  error?: string;
  message?: {
    id?: string;
    type?: string;
    request_id?: string;
    content?: string;
    timestamp?: string;
  };
}

// The request stream owns delivery and errors. Displayed records come only
// from the raw conversation feed, so completion never replaces the view.
export async function consumeChatStream(
  response: Response,
  signal: AbortSignal,
  receive: (event: ChatEvent) => void,
) {
  let done = false;
  function event(value: ChatEvent) {
    if (value.type === "error") throw new Error(value.error || "Agent error");
    receive(value);
    done ||= value.type === "done";
  }
  function parse(line: string) {
    if (!line.trim()) return;
    const value = JSON.parse(line);
    if (
      value &&
      typeof value === "object" &&
      !value.type &&
      ("response" in value || "history" in value)
    )
      done = true;
    else event(value as ChatEvent);
  }
  if (!response.body) {
    const text = await response.text();
    signal.throwIfAborted();
    let payload: unknown;
    try {
      payload = JSON.parse(text);
    } catch {
      /* NDJSON fallback. */
    }
    if (
      payload &&
      typeof payload === "object" &&
      ("response" in payload || "history" in payload)
    )
      return;
    for (const line of text.split("\n")) parse(line);
  } else {
    const reader = response.body.getReader();
    const abort = () => {
      void reader.cancel();
    };
    signal.addEventListener("abort", abort, { once: true });
    const decoder = new TextDecoder();
    let buffer = "";
    try {
      signal.throwIfAborted();
      while (true) {
        const chunk = await reader.read();
        signal.throwIfAborted();
        if (chunk.done) break;
        buffer += decoder.decode(chunk.value, { stream: true });
        const lines = buffer.split("\n");
        buffer = lines.pop() || "";
        for (const line of lines) parse(line);
      }
      buffer += decoder.decode();
      parse(buffer);
    } finally {
      signal.removeEventListener("abort", abort);
      await reader.cancel();
      reader.releaseLock();
    }
  }
  if (!done) throw new Error("Chat stream ended before done event.");
}
