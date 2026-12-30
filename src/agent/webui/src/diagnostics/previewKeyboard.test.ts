import { afterEach, expect, it, vi } from "vitest";
import { attachIOSGestures } from "./iosGestures";
import { sendIOSControl } from "./IOSControl";

vi.mock("./IOSControl", () => ({ sendIOSControl: vi.fn() }));
const send = vi.mocked(sendIOSControl);
let detach: () => void;

class Socket {
  static OPEN = 1;
  static latest: Socket;
  readyState = 1;
  constructor() {
    Socket.latest = this;
  }
  send = vi.fn();
  close = vi.fn();
  onmessage!: (e: { data: string }) => void;
  ack(data: string) {
    this.onmessage({ data });
  }
}
function setup(source = "adb") {
  vi.stubGlobal("WebSocket", Socket);
  vi.spyOn(document, "hidden", "get").mockReturnValue(false);
  const canvas = document.createElement("canvas");
  canvas.tabIndex = 0;
  document.body.append(canvas);
  canvas.getBoundingClientRect = () => new DOMRect(0, 0, 300, 600);
  canvas.setPointerCapture = vi.fn();
  const frame = {
    source,
    frame_seq: 42,
    width: 1200,
    height: 2608,
    rendered: performance.now(),
  };
  const status = vi.fn();
  send.mockResolvedValue({ ok: true });
  const single = vi.fn();
  detach = attachIOSGestures(canvas, "phone", {
    frame: () => frame,
    single,
    show: vi.fn(),
    status,
  });
  const key = (key: string, init: KeyboardEventInit = {}) =>
    canvas.dispatchEvent(
      new KeyboardEvent("keydown", { key, cancelable: true, ...init }),
    );
  const pointer = (type: string) =>
    canvas.dispatchEvent(
      Object.assign(
        new MouseEvent("pointer" + type, { clientX: 60, clientY: 120 }),
        { pointerType: "mouse", pointerId: 1 },
      ),
    );
  const paste = (s: string) =>
    canvas.dispatchEvent(
      Object.assign(new Event("paste", { cancelable: true }), {
        clipboardData: { getData: () => s },
      }),
    );
  return { single, canvas, key, frame, status, pointer, paste };
}
afterEach(() => {
  detach();
  document.body.replaceChildren();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  send.mockReset();
});

it("focuses the phone on click and queues keystrokes until touch release", async () => {
  const { canvas, key, pointer, frame } = setup();
  key("x");
  expect(send).not.toHaveBeenCalled();
  pointer("down");
  pointer("up");
  expect(document.activeElement).toBe(canvas);
  key("A");
  key("b");
  key(" ");
  key("Backspace");
  key("Enter");
  expect(send).not.toHaveBeenCalled();
  Socket.latest.ack("down");
  frame.frame_seq++;
  Socket.latest.ack("up");
  await vi.waitFor(() => expect(send).toHaveBeenCalledTimes(3));
  expect(send.mock.calls.map((c) => c[1])).toMatchObject([
    {
      type: "keyboard_text",
      peer: "phone",
      source: "adb",
      width: 1200,
      height: 2608,
      frame_seq: 43,
      text: "Ab ",
    },
    { type: "keyboard_tap", keys: ["backspace"] },
    { type: "keyboard_tap", keys: ["enter"] },
  ]);
});

it.each([true, false])(
  "waits for iOS release acknowledgement before typing (success %s)",
  async (ok) => {
    const { key, pointer, frame, single } = setup("sck");
    let finish!: (ok: boolean) => void;
    const result = new Promise<boolean>((resolve) => {
      finish = resolve;
    });
    single.mockReturnValue(result);
    pointer("down");
    key("a");
    frame.frame_seq += 50;
    pointer("up");
    key("b");
    expect(single).toHaveBeenCalledOnce();
    expect(send).not.toHaveBeenCalled();
    finish(ok);
    await result;
    if (ok)
      expect(send.mock.calls[0][1]).toMatchObject({
        text: "ab",
        frame_seq: 92,
      });
    else {
      expect(send).not.toHaveBeenCalled();
      key("c");
      expect(send.mock.calls[0][1]).toMatchObject({ text: "c" });
    }
  },
);

it("bounds paste, preserves order and leaves local shortcuts alone", async () => {
  const { canvas, key, paste, status } = setup();
  canvas.focus();
  expect(key("v", { metaKey: true })).toBe(true);
  key("中", { isComposing: true });
  paste("x".repeat(129));
  expect(status).toHaveBeenCalledWith(expect.stringContaining("128"));
  paste("first\nsecond");
  expect(send).not.toHaveBeenCalled();
  paste("0123456789abcdefg");
  key("ArrowLeft", { shiftKey: true });
  expect(send).toHaveBeenCalledOnce();
  await vi.waitFor(() => expect(send).toHaveBeenCalledTimes(3));
  expect(send.mock.calls.map((c) => c[1])).toMatchObject([
    { text: "0123456789abcdef" },
    { text: "g" },
    { keys: ["shift", "left"] },
  ]);
});

it("drops pending keys on Escape and does not forward unrelated typing", async () => {
  const { canvas, key } = setup();
  canvas.focus();
  key("a");
  key("b");
  key("Escape");
  key("x");
  await Promise.resolve();
  expect(send).toHaveBeenCalledOnce();
  expect(send.mock.calls[0][0].aborted).toBe(true);
  expect(document.activeElement).not.toBe(canvas);
});

it("does not retry uncertain input or forward keys after a stale frame", async () => {
  const { canvas, key, frame, status } = setup();
  canvas.focus();
  send.mockResolvedValueOnce({ ok: false, error: "Device busy" });
  key("a");
  key("Enter");
  await vi.waitFor(() => expect(status).toHaveBeenCalledWith("Device busy"));
  frame.rendered -= 3000;
  key("x");
  expect(send).toHaveBeenCalledOnce();
});
