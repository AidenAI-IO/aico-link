import { Provider, createStore } from "jotai";
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  within,
} from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { MemoryPage } from "./Memory";
import { MicrophonePanel } from "./Microphone";
import { ContextPage } from "./Context";
import { CoordinatePanel } from "./Coordinate";
import { FeedDebugPanel } from "./FeedDebug";
import * as coordinates from "./coordinates";
import { contextAtom } from "./model";
import { imageToNormalized, normalizedToImage } from "./coordinates";

const json = (value: unknown) =>
  new Response(JSON.stringify(value), {
    headers: { "Content-Type": "application/json" },
  });
const flush = () => act(() => vi.advanceTimersByTimeAsync(0));
beforeEach(() => {
  vi.useFakeTimers();
  vi.spyOn(document, "hidden", "get").mockReturnValue(false);
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});
function feedSnapshot(evaluations: object[], evaluating = false) {
  return {
    now: "2026-12-21T10:00:05Z",
    enabled: true,
    notification_frequency: "medium",
    sources: { calendar: true, location: false, health: false },
    timezone: "Asia/Shanghai",
    schedule: {
      next_eval_at: "2026-12-21T14:00:00Z",
      next_trigger: "scheduled",
      full_eval_due: false,
      recheck_due: false,
      discovery: { items_left: 2, notifications_left: 0 },
    },
    state: { last_tick_at: "2026-12-21T10:00:00Z", failures: 0 },
    state_unsaved: false,
    runtime: { evaluating, manual_pending: false, route_blocked: false },
    notifications: {
      pending: 0,
      next_slot_at: "2026-12-21T10:00:00Z",
      slot_open: true,
    },
    phone: {
      connected: true,
      app_state: "background",
      foreground: false,
      reported: true,
      known: true,
      connected_apps: ["calendar"],
    },
    items: [
      {
        id: "feed_1",
        title: "Thu 12/24 09:40 CA925 to Tokyo",
        kind: "ordinary",
        dedupe_key: "trip:tokyo",
        created_at: "2026-12-21T10:00:02Z",
        trigger: "scheduled",
        notification: { status: "pending" },
        feedback_topic: "travel_prep",
        feedback: "like",
        feedback_used: true,
      },
    ],
    feed_preferences: {
      ordinary: { prefer: ["travel_prep"] },
      discovery: { overall: "less", avoid: ["exhibitions"] },
    },
    dismissed: [],
    evaluations,
    deliveries: [],
  };
}

describe("diagnostic views", () => {
  it("keeps separate board microphone previews and releases them and active capture on exit", () => {
    const sockets: Socket[] = [];
    class Socket {
      static OPEN = 1;
      readyState = Socket.OPEN;
      send = vi.fn();
      close = vi.fn();
      onmessage!: (event: { data: string | Blob }) => void;
      constructor(public url: string) {
        sockets.push(this);
      }
    }
    const revoke = vi.fn();
    vi.stubGlobal("WebSocket", Socket);
    vi.stubGlobal(
      "URL",
      class extends URL {
        static createObjectURL = () => `blob:clip-${sockets.length}`;
        static revokeObjectURL = revoke;
      },
    );
    vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => {});
    const view = render(<MicrophonePanel />);
    const start = () =>
      fireEvent.click(screen.getByRole("button", { name: "Start recording" }));
    for (const label of ["Processed", "Raw"]) {
      fireEvent.click(screen.getByRole("radio", { name: new RegExp(label) }));
      start();
      const socket = sockets.at(-1)!;
      expect(new URL(socket.url).searchParams.get("mode")).toBe(
        label.toLowerCase(),
      );
      act(() => socket.onmessage({ data: "recording" }));
      if (label === "Processed") {
        fireEvent.click(screen.getByRole("button", { name: "Stop recording" }));
        expect(socket.send).toHaveBeenCalledWith("stop");
      } else {
        act(() => vi.advanceTimersByTime(60_000));
        expect(socket.send).not.toHaveBeenCalled();
      }
      act(() => vi.advanceTimersByTime(110_000));
      expect(socket.close).not.toHaveBeenCalled();
      act(() => socket.onmessage({ data: new Blob([label]) }));
      const link = screen.getByRole("link", { name: `Download ${label} WAV` });
      expect(link.getAttribute("href")).toBe(
        screen.getByLabelText(`${label} recording`).getAttribute("src"),
      );
    }
    expect(revoke).not.toHaveBeenCalled();
    start();
    view.unmount();
    expect(sockets.at(-1)!.close).toHaveBeenCalled();
    expect(revoke).toHaveBeenCalledWith("blob:clip-1");
    expect(revoke).toHaveBeenCalledWith("blob:clip-2");
  });

  it("grounds device previews on demand and keeps the plain frame on detector failure", async () => {
    const image = document.createElement("img");
    const decode = vi
      .spyOn(coordinates, "decodeImage")
      .mockResolvedValue(image);
    vi.spyOn(HTMLCanvasElement.prototype, "getContext").mockReturnValue(null);
    const fetch = vi.fn(async (_url: string, options: RequestInit) => {
      const { grounding, confidence } = JSON.parse(String(options.body));
      return json({
        data: grounding ? "marked" : "plain",
        source_width: 100,
        confidence: grounding ? (confidence ?? 0.9) : undefined,
        grounding: grounding ? { elements: [{ id: 1 }, { id: 2 }] } : undefined,
      });
    });
    vi.stubGlobal("fetch", fetch);
    render(
      <Provider store={createStore()}>
        <CoordinatePanel active />
      </Provider>,
    );
    const toggle = screen.getByRole("checkbox", { name: /Grounding/ });
    fireEvent.click(
      screen.getByRole("button", { name: "Capture device screen" }),
    );
    await flush();
    expect(decode.mock.calls[0][0]).toMatch(/,plain$/);
    fireEvent.click(toggle);
    await flush();
    expect(screen.getByText(/2 boxes at 0.9/)).toBeTruthy();
    expect(decode.mock.calls[1][0]).toMatch(/,marked$/);
    const threshold = screen.getByRole("spinbutton", {
      name: /Confidence threshold/,
    });
    fireEvent.change(threshold, { target: { value: "1.2" } });
    fireEvent.click(screen.getByRole("checkbox", { name: /Auto-refresh/ }));
    await act(() => vi.advanceTimersByTimeAsync(2000));
    expect(fetch).toHaveBeenCalledTimes(2);
    expect(screen.getByRole("alert")).toBeTruthy();
    fireEvent.change(threshold, { target: { value: "0" } });
    fireEvent.keyDown(threshold, { key: "Enter" });
    await flush();
    expect(screen.getByText(/2 boxes at 0$/)).toBeTruthy();
    fireEvent.change(threshold, { target: { value: "0.65" } });
    fetch.mockResolvedValueOnce(
      json({
        data: "plain",
        source_width: 100,
        grounding: { elements: [], error: "Detector unavailable" },
      }),
    );
    await act(() => vi.advanceTimersByTimeAsync(2000));
    expect(screen.getByText(/Detector unavailable/)).toBeTruthy();
    expect(decode.mock.calls[3][0]).toMatch(/,plain$/);
    fireEvent.click(toggle);
    await flush();
    expect(screen.queryByText(/Detector unavailable/)).toBeNull();
    expect(
      fetch.mock.calls.map(([, init]) => {
        const { grounding, confidence } = JSON.parse(String(init.body));
        return [grounding, confidence];
      }),
    ).toEqual([
      [false, undefined],
      [true, undefined],
      [true, 0],
      [true, 0.65],
      [false, undefined],
    ]);
  });

  it.each(["decode", "network"])(
    "reports action acknowledgment separately from %s failure",
    async (failure) => {
      const image = document.createElement("img");
      Object.defineProperties(image, {
        naturalWidth: { value: 100 },
        naturalHeight: { value: 200 },
      });
      vi.spyOn(coordinates, "decodeImage")
        .mockResolvedValueOnce(image)
        .mockRejectedValueOnce(new Error("Invalid image"));
      vi.spyOn(HTMLCanvasElement.prototype, "getContext").mockReturnValue({
        drawImage() {},
        beginPath() {},
        moveTo() {},
        lineTo() {},
        stroke() {},
        arc() {},
        fill() {},
      } as unknown as CanvasRenderingContext2D);
      const fetch = vi.fn(async (url: string, _options: RequestInit) => {
        if (url === "/api/debug/coordinate/screenshot")
          return json({ data: "preview", width: 100, height: 200 });
        if (failure === "network") throw new TypeError("Offline");
        return json({
          ok: true,
          screenshot: { data: "invalid", format: "png" },
        });
      });
      vi.stubGlobal("fetch", fetch);
      render(
        <Provider store={createStore()}>
          <CoordinatePanel active />
        </Provider>,
      );
      fireEvent.click(screen.getByRole("checkbox", { name: /Grounding/ }));
      fireEvent.change(
        screen.getByRole("spinbutton", { name: /Confidence threshold/ }),
        { target: { value: "0.75" } },
      );
      fireEvent.click(
        screen.getByRole("button", { name: "Capture device screen" }),
      );
      await flush();
      fireEvent.change(
        screen.getByRole("spinbutton", { name: "X coordinate" }),
        { target: { value: "500" } },
      );
      fireEvent.change(
        screen.getByRole("spinbutton", { name: "Y coordinate" }),
        { target: { value: "500" } },
      );
      fireEvent.click(screen.getByRole("button", { name: "Send action" }));
      await flush();
      expect(JSON.parse(String(fetch.mock.calls[1][1].body))).toMatchObject({
        grounding: true,
        confidence: 0.75,
      });
      expect(
        screen.getByText(
          failure === "decode"
            ? /Action sent, but screenshot refresh failed/
            : /Action outcome is unknown/,
        ),
      ).toBeTruthy();
    },
  );

  it("shows the proactive feed runs with their calls and starts a real run", async () => {
    const run = {
      id: "run_1",
      type: "evaluation",
      trigger: "scheduled",
      manual: true,
      started_at: "2026-12-21T10:00:00Z",
      finished_at: "2026-12-21T10:00:02Z",
      outcome: "committed",
      new_reasons: ["conversation"],
      published: 1,
      call_count: 1,
    };
    let evaluating = false;
    const snapshot = () => feedSnapshot([run], evaluating);
    const fetch = vi.fn(async (url: string, options?: RequestInit) => {
      if (url === "/api/debug/feed/run") {
        evaluating = true;
        return new Response(null, { status: 202 });
      }
      if (url === "/api/debug/feed/runs/run_1")
        return json({
          ...run,
          item_ids: ["feed_1"],
          calls: [
            {
              tool: "feed_publish",
              caller: "model",
              started_at: "2026-12-21T10:00:01Z",
              duration_ms: 3,
              input: '{"title":"Trip"}',
              input_bytes: 16,
              output: "Rejected: dedupe_key is required.",
              output_bytes: 33,
            },
          ],
          material: { now: "2026-12-21T18:00:00+08:00" },
        });
      expect(options?.method ?? "GET").toBe("GET");
      return json(snapshot());
    });
    vi.stubGlobal("fetch", fetch);
    render(
      <Provider store={createStore()}>
        <FeedDebugPanel />
      </Provider>,
    );
    await flush();
    expect(screen.getByText("Idle")).toBeTruthy();
    expect(screen.getByText("2 left · feed only")).toBeTruthy();
    const feedback = within(screen.getByRole("region", { name: "Feedback" }));
    expect(feedback.getByText("1 reaction")).toBeTruthy();
    expect(feedback.getByText("travel_prep")).toBeTruthy();
    expect(feedback.getByText("exhibitions")).toBeTruthy();
    expect(feedback.getByText("Fewer discoveries")).toBeTruthy();
    expect(screen.getByText("liked")).toBeTruthy();
    expect(screen.getByText("Committed")).toBeTruthy();
    expect(screen.getByText("manual")).toBeTruthy();
    expect(screen.getByText(/published 1/)).toBeTruthy();
    expect(screen.getByText("Thu 12/24 09:40 CA925 to Tokyo")).toBeTruthy();
    expect(screen.getByText("calendar").className).toContain("feed-chip--on");

    fireEvent.click(screen.getByRole("button", { name: /Regular check/ }));
    await flush();
    expect(screen.getByText("feed_publish")).toBeTruthy();
    expect(
      screen.getAllByText("Rejected: dedupe_key is required.").length,
    ).toBeGreaterThan(0);
    expect(screen.getByText("Material sent to the model")).toBeTruthy();

    fireEvent.click(screen.getByRole("button", { name: "Run full review" }));
    await flush();
    await flush();
    const post = fetch.mock.calls.find(
      ([url]) => url === "/api/debug/feed/run",
    );
    expect(post?.[1]?.method).toBe("POST");
    expect(post?.[1]?.body).toBe(JSON.stringify({ full: true }));
    expect(screen.getByText(/Full review requested\./)).toBeTruthy();
    expect(screen.getByText("Evaluating")).toBeTruthy();
    expect(
      (screen.getByRole("button", { name: "Run now" }) as HTMLButtonElement)
        .disabled,
    ).toBe(true);
  });
  it("keeps polling a running feed run after a failed detail request", async () => {
    const run = {
      id: "run_live",
      type: "evaluation",
      trigger: "scheduled",
      started_at: "2026-12-21T10:00:00Z",
      call_count: 1,
    };
    let attempts = 0;
    const fetch = vi.fn(async (url: string) => {
      if (url !== "/api/debug/feed/runs/run_live")
        return json(feedSnapshot([run], true));
      attempts++;
      if (attempts === 1) return new Response("busy", { status: 503 });
      return json({
        ...run,
        calls: [
          {
            tool: "weather",
            caller: "model",
            started_at: "2026-12-21T10:00:01Z",
            duration_ms: 3,
            input_bytes: 0,
            output: "北京",
            output_bytes: 6,
          },
        ],
      });
    });
    vi.stubGlobal("fetch", fetch);
    render(
      <Provider store={createStore()}>
        <FeedDebugPanel />
      </Provider>,
    );
    await flush();
    fireEvent.click(screen.getByRole("button", { name: /Regular check/ }));
    await flush();
    expect(screen.getByText(/Could not load the run/)).toBeTruthy();
    await act(() => vi.advanceTimersByTimeAsync(2000));
    expect(attempts).toBe(2);
    expect(screen.getByText("weather")).toBeTruthy();
    // A complete multi-byte result is not a preview.
    expect(screen.getByText(/Result · 6 B/).textContent).not.toContain(
      "preview",
    );
  });
  it("times out a stalled run detail request and tries again", async () => {
    const run = {
      id: "run_stall",
      type: "evaluation",
      trigger: "scheduled",
      started_at: "2026-12-21T10:00:00Z",
      call_count: 0,
    };
    let attempts = 0;
    const fetch = vi.fn(async (url: string, options?: RequestInit) => {
      if (url !== "/api/debug/feed/runs/run_stall")
        return json(feedSnapshot([run], true));
      attempts++;
      if (attempts === 1)
        return new Promise<Response>((_, reject) =>
          options?.signal?.addEventListener("abort", () =>
            reject(new DOMException("The request timed out.", "AbortError")),
          ),
        );
      return json({ ...run, detail: "collecting material" });
    });
    vi.stubGlobal("fetch", fetch);
    render(
      <Provider store={createStore()}>
        <FeedDebugPanel />
      </Provider>,
    );
    await flush();
    fireEvent.click(screen.getByRole("button", { name: /Regular check/ }));
    await act(() => vi.advanceTimersByTimeAsync(10_000));
    expect(screen.getByText(/Could not load the run/)).toBeTruthy();
    await act(() => vi.advanceTimersByTimeAsync(2000));
    expect(attempts).toBe(2);
    expect(screen.getByText("collecting material")).toBeTruthy();
  });
  it("names yesterday by the calendar across a daylight-saving change", async () => {
    const zone = process.env.TZ;
    process.env.TZ = "America/New_York";
    try {
      // 00:30 on March 9, 2026, the day after clocks went forward: 24 hours
      // earlier is March 7, but noon on March 8 is still yesterday.
      const snapshot = {
        ...feedSnapshot([]),
        now: "2026-03-09T04:30:00Z",
        state: {
          last_tick_at: "2026-03-09T04:30:00Z",
          last_full_eval_at: "2026-03-08T16:00:00Z",
          failures: 0,
        },
      };
      vi.stubGlobal(
        "fetch",
        vi.fn(async () => json(snapshot)),
      );
      render(
        <Provider store={createStore()}>
          <FeedDebugPanel />
        </Provider>,
      );
      await flush();
      expect(screen.getByText(/^Yesterday /)).toBeTruthy();
    } finally {
      process.env.TZ = zone;
    }
  });
  it("gives up on a manual run request that never answers", async () => {
    const fetch = vi.fn(async (url: string, options?: RequestInit) => {
      if (url === "/api/debug/feed/run")
        return new Promise<Response>((_, reject) =>
          options?.signal?.addEventListener("abort", () =>
            reject(new DOMException("The request timed out.", "AbortError")),
          ),
        );
      return json(feedSnapshot([]));
    });
    vi.stubGlobal("fetch", fetch);
    render(
      <Provider store={createStore()}>
        <FeedDebugPanel />
      </Provider>,
    );
    await flush();
    fireEvent.click(screen.getByRole("button", { name: "Run now" }));
    await flush();
    const runNow = () =>
      screen.getByRole("button", { name: "Run now" }) as HTMLButtonElement;
    expect(runNow().disabled).toBe(true);
    await act(() => vi.advanceTimersByTimeAsync(10_000));
    expect(screen.getByText(/Could not start the evaluation/)).toBeTruthy();
    expect(runNow().disabled).toBe(false);
  });
  it("retries an episode detail after failure using read-only requests", async () => {
    let attempts = 0;
    const fetch = vi.fn(async (url: string, _options?: RequestInit) => {
      if (url.includes("episodes?"))
        return json({ episodes: [{ id: "ep_retry" }] });
      if (url.includes("episodes/")) {
        if (++attempts === 1)
          return new Response("Unavailable", { status: 503 });
        return json({ id: "ep_retry", content: "Recovered episode" });
      }
      return json({ items: [] });
    });
    vi.stubGlobal("fetch", fetch);
    render(
      <Provider store={createStore()}>
        <MemoryPage />
      </Provider>,
    );
    await flush();
    expect(screen.getByText(/Request failed: 503/)).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Load" }));
    await flush();
    expect(attempts).toBe(2);
    expect(screen.getByText(/Recovered episode/)).toBeTruthy();
    for (const [, options] of fetch.mock.calls) {
      expect(options?.method || "GET").toBe("GET");
    }
  });
  it("rejects a decoded screenshot that arrives after leaving the coordinate tab", async () => {
    let finish!: (image: HTMLImageElement) => void;
    const decode = vi.spyOn(coordinates, "decodeImage").mockImplementation(
      () =>
        new Promise((resolve) => {
          finish = resolve;
        }),
    );
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => json({ data: "preview", width: 100, height: 200 })),
    );
    const store = createStore();
    const view = render(
      <Provider store={store}>
        <CoordinatePanel active />
      </Provider>,
    );
    fireEvent.click(
      screen.getByRole("button", { name: "Capture device screen" }),
    );
    await flush();
    const signal = decode.mock.calls[0][1];
    view.rerender(
      <Provider store={store}>
        <CoordinatePanel active={false} />
      </Provider>,
    );
    expect(signal.aborted).toBe(true);
    await act(async () => {
      finish(document.createElement("img"));
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(screen.queryByLabelText("Device screenshot")).toBeNull();
    expect(
      screen
        .getByRole("button", { name: "Send action" })
        .hasAttribute("disabled"),
    ).toBe(true);
  });
  it.each(["device", "temporary"])(
    "keeps filters, open cards and successful items when %s fails during refresh",
    async (failedPlane) => {
      let fail = false;
      const fetch = vi.fn(async (url: string) => {
        if (url.includes(`plane=${failedPlane}`) && fail)
          return new Response("offline", { status: 503 });
        if (url.includes("plane=long_term"))
          return json({
            items: [
              {
                id: "same",
                title: "same",
                content: "\n\nTravel preference\nQuiet train",
                type: "memory",
                source: "long_term",
              },
            ],
          });
        if (url.includes("plane=temporary"))
          return json({
            items: [
              {
                id: "same",
                title: "Today",
                content: "Train timetable",
                type: "memory",
                source: "temporary",
              },
            ],
          });
        if (url.includes("episodes?"))
          return json({
            episodes: [{ id: "ep_1", user_goal: "Check screen" }],
          });
        if (url.includes("episodes/"))
          return json({ id: "ep_1", messages: ["Raw episode"] });
        return json({ items: [] });
      });
      vi.stubGlobal("fetch", fetch);
      render(
        <Provider store={createStore()}>
          <MemoryPage />
        </Provider>,
      );
      await flush();
      const filter = screen.getByRole("searchbox", {
        name: "Search Long-term / Temporary",
      });
      fireEvent.change(filter, { target: { value: "train" } });
      const row = screen.getByText("Travel preference").closest("details")!;
      fireEvent.click(row.querySelector("summary")!); // jsdom does not implement details' default action.
      row.open = true;
      filter.focus();
      fail = true;
      fireEvent.click(screen.getByRole("button", { name: "↻ Refresh" }));
      await flush();
      expect(screen.getByText("Travel preference").closest("details")).toBe(
        row,
      );
      expect(row.open).toBe(true);
      expect((filter as HTMLInputElement).value).toBe("train");
      expect(document.activeElement).toBe(filter);
      expect(screen.getByRole("status").textContent).toBe("loaded with errors");
      expect(screen.getByText(/Request failed: 503/)).toBeTruthy();
      expect(screen.getByText("Raw episode", { exact: false })).toBeTruthy();
    },
  );
  it("retains context and the same message row when a refresh fails, and cancels pending requests on unmount", async () => {
    const store = createStore();
    let pendingSignal: AbortSignal | undefined;
    let calls = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (_url: string, options: RequestInit) => {
        calls++;
        pendingSignal = options.signal as AbortSignal;
        if (calls === 1)
          return json({
            user: {
              session_id: "u",
              messages: [
                { id: "m", role: "user", content: "Original context" },
              ],
            },
          });
        throw new Error("offline");
      }),
    );
    const view = render(
      <Provider store={store}>
        <ContextPage />
      </Provider>,
    );
    await flush();
    const row = screen.getByText("Original context").closest("article");
    act(() => store.get(contextAtom).refresh());
    await flush();
    expect(screen.getByText("Original context").closest("article")).toBe(row);
    expect(screen.getByRole("alert").textContent).toContain(
      "last successful snapshot",
    );
    vi.stubGlobal(
      "fetch",
      vi.fn((_url: string, options: RequestInit) => {
        pendingSignal = options.signal as AbortSignal;
        return new Promise(() => {});
      }),
    );
    act(() => store.get(contextAtom).refresh());
    view.unmount();
    expect(pendingSignal?.aborted).toBe(true);
  });
  it("does not interpret model context or inventory content as HTML", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        json({
          user: {
            messages: [
              { role: "assistant", content: "<img src=x onerror=alert(1)>" },
            ],
          },
        }),
      ),
    );
    render(
      <Provider store={createStore()}>
        <ContextPage />
      </Provider>,
    );
    await flush();
    expect(screen.getByText("<img src=x onerror=alert(1)>")).toBeTruthy();
    expect(within(document.body).queryByRole("img")).toBeNull();
  });
});
describe("coordinate mapping", () => {
  it.each([false, true])(
    "round trips the active touch region when cropped=%s",
    (cropped) => {
      const meta = {
        width: cropped ? 200 : 400,
        height: cropped ? 400 : 600,
        source_width: 400,
        source_height: 600,
        source_active_area: {
          x: 100,
          y: 100,
          width: 200,
          height: 400,
          valid: true,
        },
      };
      for (const point of [
        { x: 0, y: 0 },
        { x: 500, y: 500 },
        { x: 1000, y: 1000 },
      ]) {
        const pixel = normalizedToImage(point, meta),
          normalized = imageToNormalized(pixel, meta);
        expect(Math.abs(point.x - normalized.x)).toBeLessThanOrEqual(3);
        expect(Math.abs(point.y - normalized.y)).toBeLessThanOrEqual(3);
      }
    },
  );
  it("handles single pixel images and rejects invalid active areas", () => {
    expect(
      normalizedToImage({ x: 1000, y: 1000 }, { width: 1, height: 1 }),
    ).toEqual({ x: 0, y: 0 });
    expect(
      imageToNormalized(
        { x: 99, y: 199 },
        {
          width: 100,
          height: 200,
          source_active_area: { x: -1, y: 0, width: 0, height: 0, valid: true },
        },
      ),
    ).toEqual({ x: 1000, y: 1000 });
  });
});
