import { afterEach, describe, expect, it, vi } from "vitest";
import { createStreamingTextReveal, type TextTarget } from "./reveal";

function harness(immediate = false) {
  let timestamp = 0;
  let nextId = 0;
  const frames = new Map<number, FrameRequestCallback>();
  const idle = vi.fn();
  const reveal = createStreamingTextReveal({
    requestFrame: (callback) => {
      frames.set(++nextId, callback);
      return nextId;
    },
    cancelFrame: (id) => {
      frames.delete(id);
    },
    now: () => timestamp,
    immediate: () => immediate,
    onIdle: idle,
  });
  const advance = (ms: number) => {
    timestamp += ms;
    const callbacks = [...frames.values()];
    frames.clear();
    callbacks.forEach((callback) => callback(timestamp));
  };
  return {
    reveal,
    frames,
    idle,
    advance,
    drain() {
      for (let at = 0; reveal.hasPending() && at < 1000; at++) advance(16);
      expect(reveal.hasPending()).toBe(false);
    },
  };
}
afterEach(() => vi.unstubAllGlobals());

describe("stream reveal", () => {
  it("reveals complete graphemes and preserves the received prefix across updates", () => {
    const h = harness();
    const content: TextTarget = { textContent: "" };
    h.reveal.bind("run", { content }, { content: "👩🏽‍💻中文" });
    h.advance(20);
    expect(content.textContent).toBe("👩🏽‍💻");
    h.reveal.bind("run", { content }, { content: "👩🏽‍💻中文 finished" });
    expect(content.textContent).toBe("👩🏽‍💻");
    h.drain();
    expect(content.textContent).toBe("👩🏽‍💻中文 finished");
    expect(h.idle).toHaveBeenCalledOnce();
  });
  it("keeps complete code points when Intl.Segmenter is unavailable", () => {
    vi.stubGlobal("Intl", { ...Intl, Segmenter: undefined });
    const h = harness();
    const content = { textContent: "" };
    h.reveal.bind("run", { content }, { content: "😀中" });
    h.advance(20);
    expect(content.textContent).toBe("😀");
    h.drain();
    expect(content.textContent).toBe("😀中");
  });
  it("does not re-segment a whole long response for each small delta", () => {
    const sizes: number[] = [];
    const Segmenter = Intl.Segmenter;
    vi.stubGlobal("Intl", {
      ...Intl,
      Segmenter: class extends Segmenter {
        segment(text: string) {
          sizes.push(text.length);
          return super.segment(text);
        }
      },
    });
    const h = harness();
    const content = { textContent: "" };
    let text = "字".repeat(10000);
    h.reveal.bind("run", { content }, { content: text });
    h.reveal.flush();
    expect(sizes).toContain(text.length);
    sizes.length = 0;
    for (let at = 0; at < 100; at++) {
      text += "字";
      h.reveal.bind("run", { content }, { content: text });
    }
    h.drain();
    expect(content.textContent).toBe(text);
    expect(sizes.length).toBeGreaterThan(0);
    expect(sizes.every((size) => size <= 2)).toBe(true);
  });
  it("catches up after a large burst and stops scheduled writes when cleared", () => {
    const h = harness();
    const content = { textContent: "" };
    const text = "字".repeat(2000);
    h.reveal.bind("run", { content }, { content: text });
    h.advance(16);
    expect(content.textContent.length).toBeGreaterThan(0);
    expect(content.textContent.length).toBeLessThan(text.length);
    for (let at = 0; at < 55; at++) h.advance(16);
    expect(content.textContent).toBe(text);
    h.reveal.bind("run", { content }, { content: text + " more" });
    h.reveal.clear();
    h.advance(1000);
    expect(content.textContent).toBe(text);
    expect(h.frames.size).toBe(0);
  });
});
