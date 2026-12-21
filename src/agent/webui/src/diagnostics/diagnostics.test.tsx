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
import * as coordinates from "./coordinates";
import { contextAtom } from "./model";
import {
  imageToNormalized,
  normalizedToImage,
  providerScreenshot,
} from "./coordinates";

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
      vi.stubGlobal(
        "fetch",
        vi.fn(async (url: string) => {
          if (url === "/api/providers/screenshot")
            return json({
              ok: true,
              data: { image: "preview", meta: { width: 100, height: 200 } },
            });
          if (failure === "network") throw new TypeError("Offline");
          return json({
            ok: true,
            screenshot: { data: "invalid", format: "png" },
          });
        }),
      );
      render(
        <Provider store={createStore()}>
          <CoordinatePanel active />
        </Provider>,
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
      expect(
        screen.getByText(
          failure === "decode"
            ? /Action sent, but screenshot refresh failed/
            : /Action outcome is unknown/,
        ),
      ).toBeTruthy();
    },
  );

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
      vi.fn(async () =>
        json({
          ok: true,
          data: { image: "preview", meta: { width: 100, height: 200 } },
        }),
      ),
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
  it("handles single pixel images, rejects invalid active areas and converts provider metadata", () => {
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
    const result = providerScreenshot({
      ok: true,
      data: {
        image: "png",
        meta: {
          width: 200,
          height: 400,
          source_width: 400,
          source_height: 600,
          crop_x: 100,
          crop_y: 100,
          crop_width: 200,
          crop_height: 400,
          pixel_format: "png",
        },
      },
    });
    expect(imageToNormalized({ x: 0, y: 0 }, result)).toEqual({ x: 0, y: 0 });
    expect(() =>
      providerScreenshot({
        ok: false,
        error: { message: "Device disconnected" },
      }),
    ).toThrow("Device disconnected");
  });
});
