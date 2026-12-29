import type { ConversationMessage, MessageAttachment } from "./types";
import { mdFencePattern } from "./markdown";
export interface SpeechSegment {
  speech: boolean;
  text: string;
  open?: boolean;
}
const speechTagPairs = [
  ["<tts>", "</tts>"],
  ["[tts]", "[/tts]"],
] as const;

export function splitSpeechText(
  text: string,
  streaming = true,
): SpeechSegment[] {
  const segments: SpeechSegment[] = [];
  let rest = String(text || "");
  while (rest) {
    const code = markdownCodeRanges(rest);
    let start = -1;
    let pair: readonly [string, string] | null = null;
    for (const candidate of speechTagPairs) {
      const index = indexOutsideCode(rest, candidate[0], 0, code);
      if (index >= 0 && (start < 0 || index < start)) {
        start = index;
        pair = candidate;
      }
    }
    if (start < 0 || !pair) {
      segments.push({
        speech: false,
        text: streaming
          ? trimPartialTag(
              rest,
              speechTagPairs.map((p) => p[0]),
            )
          : rest,
      });
      break;
    }
    if (start > 0) segments.push({ speech: false, text: rest.slice(0, start) });
    rest = rest.slice(start + pair[0].length);
    const end = indexOutsideCode(rest, pair[1], 0, markdownCodeRanges(rest));
    if (end < 0) {
      segments.push({
        speech: true,
        open: true,
        text: streaming ? trimPartialTag(rest, [pair[1]]) : rest,
      });
      break;
    }
    segments.push({ speech: true, text: rest.slice(0, end) });
    rest = rest.slice(end + pair[1].length);
  }
  return segments.filter((segment) => segment.speech || segment.text);
}

// [start, end) ranges of fenced code blocks and inline code spans, so a
// documented <tts> or a TOML [tts] section is not taken as speech markup.
// An unclosed fence runs to the end (it may still be streaming).
function markdownCodeRanges(text: string) {
  const ranges: [number, number][] = [];
  let active: {
    start: number;
    marker: string;
    length: number;
    quoteDepth: number;
  } | null = null;
  let offset = 0;
  const listIndents: number[] = [];
  let listQuoteDepth = 0;
  for (const line of text.split("\n")) {
    // Only normalize the structural view; offsets stay in the original text.
    let content = line.replace(/\r$/, "").replace(/\t/g, "    ");
    let quoteDepth = 0;
    let quote: RegExpMatchArray | null;
    while ((quote = content.match(/^ {0,3}> ?/))) {
      content = content.slice(quote[0].length);
      quoteDepth++;
    }
    if (quoteDepth !== listQuoteDepth) {
      listIndents.length = 0;
      listQuoteDepth = quoteDepth;
    }
    if (active && listIndents.length && !content.trim()) {
      // A blank line outside the item's following indentation ends the
      // containing list before Markdown parses its (possibly open) fence.
      let next = offset + line.length + 1;
      let following = text.slice(next).split("\n")[0] || "";
      while (!following.trim() && next < text.length) {
        next += following.length + 1;
        following = text.slice(next).split("\n")[0] || "";
      }
      following = following.replace(/\r$/, "").replace(/\t/g, "    ");
      let followingDepth = 0;
      let followingQuote: RegExpMatchArray | null;
      while ((followingQuote = following.match(/^ {0,3}> ?/))) {
        following = following.slice(followingQuote[0].length);
        followingDepth++;
      }
      if (
        followingDepth !== quoteDepth ||
        /^ */.exec(following)![0].length < listIndents[listIndents.length - 1]
      ) {
        ranges.push([active.start, offset]);
        active = null;
        listIndents.length = 0;
      }
    }
    if (!active) {
      const list = content.match(/^( *)([-*+]|\d{1,9}[.)])(?:[ \t]+(.*))?$/);
      if (list) {
        while (
          listIndents.length &&
          list[1].length < listIndents[listIndents.length - 1]
        )
          listIndents.pop();
        listIndents.push(list[1].length + list[2].length + 1);
        content = list[3] || "";
      } else {
        const spaces = /^ */.exec(content)![0].length;
        while (
          content.trim() &&
          listIndents.length &&
          spaces < listIndents[listIndents.length - 1]
        )
          listIndents.pop();
        if (listIndents.length)
          content = content.slice(listIndents[listIndents.length - 1]);
      }
    } else if (listIndents.length) {
      content = content.slice(
        Math.min(
          /^ */.exec(content)![0].length,
          listIndents[listIndents.length - 1],
        ),
      );
    }
    if (active && quoteDepth < active.quoteDepth) {
      ranges.push([active.start, offset]);
      active = null;
    }
    if (active) {
      if (
        quoteDepth === active.quoteDepth &&
        new RegExp(`^ {0,3}${active.marker}{${active.length},}[ \t]*$`).test(
          content,
        )
      ) {
        ranges.push([active.start, offset + line.length]);
        active = null;
      }
    } else {
      const fence = content.match(mdFencePattern);
      if (fence)
        active = {
          start: offset,
          marker: fence[1][0],
          length: fence[1].length,
          quoteDepth,
        };
    }
    offset += line.length + 1;
  }
  if (active) ranges.push([active.start, text.length]);
  let match: RegExpExecArray | null;
  const inline = /`+/g;
  while ((match = inline.exec(text))) {
    const start = match.index;
    const fenced = ranges.find(([from, end]) => start >= from && start < end);
    if (fenced) {
      inline.lastIndex = fenced[1];
      continue;
    }
    const run = match[0];
    let close: RegExpExecArray | null;
    let end = -1;
    while ((close = inline.exec(text))) {
      const fenced = ranges.find(
        ([from, end]) => close!.index >= from && close!.index < end,
      );
      if (fenced) {
        inline.lastIndex = fenced[1];
        continue;
      }
      if (close[0].length === run.length) {
        end = close.index + run.length;
        break;
      }
    }
    if (end < 0) {
      inline.lastIndex = start + run.length;
      continue;
    }
    if (!ranges.some((range) => start >= range[0] && start < range[1])) {
      ranges.push([start, end]);
    }
  }
  return ranges;
}

function indexOutsideCode(
  text: string,
  tag: string,
  from: number,
  ranges: [number, number][],
) {
  const pattern = new RegExp(tag.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"), "ig");
  pattern.lastIndex = from;
  let match: RegExpExecArray | null;
  while ((match = pattern.exec(text))) {
    const index = match.index;
    if (!ranges.some((range) => index >= range[0] && index < range[1]))
      return index;
  }
  return -1;
}

function trimPartialTag(text: string, tags: string[]) {
  const lower = text.toLowerCase();
  const code = markdownCodeRanges(text);
  for (let length = Math.min(text.length, 6); length > 0; length--) {
    const suffix = lower.slice(-length);
    if (tags.some((tag) => tag.length > length && tag.indexOf(suffix) === 0)) {
      if (
        code.some(
          ([start, end]) =>
            text.length - length >= start && text.length - length < end,
        )
      )
        return text;
      return text.slice(0, -length);
    }
  }
  return text;
}

export interface ConversationImage {
  src: string;
  caption: string;
  /** The web page a picture came from. */
  source?: string;
}
export interface Screenshot {
  data: string;
  format?: string;
  width?: number;
  height?: number;
  size?: number;
  action_output?: unknown;
}

export function isScreenshot(value: unknown): value is Screenshot {
  if (!value || typeof value !== "object") return false;
  const image = value as Record<string, unknown>;
  return (
    typeof image.data === "string" &&
    image.data.length > 0 &&
    Boolean(
      ["jpeg", "jpg", "png"].includes(String(image.format)) ||
      image.width ||
      image.height ||
      image.size,
    )
  );
}

export function screenshot(message: ConversationMessage): Screenshot | null {
  try {
    const value: unknown = JSON.parse(message.content || "");
    return isScreenshot(value) ? value : null;
  } catch {
    return null;
  }
}

export function redactPayload(value: unknown): unknown {
  if (Array.isArray(value)) return value.map(redactPayload);
  if (!value || typeof value !== "object") return value;
  const result = Object.fromEntries(
    Object.entries(value).map(([key, item]) => [key, redactPayload(item)]),
  );
  if (isScreenshot(value))
    result.data = `[base64 screenshot omitted: ${Number.isFinite(value.size) ? value.size + " bytes" : "base64 omitted"}]`;
  return result;
}

export function payloadText(text: string, compact = false): string {
  try {
    const value = redactPayload(JSON.parse(text));
    if (
      compact &&
      value &&
      typeof value === "object" &&
      !Array.isArray(value) &&
      Object.keys(value).length === 0
    )
      return "";
    return JSON.stringify(value, null, compact ? undefined : 2);
  } catch {
    return compact ? text.replace(/\s+/g, " ") : text;
  }
}

export function sharedURL(value?: string): string {
  if (!value) return "";
  try {
    const url = new URL(value, window.location.origin);
    return ["http:", "https:"].includes(url.protocol) &&
      url.origin === window.location.origin &&
      url.pathname.startsWith("/share/")
      ? url.pathname
      : "";
  } catch {
    return "";
  }
}

export function mediaURL(value: string): string {
  if (/^data:(image|audio)\/[a-z0-9.+-]+;base64,/i.test(value)) return value;
  try {
    const url = new URL(value, window.location.origin);
    return ["http:", "https:", "blob:"].includes(url.protocol) ? value : "";
  } catch {
    return "";
  }
}

export function attachmentSource(attachment: MessageAttachment) {
  return mediaURL(
    attachment.preview_url ||
      (attachment.data
        ? `data:${attachment.mime_type || "application/octet-stream"};base64,${attachment.data}`
        : ""),
  );
}

export function markerType(message: ConversationMessage) {
  return message.type === "notice" || message.role === "notice"
    ? "notice"
    : "state";
}

export function markerContent(message: ConversationMessage) {
  const text = (message.content || "").trim();
  return text
    .replace(
      new RegExp(
        `^<${markerType(message)}>\\s*([\\s\\S]*?)\\s*</${markerType(message)}>$`,
        "i",
      ),
      "$1",
    )
    .trim();
}

export function stateRows(
  content: string,
): { key: string; value: string }[] | null {
  const rows: { key: string; value: string }[] = [];
  for (const line of content
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean)) {
    const separator = line.indexOf(":");
    if (separator <= 0) {
      if (!rows.length) return null;
      rows[rows.length - 1].value += "\n" + line;
    } else
      rows.push({
        key: line.slice(0, separator).trim(),
        value: line.slice(separator + 1).trim(),
      });
  }
  return rows.length ? rows : null;
}

export function messageImages(
  message: ConversationMessage,
): ConversationImage[] {
  if (message.type === "tool_result") {
    const image = screenshot(message);
    if (image)
      return [
        {
          src: `data:image/${["png", "jpg", "jpeg"].includes(image.format || "") ? image.format : "jpeg"};base64,${image.data}`,
          caption: `${message.tool_name || "tool"} · ${image.width || "?"}×${image.height || "?"}`,
        },
      ];
  }
  return (message.attachments || [])
    .filter((item) => item.kind === "image")
    .map((item) => ({
      src: attachmentSource(item),
      caption: item.name || "Image",
    }))
    .filter((item) => item.src);
}

export function timeLabel(timestamp?: string) {
  const date = new Date(timestamp || "");
  return Number.isNaN(date.getTime())
    ? ""
    : date.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
}

export function tokenCount(value?: number) {
  return Number.isFinite(value) && Number(value) >= 0
    ? Math.floor(Number(value)).toLocaleString()
    : "0";
}
