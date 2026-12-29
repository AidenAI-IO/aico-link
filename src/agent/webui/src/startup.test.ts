import { createRequire } from "node:module";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { runInContext, type Context } from "node:vm";
import { describe, expect, it, vi } from "vitest";

const require = createRequire(import.meta.url);
const { JSDOM } = require("jsdom") as {
  JSDOM: new (
    html: string,
    options: object,
  ) => {
    window: Window & typeof globalThis;
    getInternalVMContext(): Context;
  };
};

describe("embedded Web UI startup", () => {
  it("boots the actual HTML and bundle, then preserves a streamed row through completion and snapshot refresh", async () => {
    const ui = resolve(import.meta.dirname, "../../internal/agent/web_ui");
    const dom = new JSDOM(readFileSync(resolve(ui, "index.html"), "utf8"), {
      url: "http://localhost/",
      runScripts: "outside-only",
      pretendToBeVisual: true,
    });
    const window = dom.window;
    const sources = new Map<string, MockSource>();
    class MockSource {
      static CLOSED = 2;
      readyState = 1;
      closed = false;
      onmessage: ((event: { data: string }) => void) | null = null;
      constructor(url: string) {
        sources.set(url, this);
      }
      close() {
        this.closed = true;
      }
    }
    let revision = 2;
    let messages = [
      {
        id: "user:run",
        revision: 1,
        type: "user",
        request_id: "run",
        content: "question",
        status: "",
        timestamp: "2026-12-02T08:00:00Z",
      },
      {
        id: "reply",
        revision: 2,
        type: "assistant",
        request_id: "run",
        content: "received text",
        status: "streaming",
        timestamp: "2026-12-02T08:00:00Z",
      },
    ];
    const fetch = vi.fn(async (path: string) => ({
      ok: true,
      json: async () =>
        path.startsWith("/api/conversation?")
          ? { session_id: "raw", revision, start: 0, messages }
          : path === "/api/realtime/voice"
            ? { available: false, state: "idle" }
            : {
                tasks: [],
                files: [],
                services: [],
                incidents: [],
                active: false,
              },
    }));
    Object.assign(window, {
      fetch,
      EventSource: MockSource,
      ResizeObserver: class {
        observe() {}
        disconnect() {}
      },
      matchMedia: () => ({
        matches: false,
        addEventListener() {},
        removeEventListener() {},
      }),
    });
    try {
      const context = dom.getInternalVMContext();
      for (const script of window.document.querySelectorAll<HTMLScriptElement>(
        "script[defer][src]",
      )) {
        const file = resolve(
          ui,
          script.getAttribute("src")!.replace("/web-ui/", ""),
        );
        runInContext(readFileSync(file, "utf8"), context, { filename: file });
      }
      await vi.waitFor(() =>
        expect(window.document.querySelectorAll(".message")).toHaveLength(2),
      );
      expect(window.document.querySelector("#input")).not.toBeNull();
      expect(window.document.querySelector("#stopRunBtn")).not.toBeNull();
      expect(
        window.document.querySelector("#resourcesRoot .resource-panel"),
      ).not.toBeNull();
      expect(
        window.document.querySelector("#deviceRoot #deviceScreen"),
      ).not.toBeNull();
      expect(
        window.document.querySelector("#coreServicesRoot #coreServicesPanel"),
      ).not.toBeNull();
      expect(
        fetch.mock.calls.some(([path]) => path.startsWith("/api/diagnostics/")),
      ).toBe(false);
      const first = window.document.querySelector(".message.user");
      const reply = window.document.querySelector(".message.assistant");
      const timestamp = window.document.querySelector(
        ".message.assistant .message-time",
      )?.textContent;
      revision = 3;
      messages = [messages[0], { ...messages[1], revision, status: "" }];
      sources.get("/api/conversation/events")!.onmessage!({
        data: JSON.stringify({
          session_id: "raw",
          revision,
          message: messages[1],
        }),
      });
      await vi.waitFor(() =>
        expect(
          window.document.querySelector(".message.assistant")?.textContent,
        ).toContain("received text"),
      );
      sources.get("/api/conversation/events")!.onmessage!({
        data: JSON.stringify({ session_id: "raw", revision }),
      });
      await vi.waitFor(() =>
        expect(
          fetch.mock.calls.filter(([path]) =>
            path.startsWith("/api/conversation?"),
          ).length,
        ).toBeGreaterThan(1),
      );
      expect(window.document.querySelectorAll(".message")).toHaveLength(2);
      expect(window.document.querySelector(".message.user")).toBe(first);
      expect(window.document.querySelector(".message.assistant")).toBe(reply);
      expect(
        window.document.querySelector(".message.assistant .message-time")
          ?.textContent,
      ).toBe(timestamp);
      expect(
        fetch.mock.calls.some(([path]) => path.startsWith("/api/history")),
      ).toBe(false);
      const keepAlives = () =>
        fetch.mock.calls.filter(([path]) => path === "/api/keepalive").length;
      const beforeHide = keepAlives();
      expect(beforeHide).toBeGreaterThan(0);
      const hidden = vi.spyOn(window.document, "hidden", "get");
      hidden.mockReturnValue(true);
      window.document.dispatchEvent(new window.Event("visibilitychange"));
      window.dispatchEvent(new window.Event("online"));
      expect(keepAlives()).toBe(beforeHide);
      hidden.mockRestore();
      window.document.dispatchEvent(new window.Event("visibilitychange"));
      expect(keepAlives()).toBe(beforeHide + 1);
      const beforeRestore = [...sources.values()];
      window.dispatchEvent(
        new window.PageTransitionEvent("pagehide", { persisted: true }),
      );
      expect(beforeRestore.every((source) => source.closed)).toBe(true);
      window.dispatchEvent(new window.Event("online"));
      expect(keepAlives()).toBe(beforeHide + 1);
      window.dispatchEvent(
        new window.PageTransitionEvent("pageshow", { persisted: true }),
      );
      expect(keepAlives()).toBe(beforeHide + 2);
      await vi.waitFor(() =>
        expect(sources.get("/api/conversation/events")).not.toBe(
          beforeRestore[0],
        ),
      );
      expect(window.document.querySelector(".message.assistant")).toBe(reply);
    } finally {
      window.dispatchEvent(new window.PageTransitionEvent("pagehide"));
      window.close();
    }
  });
});
