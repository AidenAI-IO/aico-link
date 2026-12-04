export type MarkdownInline =
  | { type: "text" | "code"; text: string }
  | { type: "break" }
  | { type: "strong" | "em" | "del"; children: MarkdownInline[] }
  | { type: "link"; href: string; children: MarkdownInline[] };
type Alignment = "left" | "right" | "center" | "";
export type MarkdownBlock =
  | { type: "code"; lang: string; text: string; open: boolean }
  | { type: "heading"; level: number; inline: MarkdownInline[] }
  | { type: "rule" }
  | { type: "quote"; blocks: MarkdownBlock[] }
  | {
      type: "table";
      align: Alignment[];
      header: MarkdownInline[][];
      rows: MarkdownInline[][][];
    }
  | { type: "list"; ordered: boolean; start: number; items: MarkdownBlock[][] }
  | { type: "paragraph"; inline: MarkdownInline[] };

// Markdown for assistant replies. Parsing is pure (testable without a DOM);
// rendering only creates elements and text nodes, so model output can never
// inject HTML. Partial input from a stream renders sensibly: an unclosed
// fence is a code block so far, and unclosed emphasis stays literal.
export const mdFencePattern = /^ {0,3}(`{3,}|~{3,})\s*([^`\s]*)[^`]*$/;
const mdHeadingPattern = /^ {0,3}(#{1,6})\s+(.*?)(?:\s+#+)?\s*$/;
const mdRulePattern = /^ {0,3}([-*_])(?:[ \t]*\1){2,}[ \t]*$/;
const mdQuotePattern = /^ {0,3}> ?(.*)$/;
const mdListPattern = /^( *)([-*+]|\d{1,9}[.)])(?:[ \t]+(.*))?$/;
const mdTableDelimiterPattern = /^ *\|? *:?-+:? *(?:\| *:?-+:? *)*\|? *$/;

export function parseMarkdown(text: string): MarkdownBlock[] {
  const lines = String(text || "")
    .replace(/\r\n?/g, "\n")
    .split("\n");
  return parseMarkdownBlocks(lines);
}

function parseMarkdownBlocks(lines: string[], depth = 0): MarkdownBlock[] {
  if (depth >= 32)
    return [
      { type: "paragraph", inline: [{ type: "text", text: lines.join("\n") }] },
    ];
  const blocks: MarkdownBlock[] = [];
  let i = 0;
  while (i < lines.length) {
    // Normalize only the structural view. Fence bodies and recursive quote
    // contents retain the original text, including Makefile recipe tabs.
    const line = lines[i].replace(/\t/g, "    ");
    if (!line.trim()) {
      i++;
      continue;
    }
    let match = line.match(mdFencePattern);
    if (match) {
      const closing = new RegExp(
        "^ {0,3}" + match[1][0] + "{" + match[1].length + ",}\\s*$",
      );
      const body = [];
      let closed = false;
      for (i++; i < lines.length; i++) {
        if (closing.test(lines[i])) {
          closed = true;
          i++;
          break;
        }
        body.push(lines[i]);
      }
      blocks.push({
        type: "code",
        lang: match[2] || "",
        text: body.join("\n"),
        open: !closed,
      });
      continue;
    }
    match = line.match(mdHeadingPattern);
    if (match) {
      blocks.push({
        type: "heading",
        level: match[1].length,
        inline: parseMarkdownInline(match[2]),
      });
      i++;
      continue;
    }
    if (mdRulePattern.test(line)) {
      blocks.push({ type: "rule" });
      i++;
      continue;
    }
    if (mdQuotePattern.test(line)) {
      const body = [];
      while (i < lines.length && (match = lines[i].match(mdQuotePattern))) {
        body.push(match[1]);
        i++;
      }
      blocks.push({
        type: "quote",
        blocks: parseMarkdownBlocks(body, depth + 1),
      });
      continue;
    }
    if (isMarkdownTableStart(lines, i)) {
      const header = splitMarkdownRow(line);
      const align = splitMarkdownRow(lines[i + 1]).map(
        function (cell): Alignment {
          const left = cell.startsWith(":");
          const right = cell.endsWith(":");
          return left && right
            ? "center"
            : right
              ? "right"
              : left
                ? "left"
                : "";
        },
      );
      const rows = [];
      for (
        i += 2;
        i < lines.length &&
        lines[i].trim() &&
        lines[i].includes("|") &&
        !startsMarkdownBlock(lines[i]);
        i++
      ) {
        const cells = splitMarkdownRow(lines[i]);
        rows.push(
          header.map((_, column) => parseMarkdownInline(cells[column] || "")),
        );
      }
      blocks.push({
        type: "table",
        align: header.map((_, column) => align[column] || ""),
        header: header.map((cell) => parseMarkdownInline(cell)),
        rows,
      });
      continue;
    }
    if (mdListPattern.test(line)) {
      const list = parseMarkdownList(lines, i, depth);
      blocks.push(list.block);
      i = list.next;
      continue;
    }
    const paragraph = [line.trim()];
    for (
      i++;
      i < lines.length &&
      lines[i].trim() &&
      !startsMarkdownBlock(lines[i]) &&
      !isMarkdownTableStart(lines, i);
      i++
    ) {
      paragraph.push(lines[i].trim());
    }
    blocks.push({
      type: "paragraph",
      inline: parseMarkdownInline(paragraph.join("\n")),
    });
  }
  return blocks;
}

function startsMarkdownBlock(line: string) {
  return (
    mdFencePattern.test(line) ||
    mdHeadingPattern.test(line) ||
    mdRulePattern.test(line) ||
    mdQuotePattern.test(line) ||
    mdListPattern.test(line)
  );
}

function isMarkdownTableStart(lines: string[], index: number) {
  return (
    index + 1 < lines.length &&
    lines[index].includes("|") &&
    lines[index + 1].includes("|") &&
    mdTableDelimiterPattern.test(lines[index + 1]) &&
    splitMarkdownRow(lines[index]).length ===
      splitMarkdownRow(lines[index + 1]).length
  );
}

function splitMarkdownRow(line: string) {
  return line
    .trim()
    .replace(/^\|/, "")
    .replace(/(?<!\\)\|$/, "")
    .split(/(?<!\\)\|/)
    .map((cell) => cell.trim().replace(/\\\|/g, "|"));
}

function leadingSpaces(line: string) {
  return line.length - line.trimStart().length;
}

function parseMarkdownList(
  lines: string[],
  start: number,
  depth: number,
): { block: Extract<MarkdownBlock, { type: "list" }>; next: number } {
  const structural = (line: string) =>
    line.replace(/^[ \t]*/, (indent) => indent.replace(/\t/g, "    "));
  const first = structural(lines[start]).match(mdListPattern)!;
  const indent = first[1].length;
  const ordered = /\d/.test(first[2]);
  const isSibling = function (line: string) {
    const match = structural(line).match(mdListPattern);
    return (
      !!match && match[1].length === indent && /\d/.test(match[2]) === ordered
    );
  };
  const items = [];
  let i = start;
  while (i < lines.length && isSibling(lines[i])) {
    const marker = structural(lines[i]).match(mdListPattern)!;
    const contentIndent = indent + marker[2].length + 1;
    const body = [marker[3] || ""];
    for (i++; i < lines.length;) {
      const line = lines[i];
      if (!line.trim()) {
        let next = i + 1;
        while (next < lines.length && !lines[next].trim()) next++;
        if (
          next < lines.length &&
          leadingSpaces(lines[next]) >= contentIndent
        ) {
          for (; i < next; i++) body.push("");
          continue;
        }
        // A blank line between items keeps one (loose) list.
        if (next < lines.length && isSibling(lines[next])) i = next;
        break;
      }
      const nested = structural(line).match(mdListPattern);
      if (nested && nested[1].length <= indent) break;
      const spaces = leadingSpaces(line);
      if (spaces >= contentIndent || nested) {
        body.push(line.slice(Math.min(spaces, contentIndent)));
      } else if (!startsMarkdownBlock(line)) {
        body.push(line.trim());
      } else {
        break;
      }
      i++;
    }
    items.push(parseMarkdownBlocks(body, depth + 1));
  }
  return {
    block: {
      type: "list",
      ordered,
      start: ordered ? parseInt(first[2], 10) : 1,
      items,
    },
    next: i,
  };
}

const mdEmphasisDelimiters = [
  ["***", "combined"],
  ["___", "combined"],
  ["**", "strong"],
  ["__", "strong"],
  ["~~", "del"],
  ["*", "em"],
  ["_", "em"],
] as const;
const mdWordCharacter = /[\p{L}\p{N}]/u;

export function parseMarkdownInline(
  text: string,
  allowLinks = true,
  depth = 0,
): MarkdownInline[] {
  text = String(text || "");
  if (depth >= 32) return [{ type: "text", text }];
  const nodes: MarkdownInline[] = [];
  let buffer = "";
  const flush = function () {
    if (buffer) nodes.push({ type: "text", text: buffer });
    buffer = "";
  };
  let i = 0;
  while (i < text.length) {
    const character = text[i];
    if (
      character === "\\" &&
      /[\\`*_{}[\]()#+\-.!|~>]/.test(text[i + 1] || "")
    ) {
      buffer += text[i + 1];
      i += 2;
      continue;
    }
    if (character === "\n") {
      flush();
      nodes.push({ type: "break" });
      i++;
      continue;
    }
    if (character === "`") {
      const run = text.slice(i).match(/^`+/)![0];
      const closing = /`+/g;
      closing.lastIndex = i + run.length;
      let candidate: RegExpExecArray | null;
      let end = -1;
      while ((candidate = closing.exec(text))) {
        if (candidate[0].length === run.length) {
          end = candidate.index;
          break;
        }
      }
      if (end > i) {
        flush();
        let code = text.slice(i + run.length, end);
        if (/^ .* $/.test(code)) code = code.slice(1, -1);
        nodes.push({ type: "code", text: code });
        i = end + run.length;
        continue;
      }
      buffer += run;
      i += run.length;
      continue;
    }
    if (character === "*" || character === "_" || character === "~") {
      const span = matchMarkdownEmphasis(text, i);
      if (span) {
        flush();
        const children = parseMarkdownInline(span.inner, allowLinks, depth + 1);
        nodes.push(
          span.type === "combined"
            ? { type: "strong", children: [{ type: "em", children }] }
            : { type: span.type, children },
        );
        i = span.end;
        continue;
      }
    }
    if (
      allowLinks &&
      (character === "[" || (character === "!" && text[i + 1] === "["))
    ) {
      const offset = character === "!" ? 1 : 0;
      const link = text
        .slice(i + offset)
        .match(/^\[([^\]\n]+)\]\(((?:[^()\s]|\([^()\s]*\))+)(?:\s+"[^"]*")?\)/);
      if (link) {
        flush();
        const href = safeMarkdownUrl(link[2]);
        const children = parseMarkdownInline(link[1], false, depth + 1);
        if (href) nodes.push({ type: "link", href, children });
        else nodes.push.apply(nodes, children);
        i += offset + link[0].length;
        continue;
      }
    }
    if (
      allowLinks &&
      character === "/" &&
      text.startsWith("/share/", i) &&
      !/[\w/:.%-]/.test(text[i - 1] || "")
    ) {
      const match = text.slice(i).match(/^\/share\/[^\s<>"'`()[\]]+/);
      const path = match
        ? match[0].replace(/[.,;:!?。，；：！？、]+$/, "")
        : "";
      if (path && !path.endsWith("/")) {
        flush();
        nodes.push({
          type: "link",
          href: path,
          children: [{ type: "text", text: path }],
        });
        i += path.length;
        continue;
      }
    }
    if (
      allowLinks &&
      character === "h" &&
      text.startsWith("http", i) &&
      !mdWordCharacter.test(text[i - 1] || "")
    ) {
      const match = text.slice(i).match(/^https?:\/\/[^\s<>"'`]+/);
      if (match) {
        let url = match[0].replace(/[.,;:!?。，；：！？]+$/, "");
        while (
          url.endsWith(")") &&
          (url.match(/\(/g) || []).length < (url.match(/\)/g) || []).length
        ) {
          url = url.slice(0, -1);
        }
        flush();
        nodes.push({
          type: "link",
          href: url,
          children: [{ type: "text", text: url }],
        });
        i += url.length;
        continue;
      }
    }
    buffer += character;
    i++;
  }
  flush();
  return nodes;
}

function matchMarkdownEmphasis(text: string, start: number) {
  for (const [delimiter, type] of mdEmphasisDelimiters) {
    if (!text.startsWith(delimiter, start)) continue;
    const underscore = delimiter[0] === "_";
    if (underscore && mdWordCharacter.test(text[start - 1] || "")) continue;
    const open = start + delimiter.length;
    if (!text[open] || /\s/.test(text[open])) continue;
    for (let search = open; ;) {
      const end = text.indexOf(delimiter, search);
      if (end < 0) break;
      search = end + 1;
      let escapes = 0;
      for (let before = end - 1; before >= 0 && text[before] === "\\"; before--)
        escapes++;
      if (escapes % 2) continue;
      const inner = text.slice(open, end);
      if (!inner || /\s$/.test(inner)) continue;
      // A single delimiter must not close on part of a double one.
      if (
        delimiter.length === 1 &&
        (text[end + 1] === delimiter || text[end - 1] === delimiter)
      )
        continue;
      if (
        underscore &&
        mdWordCharacter.test(text[end + delimiter.length] || "")
      )
        continue;
      return { type, inner, end: end + delimiter.length };
    }
  }
  return null;
}

export function safeMarkdownUrl(value: string) {
  const url = String(value || "").trim();
  if (
    Array.from(url).some(
      (character) =>
        character.charCodeAt(0) < 32 || character.charCodeAt(0) === 127,
    )
  )
    return "";
  if (/^(https?:|mailto:)/i.test(url)) return url;
  if (url[0] === "#" || (url[0] === "/" && url[1] !== "/" && url[1] !== "\\"))
    return url;
  return "";
}
