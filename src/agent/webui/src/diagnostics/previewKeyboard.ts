import { sendIOSControl } from "./IOSControl";
import type { Frame } from "./iosGestures";

const keys: Record<string, string> = {
  Enter: "enter",
  Backspace: "backspace",
  Delete: "delete",
  Tab: "tab",
  ArrowLeft: "left",
  ArrowRight: "right",
  ArrowUp: "up",
  ArrowDown: "down",
  Home: "home",
  End: "end",
  PageUp: "pageup",
  PageDown: "pagedown",
};
type Action =
  | { type: "keyboard_text"; text: string }
  | { type: "keyboard_tap"; keys: string[] };
type Callbacks = {
  frame: () => Frame | null;
  status: (message: string) => void;
  typing?: (active: boolean) => void;
};

// Keep input scoped to the focused preview. There is at most one request
// in flight. Do not replay uncertain input, including after a focus change.
export function attachPreviewKeyboard(
  canvas: HTMLCanvasElement,
  peer: string,
  view: Callbacks,
  touching: () => boolean,
) {
  const wda = peer.startsWith("wda:");
  const events = new AbortController();
  const options = { signal: events.signal };
  const queue: Action[] = [];
  let request: AbortController | undefined;
  let origin: Frame | null = null;

  function cancel() {
    queue.length = 0;
    origin = null;
    request?.abort();
    request = undefined;
    view.typing?.(false);
  }
  function focused() {
    return !document.hidden && document.activeElement === canvas;
  }
  async function flush() {
    if (request || !queue.length || touching()) return;
    const frame = view.frame();
    if (
      !focused() ||
      !frame ||
      !origin ||
      performance.now() - frame.rendered > 2000 ||
      frame.width !== origin.width ||
      frame.height !== origin.height ||
      frame.source !== origin.source ||
      frame.frame_seq < origin.frame_seq
    ) {
      cancel();
      view.status("Keyboard paused. Click a fresh phone frame.");
      return;
    }
    const { source, frame_seq, width, height } = frame;
    request = new AbortController();
    const current = request;
    const timeout = setTimeout(() => current.abort(), wda ? 32000 : 8000);
    view.typing?.(true);
    view.status("Typing…");
    try {
      const result = await sendIOSControl(current.signal, {
        ...queue.shift(),
        peer,
        source,
        frame_seq,
        width,
        height,
      });
      if (request !== current) return;
      if (!result.ok) {
        cancel();
        view.status(result.error || "Keyboard input failed.");
        return;
      }
      request = undefined;
      if (queue.length) void flush();
      else {
        origin = null;
        view.typing?.(false);
        view.status("Sent");
      }
    } catch {
      if (request === current) {
        cancel();
        view.status("Input outcome unknown. Check the phone before retrying.");
      }
    } finally {
      clearTimeout(timeout);
    }
  }
  function enqueue(actions: Action[]) {
    const frame = view.frame();
    if (!frame || performance.now() - frame.rendered > 2000) {
      view.status("Keyboard paused. Click a fresh phone frame.");
      return;
    }
    if (queue.length + actions.length > 16) {
      view.status("Keyboard busy. Wait before typing more.");
      return;
    }
    origin ??= frame;
    queue.push(...actions);
    void flush();
  }
  const unsupported = wda
    ? "Use the text box for an input method."
    : "Use an English keyboard here. Enter other text with the phone keyboard.";
  function text(value: string) {
    if (wda) {
      if (!value || value.length > 512) {
        view.status("Paste up to 512 characters at a time.");
        return;
      }
      const tail = queue.at(-1);
      if (
        tail?.type === "keyboard_text" &&
        tail.text.length + value.length <= 512
      )
        tail.text += value;
      else enqueue([{ type: "keyboard_text", text: value }]);
      return;
    }
    if (!value || /[^ -~]/.test(value)) {
      view.status(unsupported);
      return;
    }
    if (value.length > 128) {
      view.status("Paste up to 128 ASCII characters at a time.");
      return;
    }
    const tail = queue.at(-1);
    if (
      tail?.type === "keyboard_text" &&
      tail.text.length + value.length <= 16
    ) {
      tail.text += value;
      return;
    }
    const parts: Action[] = [];
    for (let at = 0; at < value.length; at += 16)
      parts.push({ type: "keyboard_text", text: value.slice(at, at + 16) });
    enqueue(parts);
  }
  canvas.addEventListener(
    "keydown",
    (e) => {
      if (!focused()) return;
      if (e.key === "Escape") {
        canvas.blur();
        return;
      }
      if (
        e.isComposing ||
        e.keyCode === 229 ||
        e.key === "Dead" ||
        e.key === "Process"
      ) {
        view.status(unsupported);
        return;
      }
      // Leave browser and OS shortcuts local. Explicit paste has its own event.
      if (e.altKey || e.ctrlKey || e.metaKey) return;
      if (e.key.length === 1) {
        e.preventDefault();
        text(e.key);
        return;
      }
      const key = keys[e.key];
      if (!key) return;
      e.preventDefault();
      if (
        wda &&
        (e.shiftKey || !["enter", "tab", "backspace", "delete"].includes(key))
      ) {
        view.status("WDA supports Enter, Tab and Backspace.");
        return;
      }
      enqueue([
        { type: "keyboard_tap", keys: e.shiftKey ? ["shift", key] : [key] },
      ]);
    },
    options,
  );
  canvas.addEventListener(
    "paste",
    (e) => {
      if (!focused()) return;
      e.preventDefault();
      text(e.clipboardData?.getData("text/plain") || "");
    },
    options,
  );
  canvas.addEventListener("blur", cancel, options);
  window.addEventListener("blur", cancel, options);
  document.addEventListener("visibilitychange", cancel, options);
  return {
    busy: () => !!request,
    afterGesture(ok: boolean) {
      if (!ok) cancel();
      else void flush();
    },
    close() {
      events.abort();
      cancel();
    },
  };
}
