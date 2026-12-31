import { attachPreviewKeyboard } from "./previewKeyboard";
import type { Point } from "./coordinates";

export type Frame = {
  source: string;
  frame_seq: number;
  width: number;
  height: number;
  rendered: number;
};
type Pair = [Point, Point];
type Contacts = [Point] | Pair;
type Input = "touch" | "mouse" | "wheel" | "gesture";
type Callbacks = {
  frame: () => Frame | null;
  single: (action: object, frame: Frame) => Promise<boolean | undefined>;
  show: (points: Pair | null) => void;
  status: (message: string) => void;
  typing?: (active: boolean) => void;
};

const clamp = (v: number, min: number, max: number) =>
  Math.max(min, Math.min(v, max));

function gestureSocket(path: string) {
  const url = new URL("/api/coordinate-debug/" + path, location.href);
  url.protocol = location.protocol === "https:" ? "wss:" : "ws:";
  return new WebSocket(url);
}

// Keep DOWN and UP, but replace pending motion with the newest position.
// A failed gesture is never replayed, even when the transport is reused.
function openGesture(
  peer: string,
  initial: Contacts,
  view: Callbacks,
  done: (message: string, completed?: boolean) => void,
  socket = gestureSocket("ios-pinch"),
) {
  const single = initial.length === 1;
  let pending: Contacts | null = null;
  let heartbeat: ReturnType<typeof setTimeout>;
  let last = initial;
  const awaiting: string[] = [];
  let ending = false;
  let closed = false;
  let timeout: ReturnType<typeof setTimeout>;
  function close(message = "", completed = false) {
    if (closed) return;
    closed = true;
    clearTimeout(timeout);
    clearTimeout(heartbeat);
    if (!single || !completed) socket.close();
    done(message, completed);
  }
  function send(type: string, points: Contacts) {
    const frame = view.frame();
    if (
      !frame ||
      document.hidden ||
      performance.now() - frame.rendered > 2000
    ) {
      close("Gesture canceled. Wait for a fresh frame.");
      return;
    }
    const { source, frame_seq, width, height } = frame;
    last = points;
    clearTimeout(heartbeat);
    clearTimeout(timeout);
    timeout = setTimeout(expire, 2000);
    awaiting.push(type);
    socket.send(
      JSON.stringify({ peer, source, frame_seq, width, height, type, points }),
    );
  }
  function flush() {
    if (closed || !pending || socket.readyState !== WebSocket.OPEN) return;
    // A small pipeline avoids a full Wi-Fi round trip per movement. UP
    // supersedes any unsent move and never waits for another round trip.
    if (single ? !ending && awaiting.length >= 2 : awaiting.length > 0) return;
    const points = pending;
    pending = null;
    send(ending ? "up" : "move", points);
  }
  const expire = () => close("Gesture timed out. Start a new gesture.");
  timeout = setTimeout(expire, 2000);
  const begin = () => {
    if (closed) return;
    send("down", initial);
    flush();
  };
  socket.onopen = begin;
  socket.onmessage = ({ data }) => {
    if (closed) return;
    if (data !== awaiting.shift()) {
      close("Unexpected gesture response.");
      return;
    }
    if (data === "up") {
      close("Sent", true);
      return;
    }
    if (single && !pending && !awaiting.length) {
      // A stationary finger should stay down while fresh frames arrive.
      heartbeat = setTimeout(() => {
        if (!closed && !ending && !awaiting.length) send("move", last);
      }, 750);
    }
    flush();
  };
  socket.onclose = () =>
    close("Gesture interrupted. Check Bluetooth and the live screen.");
  if (socket.readyState === WebSocket.OPEN) begin();
  return {
    update(points: Contacts, finish = false) {
      if (ending || closed) return;
      ending = finish;
      pending = points;
      flush();
    },
    close,
  };
}

export function attachIOSGestures(
  canvas: HTMLCanvasElement,
  peer: string,
  view: Callbacks,
) {
  const listeners = new AbortController();
  const options = { signal: listeners.signal, passive: false };
  const fingers = new Map<number, Point>();
  let first: { id: number; at: number; point: Point; frame: Frame } | undefined;
  let pinch: ReturnType<typeof openGesture> | undefined;
  let pointer: ReturnType<typeof openGesture> | undefined;
  let channel: WebSocket | undefined;
  let touchDelay: ReturnType<typeof setTimeout>;
  let sending = false;
  const keyboard = attachPreviewKeyboard(
    canvas,
    peer,
    view,
    () => !!(sending || first || pointer || pinch),
  );
  let input: Input | undefined;
  let center: Point = { x: 500, y: 500 };
  let scale = 1;
  let pair: Pair;
  let timer: ReturnType<typeof setTimeout>;
  function position(e: { clientX: number; clientY: number }): Point {
    const r = canvas.getBoundingClientRect();
    return {
      x: clamp(Math.round((1000 * (e.clientX - r.left)) / r.width), 0, 1000),
      y: clamp(Math.round((1000 * (e.clientY - r.top)) / r.height), 0, 1000),
    };
  }
  function reset(message = "", completed = false) {
    clearTimeout(timer);
    clearTimeout(touchDelay);
    pointer = undefined;
    first = undefined;
    fingers.clear();
    input = undefined;
    pinch = undefined;
    view.show(null);
    if (message) view.status(message);
    keyboard.afterGesture(completed);
  }
  function cancel() {
    if (pointer) {
      pointer.close();
      channel = undefined;
    } else if (pinch) pinch.close();
    else reset();
  }
  function android(frame: Frame) {
    return frame.source === "adb" || frame.source === "projection";
  }
  function preparePointer() {
    if (!channel || channel.readyState > WebSocket.OPEN)
      channel = gestureSocket("android-pointer");
    return channel;
  }
  const frame = view.frame();
  if (frame && android(frame)) preparePointer();
  canvas.addEventListener(
    "pointerenter",
    () => {
      const current = view.frame();
      if (current && android(current) && !pointer) preparePointer();
    },
    options,
  );
  function startPointer() {
    clearTimeout(touchDelay);
    if (!first || pointer) return;
    const current = view.frame();
    if (
      !current ||
      document.hidden ||
      performance.now() - current.rendered > 2000 ||
      current.source !== first.frame.source ||
      current.width !== first.frame.width ||
      current.height !== first.frame.height
    ) {
      reset("Gesture canceled. Wait for a fresh frame.");
      return;
    }
    pointer = openGesture(peer, [first.point], view, reset, preparePointer());
    view.status("Touching…");
  }
  function begin(kind: Input, points: Pair) {
    clearTimeout(touchDelay);
    if (peer.startsWith("wda:")) {
      reset("Use the iPhone for pinch gestures.");
      return;
    }
    if (sending || pinch || keyboard.busy() || !view.frame()) return;
    input = kind;
    first = undefined;
    pair = points;
    pinch = openGesture(peer, points, view, reset);
    view.status("Pinching…");
    view.show(points);
  }
  function move(points: Pair) {
    if (
      !input ||
      !pinch ||
      (points[0].x === points[1].x && points[0].y === points[1].y)
    )
      return;
    pair = points;
    view.show(points);
    pinch.update(points);
  }
  function finish() {
    clearTimeout(timer);
    input = undefined;
    fingers.clear();
    pinch?.update(pair, true);
  }
  function simulated(kind: Exclude<Input, "touch">, origin: Point) {
    center = { x: clamp(origin.x, 150, 850), y: origin.y };
    scale = 1;
    begin(kind, contacts());
  }
  function contacts(): Pair {
    const radius = Math.round(
      clamp(120 * scale, 20, Math.min(center.x, 1000 - center.x)),
    );
    return [
      { x: center.x - radius, y: center.y },
      { x: center.x + radius, y: center.y },
    ];
  }
  function touchPair(): Pair {
    const [a, b] = fingers.values();
    return [a, b];
  }
  canvas.addEventListener(
    "pointerdown",
    (e) => {
      const frame = view.frame();
      if (
        !frame ||
        e.button !== 0 ||
        sending ||
        keyboard.busy() ||
        pointer ||
        performance.now() - frame.rendered > 2000
      )
        return;
      if (pinch) {
        if (input === "touch" && e.pointerType === "touch") cancel();
        return;
      }
      canvas.focus({ preventScroll: true });
      const point = position(e);
      if (e.pointerType === "touch") {
        if (!first && !e.isPrimary) return;
        fingers.set(e.pointerId, point);
        canvas.setPointerCapture(e.pointerId);
        if (fingers.size === 2) {
          begin("touch", touchPair());
          return;
        }
      } else {
        if (first) return;
        canvas.setPointerCapture(e.pointerId);
        if (e.altKey) {
          simulated("mouse", point);
          fingers.set(e.pointerId, point);
          return;
        }
      }
      first = { id: e.pointerId, at: performance.now(), point, frame };
      if (android(frame)) {
        // Only touch needs time to distinguish a second finger from a drag.
        if (e.pointerType === "touch")
          touchDelay = setTimeout(startPointer, 85);
        else startPointer();
      }
    },
    options,
  );
  function motion(e: PointerEvent) {
    if (first?.id === e.pointerId && android(first.frame)) {
      const point = position(e);
      if (
        !pointer &&
        Math.hypot(point.x - first.point.x, point.y - first.point.y) < 6
      )
        return;
      startPointer();
      pointer?.update([point]);
      return;
    }
    const start = fingers.get(e.pointerId);
    if (!start) return;
    const point = position(e);
    if (input === "mouse") {
      scale = Math.exp((point.x - start.x + (start.y - point.y)) * 0.004);
      move(contacts());
    } else if (e.pointerType === "touch") {
      fingers.set(e.pointerId, point);
      if (input === "touch") move(touchPair());
    }
  }
  canvas.addEventListener("pointermove", motion, options);
  canvas.addEventListener(
    "pointerup",
    (e) => {
      if (pinch) {
        if (fingers.has(e.pointerId)) {
          motion(e);
          finish();
        }
        return;
      }
      if (!first || first.id !== e.pointerId) return;
      if (android(first.frame)) {
        startPointer();
        first = undefined;
        fingers.clear();
        pointer?.update([position(e)], true);
        return;
      }
      const frame = view.frame();
      if (
        !frame ||
        document.hidden ||
        performance.now() - frame.rendered > 2000 ||
        frame.source !== first.frame.source ||
        frame.width !== first.frame.width ||
        frame.height !== first.frame.height ||
        frame.frame_seq < first.frame.frame_seq
      ) {
        reset("Gesture canceled. Wait for a fresh frame.");
        return;
      }
      const {
        point: { x, y },
        at,
      } = first;
      first = undefined;
      fingers.clear();
      const end = position(e);
      const distance =
        Math.hypot((x - end.x) * frame.width, (y - end.y) * frame.height) /
        1000;
      const type =
        distance > 12
          ? "swipe"
          : performance.now() - at >= 500
            ? "long_press"
            : "tap";
      sending = true;
      function settled(ok?: boolean) {
        sending = false;
        if (!listeners.signal.aborted) keyboard.afterGesture(ok === true);
      }
      void Promise.resolve(
        view.single(
          type === "swipe"
            ? { type, x, y, end_x: end.x, end_y: end.y }
            : { type, x, y },
          frame,
        ),
      ).then(settled, () => settled(false));
    },
    options,
  );
  for (const name of ["pointercancel", "lostpointercapture"] as const) {
    canvas.addEventListener(
      name,
      (e) => {
        if (first?.id === e.pointerId || fingers.has(e.pointerId)) cancel();
      },
      options,
    );
  }
  canvas.addEventListener(
    "wheel",
    (e) => {
      if (!e.ctrlKey) return;
      e.preventDefault();
      if (first || pointer || !e.deltaY || (pinch && input !== "wheel")) return;
      if (!pinch) simulated("wheel", position(e));
      const unit =
        e.deltaMode === 1 ? 16 : e.deltaMode === 2 ? canvas.clientHeight : 1;
      scale = clamp(scale * Math.exp(-e.deltaY * unit * 0.01), 1 / 6, 4);
      move(contacts());
      clearTimeout(timer);
      timer = setTimeout(finish, 200);
    },
    options,
  );
  // Safari exposes trackpad scale via GestureEvent rather than Ctrl+wheel.
  for (const name of ["gesturestart", "gesturechange", "gestureend"]) {
    canvas.addEventListener(
      name,
      (event) => {
        event.preventDefault();
        if (first || pointer || (pinch && input !== "gesture")) return;
        const e = event as MouseEvent & { scale: number };
        if (name === "gesturestart") simulated("gesture", position(e));
        if (input !== "gesture") return;
        if (Number.isFinite(e.scale) && e.scale > 0) {
          scale = e.scale;
          move(contacts());
        }
        if (name === "gestureend") finish();
      },
      options,
    );
  }
  window.addEventListener("blur", cancel, options);
  return () => {
    listeners.abort();
    keyboard.close();
    cancel();
    channel?.close();
  };
}
