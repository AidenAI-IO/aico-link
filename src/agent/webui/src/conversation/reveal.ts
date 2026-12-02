export interface TextTarget {
  textContent: string | null;
}
interface RevealField {
  node: TextTarget | null;
  characters: string[];
  visibleCount: number;
  credit: number;
  rate: number;
  text: string;
  segmentedLength: number;
}
interface RevealEntry {
  content: RevealField;
  reasoning: RevealField;
}
interface RevealOptions<T> {
  requestFrame?: (callback: FrameRequestCallback) => number;
  cancelFrame?: (id: number) => void;
  now?: () => number;
  immediate?: () => boolean;
  beforeFrame?: () => T;
  afterFrame?: (context: T | undefined) => void;
  onIdle?: () => void;
}
// Reveal received text independently of the complete conversation projection.
export function createStreamingTextReveal<T = unknown>(
  options: RevealOptions<T> = {},
) {
  options = options || {};
  const requestFrame =
    options.requestFrame || ((callback) => requestAnimationFrame(callback));
  const cancelFrame = options.cancelFrame || ((id) => cancelAnimationFrame(id));
  const now = options.now || (() => performance.now());
  const immediate = options.immediate || (() => false);
  const segmenter =
    typeof Intl !== "undefined" && Intl.Segmenter
      ? new Intl.Segmenter(undefined, { granularity: "grapheme" })
      : null;
  const entries = new Map<string, RevealEntry>();
  const normalRate = 70;
  const catchUpSeconds = 0.8;
  let frameId: number | null = null;
  let frameToken = 0;
  let lastFrameAt = 0;
  let pending = false;

  function characters(text: string) {
    // A transport chunk can end between the two UTF-16 surrogate units.
    // Wait for the next bind before exposing that unfinished code point.
    const last = text.charCodeAt(text.length - 1);
    if (last >= 0xd800 && last <= 0xdbff) text = text.slice(0, -1);
    return segmenter
      ? Array.from(segmenter.segment(text), (part) => part.segment)
      : Array.from(text);
  }

  function fieldPending(field: RevealField) {
    return field.node && field.visibleCount < field.characters.length;
  }

  function anyPending() {
    for (const entry of entries.values()) {
      if (fieldPending(entry.content) || fieldPending(entry.reasoning))
        return true;
    }
    return false;
  }

  function visibleText(field: RevealField) {
    return field.characters.slice(0, field.visibleCount).join("");
  }

  function writeFields(fields: RevealField[]) {
    const updates = fields.filter(
      (field) => field.node && field.node.textContent !== visibleText(field),
    );
    if (!updates.length) return;
    const context = options.beforeFrame ? options.beforeFrame() : undefined;
    updates.forEach((field) => {
      field.node!.textContent = visibleText(field);
    });
    if (options.afterFrame) options.afterFrame(context);
  }

  function synchronize() {
    const wasPending = pending;
    pending = anyPending();
    if (pending && frameId === null) {
      if (!wasPending) lastFrameAt = now();
      const token = ++frameToken;
      frameId = requestFrame(function () {
        if (token !== frameToken) return;
        tick();
      });
    } else if (!pending && frameId !== null) {
      cancelFrame(frameId);
      frameId = null;
      frameToken++;
    }
    if (wasPending && !pending && options.onIdle) options.onIdle();
  }

  function tick() {
    frameId = null;
    const timestamp = now();
    const elapsedSeconds =
      Math.max(0, Math.min(timestamp - lastFrameAt, 100)) / 1000;
    lastFrameAt = timestamp;
    const showImmediately = immediate();
    const changed: RevealField[] = [];
    entries.forEach(function (entry) {
      [entry.content, entry.reasoning].forEach(function (field) {
        if (!fieldPending(field)) return;
        field.credit += elapsedSeconds * field.rate;
        const count = showImmediately
          ? field.characters.length
          : Math.floor(field.credit);
        if (count === 0) return;
        field.visibleCount = Math.min(
          field.characters.length,
          field.visibleCount + count,
        );
        field.credit -= count;
        if (!fieldPending(field)) {
          field.credit = 0;
          field.rate = normalRate;
        }
        changed.push(field);
      });
    });
    writeFields(changed);
    synchronize();
  }

  function bindField(
    previous: RevealField | undefined,
    node: TextTarget | undefined,
    text: string | undefined,
    showImmediately: boolean,
  ): RevealField {
    const nextText = String(text || "");
    let parts: string[];
    let visibleCount = 0;
    if (previous && nextText === previous.text) {
      parts = previous.characters;
      visibleCount = previous.visibleCount;
    } else if (previous && nextText.startsWith(previous.text)) {
      // Recheck the final grapheme: a combining mark, emoji ZWJ sequence,
      // or split surrogate can extend it at the transport chunk boundary.
      const stable = Math.max(0, previous.characters.length - 1);
      const last = previous.characters[stable] || "";
      const boundary = previous.segmentedLength - last.length;
      const suffix = characters(nextText.slice(boundary));
      parts = previous.characters;
      parts.length = stable;
      for (const part of suffix) parts.push(part);
      visibleCount = Math.min(previous.visibleCount, stable);
      if (previous.visibleCount > stable && suffix[0] === last) visibleCount++;
    } else {
      parts = characters(nextText);
      // Final output can correct an already visible streamed prefix.
      while (
        previous &&
        visibleCount < previous.visibleCount &&
        visibleCount < parts.length &&
        previous.characters[visibleCount] === parts[visibleCount]
      )
        visibleCount++;
    }
    if (showImmediately) visibleCount = parts.length;
    const remaining = parts.length - visibleCount;
    return {
      node: node || null,
      characters: parts,
      visibleCount,
      text: nextText,
      segmentedLength:
        nextText.length -
        (/^[\uD800-\uDBFF]$/.test(nextText.slice(-1)) ? 1 : 0),
      credit: remaining && previous ? previous.credit : 0,
      // Keep the faster rate through a burst so its last characters do
      // not decelerate into several extra seconds of playback.
      rate: remaining
        ? Math.max(
            normalRate,
            previous ? previous.rate : 0,
            remaining / catchUpSeconds,
          )
        : normalRate,
    };
  }

  function bind(
    key: string,
    nodes: { content?: TextTarget; reasoning?: TextTarget } = {},
    text: { content?: string; reasoning?: string } = {},
  ) {
    if (!key) return;
    nodes = nodes || {};
    text = text || {};
    if (!nodes.content && !nodes.reasoning) {
      remove(key);
      return;
    }
    const previous = entries.get(key);
    const showImmediately = immediate();
    const entry = {
      content: bindField(
        previous?.content,
        nodes.content,
        text.content,
        showImmediately,
      ),
      reasoning: bindField(
        previous?.reasoning,
        nodes.reasoning,
        text.reasoning,
        showImmediately,
      ),
    };
    entries.set(key, entry);
    writeFields([entry.content, entry.reasoning]);
    synchronize();
  }

  function remove(key: string) {
    entries.delete(key);
    synchronize();
  }

  function rekey(previousKey: string, nextKey: string) {
    if (previousKey === nextKey || !entries.has(previousKey)) return;
    entries.set(nextKey, entries.get(previousKey)!);
    entries.delete(previousKey);
  }

  function clear() {
    entries.clear();
    synchronize();
  }

  function flush() {
    const fields: RevealField[] = [];
    entries.forEach(function (entry) {
      [entry.content, entry.reasoning].forEach(function (field) {
        field.visibleCount = field.characters.length;
        field.credit = 0;
        field.rate = normalRate;
        fields.push(field);
      });
    });
    writeFields(fields);
    synchronize();
  }

  return {
    bind,
    has: (key: string) => entries.has(key),
    hasPending: () => pending,
    rekey,
    remove,
    clear,
    flush,
  };
}
