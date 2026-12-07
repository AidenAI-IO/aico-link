import { describe, expect, it } from "vitest";
import { parseMarkdown, parseMarkdownInline } from "./markdown";
import { splitSpeechText } from "./presentation";

describe("conversation text parsing", () => {
  it("keeps unmatched tag prefixes after completion and code contents throughout streaming", () => {
    const listFence = "- item\n    ~~~\n    <tts>literal</tts>\n    ~~~";
    expect(splitSpeechText(listFence)).toEqual([
      { speech: false, text: listFence },
    ]);
    for (const prefix of ["- ~~~\n  example\n\n", "> - item\n    ~~~\n"]) {
      expect(splitSpeechText(prefix + "<tts>Hello</tts>")).toEqual([
        { speech: false, text: prefix },
        { speech: true, text: "Hello" },
      ]);
    }
    expect(splitSpeechText("~~~js`bad\n<tts>hello</tts>")).toEqual([
      { speech: false, text: "~~~js`bad\n" },
      { speech: true, text: "hello" },
    ]);
    expect(
      splitSpeechText("~~~\r\n<tts>literal</tts>\r\n~~~\r\n<tts>hello</tts>"),
    ).toEqual([
      { speech: false, text: "~~~\r\n<tts>literal</tts>\r\n~~~\r\n" },
      { speech: true, text: "hello" },
    ]);
    expect(splitSpeechText("Range starts at [", false)).toEqual([
      { speech: false, text: "Range starts at [" },
    ]);
    expect(splitSpeechText("~~~xml\n<tt")).toEqual([
      { speech: false, text: "~~~xml\n<tt" },
    ]);
    const quote = "> ```toml\n> [tts]\n> enabled = true\n> ```";
    expect(splitSpeechText(quote)).toEqual([{ speech: false, text: quote }]);
    const closed = "~~~\n`\n~~~\n\n`<tts>literal</tts>`";
    expect(splitSpeechText(closed)).toEqual([{ speech: false, text: closed }]);
    expect(splitSpeechText("> ~~~\n> example\n\n<tts>Hello</tts>")).toEqual([
      { speech: false, text: "> ~~~\n> example\n\n" },
      { speech: true, text: "Hello" },
    ]);
    expect(splitSpeechText("İ <tts>İ `</tts>` aloud</tts>!", false)).toEqual([
      { speech: false, text: "İ " },
      { speech: true, text: "İ `</tts>` aloud" },
      { speech: false, text: "!" },
    ]);
  });

  it("matches complete code runs and unescaped emphasis delimiters", () => {
    expect(parseMarkdownInline("a ``x```y``")).toEqual([
      { type: "text", text: "a " },
      { type: "code", text: "x```y" },
    ]);
    expect(parseMarkdownInline("*a\\*")).toEqual([
      { type: "text", text: "*a*" },
    ]);
    expect(parseMarkdownInline("*a\\\\*")).toEqual([
      { type: "em", children: [{ type: "text", text: "a\\" }] },
    ]);
    expect(parseMarkdownInline("***ready***")).toEqual([
      {
        type: "strong",
        children: [{ type: "em", children: [{ type: "text", text: "ready" }] }],
      },
    ]);
    expect(
      parseMarkdownInline("[https://example.com](https://example.org)"),
    ).toEqual([
      {
        type: "link",
        href: "https://example.org",
        children: [{ type: "text", text: "https://example.com" }],
      },
    ]);
  });

  it("keeps quoted recipe tabs, rejects mismatched table columns, and stops tables at new blocks", () => {
    expect(parseMarkdown("\t- item")[0].type).toBe("list");
    expect(() => parseMarkdown(">".repeat(10000) + " text")).not.toThrow();
    expect(parseMarkdown("> ```make\n> all:\n> \tgcc main.c\n> ```")).toEqual([
      {
        type: "quote",
        blocks: [
          {
            type: "code",
            lang: "make",
            text: "all:\n\tgcc main.c",
            open: false,
          },
        ],
      },
    ]);
    expect(parseMarkdown("| A | B |\n| --- |")[0].type).toBe("paragraph");
    const blocks = parseMarkdown("| A | B |\n| --- | --- |\n# A | B");
    expect(blocks.map((block) => block.type)).toEqual(["table", "heading"]);
    expect(parseMarkdown("| A\\|B | C |\n| --- | --- |")[0].type).toBe("table");
  });
});
