import { afterEach, expect, it, vi } from "vitest";
import { attachIOSGestures } from "./iosGestures";

class Socket {
  static OPEN = 1;
  static latest: Socket;
  readyState = 0;
  events: { type: string; points: { x: number; y: number }[] }[] = [];
  constructor(public url: URL) {
    Socket.latest = this;
  }
  onopen!: () => void;
  onmessage!: (e: { data: string }) => void;
  open() {
    this.readyState = 1;
    this.onopen?.();
  }
  ack(data: string) {
    this.onmessage({ data });
  }
  send(body: string) {
    this.events.push(JSON.parse(body));
  }
  close = vi.fn();
}

let detach: () => void;
function setup(source = "sck", mouse = false) {
  vi.useFakeTimers();
  vi.stubGlobal("WebSocket", Socket);
  vi.spyOn(document, "hidden", "get").mockReturnValue(false);
  const canvas = document.createElement("canvas");
  canvas.setPointerCapture = vi.fn();
  canvas.getBoundingClientRect = () => new DOMRect(10, 20, 300, 600);
  let sequence = 38;
  const single = vi.fn();
  const show = vi.fn();
  detach = attachIOSGestures(canvas, "phone", {
    single,
    show,
    status: vi.fn(),
    frame: () => ({
      source,
      width: 592,
      height: 1280,
      rendered: performance.now(),
      frame_seq: sequence,
    }),
  });
  const pointer = (name: string, id: number, x: number, alt = false) => {
    const e = new MouseEvent("pointer" + name, {
      clientX: x + 10,
      clientY: 320,
      altKey: alt,
    });
    Object.assign(e, {
      pointerId: id,
      pointerType: mouse || alt ? "mouse" : "touch",
      isPrimary: id === 1,
    });
    canvas.dispatchEvent(e);
  };
  return {
    canvas,
    single,
    show,
    pointer,
    advance: () => {
      sequence += 60;
    },
  };
}
afterEach(() => {
  detach();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

it("uses a fresh release frame after a long press", () => {
  const { pointer, single, advance } = setup();
  pointer("down", 1, 120);
  vi.advanceTimersByTime(3000);
  advance();
  pointer("up", 1, 120);
  expect(single).toHaveBeenCalledWith(
    expect.objectContaining({ type: "long_press" }),
    expect.objectContaining({ frame_seq: 98 }),
  );
});

it("turns a second touch into a live pinch without a trailing tap or swipe", () => {
  const { pointer, single, show } = setup();
  pointer("down", 1, 120);
  pointer("down", 2, 180);
  const socket = Socket.latest;
  socket.open();
  pointer("move", 1, 60);
  pointer("move", 2, 240);
  expect(socket.events).toHaveLength(1);
  socket.ack("down");
  expect(socket.events[1]).toMatchObject({
    type: "move",
    points: [
      { x: 200, y: 500 },
      { x: 800, y: 500 },
    ],
  });
  pointer("up", 2, 240);
  pointer("up", 1, 60);
  socket.ack("move");
  expect(socket.events.map((e) => e.type)).toEqual(["down", "move", "up"]);
  socket.ack("up");
  expect(show).toHaveBeenLastCalledWith(null);
  expect(single).not.toHaveBeenCalled();
  pointer("down", 1, 150);
  pointer("up", 1, 150);
  expect(single).toHaveBeenCalledWith(
    { type: "tap", x: 500, y: 500 },
    expect.anything(),
  );
});
it("cancels both fingers on pointer loss, blur or unmount", () => {
  const { pointer, single } = setup();
  for (const abort of [
    () => pointer("cancel", 2, 200),
    () => window.dispatchEvent(new Event("blur")),
    () => detach(),
  ]) {
    pointer("down", 1, 100);
    pointer("down", 2, 200);
    const socket = Socket.latest;
    socket.open();
    abort();
    pointer("up", 1, 100);
    expect(socket.close).toHaveBeenCalledOnce();
    expect(single).not.toHaveBeenCalled();
  }
});
it("handles Ctrl+wheel without zooming the browser or stealing ordinary scroll", () => {
  const { canvas } = setup();
  const wheel = (ctrlKey: boolean) =>
    canvas.dispatchEvent(
      new WheelEvent("wheel", {
        cancelable: true,
        ctrlKey,
        deltaY: -60,
        clientX: 160,
        clientY: 320,
      }),
    );
  expect(wheel(false)).toBe(true);
  expect(wheel(true)).toBe(false);
  const socket = Socket.latest;
  socket.open();
  socket.ack("down");
  expect(socket.events[1].points[0].x).toBeLessThan(
    socket.events[0].points[0].x,
  );
  socket.ack("move");
  vi.advanceTimersByTime(250);
  expect(socket.events.at(-1)?.type).toBe("up");
});
it("preserves a quick Option drag even before the socket opens", () => {
  const { pointer, single } = setup();
  pointer("down", 1, 150, true);
  pointer("up", 1, 50, true);
  const socket = Socket.latest;
  socket.open();
  socket.ack("down");
  expect(socket.events.map((e) => e.type)).toEqual(["down", "up"]);
  expect(socket.events[1].points[1].x).toBeLessThan(
    socket.events[0].points[1].x,
  );
  expect(single).not.toHaveBeenCalled();
});
it("sends Safari gesture scale", () => {
  const { canvas } = setup();
  const gesture = (phase: string, scale: number) =>
    canvas.dispatchEvent(
      Object.assign(
        new MouseEvent("gesture" + phase, { clientX: 160, clientY: 320 }),
        { scale },
      ),
    );
  gesture("start", 1);
  const socket = Socket.latest;
  socket.open();
  gesture("change", 2);
  socket.ack("down");
  expect(socket.events[1].points).toEqual([
    { x: 260, y: 500 },
    { x: 740, y: 500 },
  ]);
  gesture("end", 2);
  socket.ack("move");
  expect(socket.events.at(-1)?.type).toBe("up");
});

it("streams Android mouse input before release and coalesces backlogged moves", () => {
  const { pointer, single } = setup("adb", true);
  const socket = Socket.latest;
  expect(socket.url.pathname).toBe("/api/coordinate-debug/android-pointer");
  socket.open();
  expect(socket.events).toEqual([]);
  pointer("down", 1, 60);
  pointer("move", 1, 90);
  pointer("move", 1, 150);
  pointer("move", 1, 180);
  expect(socket.events.map((e) => e.type)).toEqual(["down", "move"]);
  socket.ack("down");
  expect(socket.events[2]).toMatchObject({
    type: "move",
    points: [{ x: 600, y: 500 }],
  });
  pointer("move", 1, 210);
  pointer("up", 1, 240);
  expect(socket.events[3]).toMatchObject({
    type: "up",
    points: [{ x: 800, y: 500 }],
  });
  socket.ack("move");
  socket.ack("move");
  socket.ack("up");
  expect(socket.close).not.toHaveBeenCalled();
  pointer("down", 1, 60);
  expect(Socket.latest).toBe(socket);
  expect(socket.events[4].type).toBe("down");
  expect(single).not.toHaveBeenCalled();
});

it("keeps a stationary Android touch alive and cancels it on blur", () => {
  const { pointer } = setup("projection");
  pointer("down", 1, 100);
  vi.advanceTimersByTime(100);
  const socket = Socket.latest;
  socket.open();
  socket.ack("down");
  vi.advanceTimersByTime(800);
  expect(socket.events[1].points).toEqual(socket.events[0].points);
  window.dispatchEvent(new Event("blur"));
  socket.ack("move");
  vi.advanceTimersByTime(3000);
  expect(socket.close).toHaveBeenCalledOnce();
  expect(socket.events).toHaveLength(2);
});

it("retains quick Android taps and defers touch presses for pinch recognition", () => {
  const { pointer, single } = setup("adb");
  pointer("down", 1, 100);
  pointer("up", 1, 100);
  const tap = Socket.latest;
  tap.open();
  tap.ack("down");
  expect(tap.events.map((e) => e.type)).toEqual(["down", "up"]);
  tap.ack("up");
  pointer("down", 1, 100);
  pointer("down", 2, 200);
  vi.advanceTimersByTime(150);
  const pinch = Socket.latest;
  expect(pinch.url.pathname).toBe("/api/coordinate-debug/ios-pinch");
  pinch.open();
  expect(pinch.events[0].points).toHaveLength(2);
  expect(single).not.toHaveBeenCalled();
});
