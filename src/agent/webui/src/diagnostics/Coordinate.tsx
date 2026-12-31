import { sendIOSControl, useIOSControl } from "./IOSControl";
import { Loading } from "../ui/Loading";
import { atom } from "jotai/vanilla";
import { useAtom } from "jotai";
import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { readJSON } from "../api/polling";
import {
  clamp,
  decodeImage,
  imageToNormalized,
  normalizedToImage,
  type Point,
  type ScreenshotMeta,
  type ScreenshotResult,
} from "./coordinates";

const coordinateAtom = atom({
  x: "",
  y: "",
  action: "tap",
  crop: true,
  grounding: false,
  confidence: "",
  auto: false,
  marker: null as Point | null,
  clicked: null as Point | null,
});
const pointLabel = (point: Point | null) =>
  point ? `X: ${point.x}, Y: ${point.y}` : "-";

function captureOptions(
  state: { crop: boolean; grounding: boolean; confidence: string },
  grounding = state.grounding,
) {
  const confidence =
    grounding && state.confidence.trim() !== ""
      ? Number(state.confidence)
      : undefined;
  if (confidence !== undefined && !(confidence >= 0 && confidence <= 1))
    return null;
  return { crop_black_bars: state.crop, grounding, confidence };
}

function captureStatus(message: string, result: ScreenshotResult) {
  const grounding = result.grounding;
  if (!grounding) return message;
  if (grounding.error) return `Plain screenshot. ${grounding.error}`;
  const count = grounding.elements.length;
  const threshold =
    result.confidence === undefined ? "" : ` at ${result.confidence}`;
  return `${message} · ${count} ${count === 1 ? "box" : "boxes"}${threshold}`;
}

export function CoordinatePanel({ active }: { active: boolean }) {
  const ios = document.body.dataset.iosCapture === "true";
  const [state, setState] = useAtom(coordinateAtom);
  const options = captureOptions(state);
  const [frame, setFrame] = useState<{
    image: HTMLImageElement;
    meta: ScreenshotMeta;
  } | null>(null);
  const control = useIOSControl(
    ios && active && !!frame?.meta.frame_seq,
    frame?.meta.capture_backend,
    !!frame && frame.meta.width < frame.meta.height,
    active,
  );
  const [status, setStatus] = useState("");
  const [tapStatus, setTapStatus] = useState("");
  const [busy, setBusy] = useState("");
  const [drag, setDrag] = useState(false);
  const canvas = useRef<HTMLCanvasElement>(null),
    input = useRef<HTMLInputElement>(null);
  const operation = useRef<{
    controller: AbortController;
    kind: string;
    timeout?: ReturnType<typeof setTimeout>;
  } | null>(null);
  const mounted = useRef(true);
  const current = useRef({ state, active, frame });
  current.current = { state, active, frame };
  const patch = useCallback(
    (value: Partial<typeof state>) => setState((old) => ({ ...old, ...value })),
    [setState],
  );
  const cancel = useCallback(() => {
    const previous = operation.current;
    clearTimeout(previous?.timeout);
    operation.current?.controller.abort();
    operation.current = null;
    setBusy("");
    if (previous?.kind === "action")
      setTapStatus(
        "Action response canceled. Capture the screen to check the result.",
      );
    else if (previous) setStatus("Capture paused");
  }, []);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      clearTimeout(operation.current?.timeout);
      operation.current?.controller.abort();
      operation.current = null;
    };
  }, []);
  const load = useCallback(
    async (
      imageURL: string,
      meta: Partial<ScreenshotMeta>,
      signal: AbortSignal,
    ) => {
      const image = await decodeImage(imageURL, signal);
      signal.throwIfAborted();
      if (!mounted.current) return;
      patch({ clicked: null });
      setFrame({
        image,
        meta: {
          ...meta,
          width: image.naturalWidth,
          height: image.naturalHeight,
        },
      });
    },
    [patch],
  );
  const capture = useCallback(
    async (enabled?: boolean) => {
      if (operation.current || !current.current.active || document.hidden)
        return;
      const options = captureOptions(current.current.state, enabled);
      if (!options) return;
      const controller = new AbortController();
      operation.current = { controller, kind: "capture" };
      setBusy("capture");
      setStatus("Capturing...");
      const timeout = setTimeout(
        () => controller.abort(new Error("Capture timed out")),
        options.grounding ? 45000 : 10000,
      );
      operation.current.timeout = timeout;
      try {
        const result = await readJSON<ScreenshotResult>(
          "/api/debug/coordinate/screenshot",
          controller.signal,
          {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify(
              ios ? { ...options, crop_black_bars: false } : options,
            ),
          },
        );
        await load(
          `data:image/${result.format || "jpeg"};base64,${result.data}`,
          result,
          controller.signal,
        );
        if (operation.current?.controller === controller)
          setStatus(captureStatus("Device screen loaded", result));
      } catch (error) {
        if (operation.current?.controller === controller && mounted.current) {
          if (ios) setFrame(null);
          setStatus(
            ios
              ? "No phone frame. Check Aico App and the board receiver."
              : `Capture failed: ${error instanceof Error ? error.message : error}`,
          );
        }
      } finally {
        clearTimeout(timeout);
        if (operation.current?.controller === controller) {
          operation.current = null;
          if (mounted.current) setBusy("");
        }
      }
    },
    [load, ios],
  );
  useEffect(() => {
    if (!active) cancel();
    const visibility = () => {
      if (document.hidden) cancel();
      else if (current.current.active && current.current.state.auto)
        void capture();
    };
    document.addEventListener("visibilitychange", visibility);
    const timer =
      active && state.auto
        ? setInterval(() => void capture(), 2000)
        : undefined;
    return () => {
      clearInterval(timer);
      document.removeEventListener("visibilitychange", visibility);
    };
  }, [active, state.auto, capture, cancel]);
  const file = useCallback(
    async (file: Blob) => {
      if (!file.type.startsWith("image/")) {
        setStatus("Choose an image file.");
        return;
      }
      if (operation.current?.kind === "action") return;
      cancel();
      const controller = new AbortController();
      operation.current = { controller, kind: "upload" };
      setBusy("upload");
      const url = URL.createObjectURL(file);
      try {
        await load(url, {}, controller.signal);
        if (operation.current?.controller === controller) {
          patch({ marker: null, clicked: null, x: "", y: "" });
          setStatus("Local image loaded");
        }
      } catch (error) {
        if (!controller.signal.aborted && mounted.current)
          setStatus(String(error));
      } finally {
        URL.revokeObjectURL(url);
        if (operation.current?.controller === controller) {
          operation.current = null;
          if (mounted.current) setBusy("");
        }
      }
    },
    [cancel, load, patch],
  );
  useEffect(() => {
    if (!active) return;
    const paste = (event: ClipboardEvent) => {
      const image = Array.from(event.clipboardData?.files || []).find((item) =>
        item.type.startsWith("image/"),
      );
      if (image) {
        event.preventDefault();
        void file(image);
      }
    };
    const key = (event: KeyboardEvent) => {
      if (event.key === "Escape")
        patch({ marker: null, clicked: null, x: "", y: "" });
    };
    document.addEventListener("paste", paste);
    document.addEventListener("keydown", key);
    return () => {
      document.removeEventListener("paste", paste);
      document.removeEventListener("keydown", key);
    };
  }, [active, file, patch]);
  const marker = useMemo(
    () =>
      frame && state.marker
        ? normalizedToImage(state.marker, frame.meta)
        : null,
    [frame, state.marker],
  );
  useLayoutEffect(() => {
    const target = canvas.current;
    if (!target || !frame) return;
    target.width = frame.image.naturalWidth;
    target.height = frame.image.naturalHeight;
    const context = target.getContext("2d");
    if (!context) return;
    context.drawImage(frame.image, 0, 0);
    if (marker) {
      const { x, y } = marker;
      context.strokeStyle = "#f18a8a";
      context.lineWidth = 3;
      context.beginPath();
      context.moveTo(x - 15, y);
      context.lineTo(x + 15, y);
      context.moveTo(x, y - 15);
      context.lineTo(x, y + 15);
      context.stroke();
      context.beginPath();
      context.arc(x, y, 10, 0, 2 * Math.PI);
      context.stroke();
      context.fillStyle = "#f18a8a";
      context.beginPath();
      context.arc(x, y, 3, 0, 2 * Math.PI);
      context.fill();
    }
  }, [frame, marker]);
  function point() {
    const x = Number(state.x),
      y = Number(state.y);
    return state.x.trim() &&
      state.y.trim() &&
      Number.isInteger(x) &&
      Number.isInteger(y) &&
      x >= 0 &&
      x <= 1000 &&
      y >= 0 &&
      y <= 1000
      ? { x, y }
      : null;
  }
  function show() {
    const value = point();
    if (value) patch({ marker: value });
    else setTapStatus("Enter valid coordinates (0–1000).");
    return value;
  }
  async function action() {
    const value = show();
    if (!value || !options || busy === "action" || (ios && !control.peer))
      return;
    cancel();
    const controller = new AbortController();
    operation.current = { controller, kind: "action" };
    setBusy("action");
    setTapStatus("Sending action...");
    const timeout = setTimeout(
      () => controller.abort(new Error("Action timed out")),
      state.grounding || control.wda ? 55000 : 20000,
    );
    operation.current.timeout = timeout;
    let acknowledged = false;
    let rejected = false;
    try {
      const data = ios
        ? await sendIOSControl(controller.signal, {
            ...options,
            crop_black_bars: false,
            ...value,
            type: state.action,
            refresh: true,
            peer: control.peer,
            source: frame?.meta.capture_backend,
            frame_seq: frame?.meta.frame_seq,
            width: frame?.meta.source_width,
            height: frame?.meta.source_height,
          })
        : await readJSON<{
            ok: boolean;
            error?: string;
            screenshot?: ScreenshotResult;
          }>("/api/debug/coordinate/tap", controller.signal, {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({
              ...value,
              type: state.action,
              ...options,
            }),
          });
      rejected = data.ok === false;
      acknowledged = data.ok === true;
      if (!data.ok || !data.screenshot?.data)
        throw new Error(data.error || "Incomplete response");
      await load(
        `data:image/${data.screenshot.format || "jpeg"};base64,${data.screenshot.data}`,
        data.screenshot,
        controller.signal,
      );
      if (operation.current?.controller === controller) {
        setStatus(
          captureStatus("Screen refreshed after action", data.screenshot),
        );
        setTapStatus(
          `${({ tap: "Tap", double_tap: "Double tap", long_press: "Long press" } as Record<string, string>)[state.action]} sent; screen refreshed`,
        );
      }
    } catch (error) {
      if (
        ios &&
        operation.current?.controller === controller &&
        mounted.current
      )
        setFrame(null);
      if (operation.current?.controller === controller && mounted.current)
        setTapStatus(
          acknowledged
            ? `Action sent, but screenshot refresh failed: ${error instanceof Error ? error.message : error}. Capture the screen before sending another action.`
            : rejected
              ? `Action rejected: ${error instanceof Error ? error.message : error}`
              : "Action outcome is unknown. Capture the screen before retrying.",
        );
    } finally {
      clearTimeout(timeout);
      if (operation.current?.controller === controller) {
        operation.current = null;
        if (mounted.current) setBusy("");
      }
    }
  }
  const meta = frame?.meta,
    adb = meta?.adb_device;
  const deviceName = adb?.name || adb?.serial || "-";
  const deviceLabel = adb
    ? `${deviceName}${adb.serial && adb.serial !== deviceName ? ` (${adb.serial})` : ""}${adb.state ? ` / ${adb.state}` : ""}`
    : "-";
  return (
    <>
      <aside className="debug-controls" aria-label="Coordinate controls">
        <section className="debug-card">
          <h2>{ios ? "phone · Screen sharing" : "Screenshot"}</h2>
          <button
            type="button"
            className="debug-button primary"
            disabled={Boolean(busy) || !options}
            onClick={() => void capture()}
          >
            Capture device screen
          </button>
          <label className="debug-check">
            <input
              type="checkbox"
              checked={!ios && state.crop}
              disabled={ios || busy === "action"}
              onChange={(event) => {
                cancel();
                patch({ crop: event.currentTarget.checked });
              }}
            />{" "}
            Crop black bars
          </label>
          <label className="debug-check">
            <input
              type="checkbox"
              checked={state.grounding}
              disabled={busy === "action"}
              onChange={(event) => {
                const grounding = event.currentTarget.checked;
                cancel();
                patch({ grounding });
                if (frame?.meta.source_width) void capture(grounding);
              }}
            />{" "}
            Grounding (numbered boxes)
          </label>
          {state.grounding && (
            <div className="debug-field">
              <label htmlFor="groundingConfidence">
                Confidence threshold (0–1)
              </label>
              <input
                id="groundingConfidence"
                type="number"
                min="0"
                max="1"
                step="0.01"
                placeholder="Agent default"
                disabled={busy === "action"}
                value={state.confidence}
                aria-invalid={!options}
                onChange={(event) =>
                  patch({ confidence: event.currentTarget.value })
                }
                onKeyDown={(event) => {
                  if (event.key === "Enter") void capture();
                }}
              />
              {!options && (
                <div className="debug-status" role="alert">
                  Enter a value from 0 to 1, or clear it for the default.
                </div>
              )}
            </div>
          )}
          <label className="debug-check">
            <input
              type="checkbox"
              checked={state.auto}
              onChange={(event) => patch({ auto: event.currentTarget.checked })}
            />{" "}
            Auto-refresh every 2 seconds
          </label>
          <div className="debug-status" role={busy ? undefined : "status"}>
            {busy ? (
              <Loading
                label={
                  busy === "action"
                    ? "Sending device action"
                    : "Loading screenshot"
                }
                variant="line"
              />
            ) : (
              status
            )}
          </div>
          <button
            type="button"
            className={`debug-upload${drag ? " drag-over" : ""}`}
            aria-label="Upload a screenshot"
            disabled={busy === "action"}
            onClick={() => input.current?.click()}
            onDragOver={(event) => {
              event.preventDefault();
              setDrag(true);
            }}
            onDragLeave={() => setDrag(false)}
            onDrop={(event) => {
              event.preventDefault();
              setDrag(false);
              if (event.dataTransfer.files[0])
                void file(event.dataTransfer.files[0]);
            }}
          >
            <span>Click or drop an image here</span>
            <span className="debug-hint">Or paste with Ctrl/Cmd+V</span>
          </button>
          <input
            type="file"
            className="hidden-input"
            ref={input}
            accept="image/*"
            aria-label="Screenshot file"
            onChange={(event) => {
              if (event.currentTarget.files?.[0])
                void file(event.currentTarget.files[0]);
              event.currentTarget.value = "";
            }}
          />
        </section>
        <section className="debug-card">
          <h2>Normalized coordinates · 0–1000</h2>
          {(["x", "y"] as const).map((axis) => (
            <div className="debug-field" key={axis}>
              <label htmlFor={`coord${axis}`}>
                {axis.toUpperCase()} coordinate
              </label>
              <input
                id={`coord${axis}`}
                type="number"
                min="0"
                max="1000"
                placeholder="0–1000"
                value={state[axis]}
                onChange={(event) =>
                  patch({ [axis]: event.currentTarget.value })
                }
              />
            </div>
          ))}
          <div className="debug-field">
            <label htmlFor="tapType">Action</label>
            <select
              id="tapType"
              value={state.action}
              onChange={(event) => patch({ action: event.currentTarget.value })}
            >
              <option value="tap">Tap</option>
              <option value="double_tap">Double tap</option>
              <option value="long_press">Long press</option>
            </select>
          </div>
          {(ios || control.wda) && control.toggle}
          {control.alert}
          <button className="debug-button" disabled={!frame} onClick={show}>
            Show marker
          </button>
          <button
            className="debug-button primary"
            disabled={
              (ios && !control.peer) || !frame || busy === "action" || !options
            }
            onClick={() => void action()}
          >
            Send action
          </button>
          <button
            className="debug-button"
            disabled={!frame}
            onClick={() => {
              patch({ marker: null, clicked: null, x: "", y: "" });
              setTapStatus("");
            }}
          >
            Clear marker
          </button>
          <div className="debug-status" role="status">
            {tapStatus}
          </div>
        </section>
        <a className="debug-preview-link" href="/video-preview">
          <svg viewBox="0 0 24 24" aria-hidden="true">
            <rect x="3" y="5" width="13" height="14" rx="3" />
            <path d="m16 10 5-3v10l-5-3" />
          </svg>
          <span>Open video preview</span>
          <svg viewBox="0 0 24 24" aria-hidden="true">
            <path d="M5 12h14m-6-6 6 6-6 6" />
          </svg>
        </a>
      </aside>
      <section className="debug-workspace" aria-label="Screenshot preview">
        <p className="debug-intro">
          Capture or upload a screenshot, then click it to inspect normalized
          coordinates.
        </p>
        {!frame && busy && (
          <Loading label="Loading screenshot preview" lines={6} />
        )}
        {frame && (
          <>
            <div className="debug-canvas">
              <canvas
                aria-label="Device screenshot"
                ref={canvas}
                onClick={(event) => {
                  const rect = event.currentTarget.getBoundingClientRect();
                  const clicked = {
                    x: clamp(
                      Math.round(
                        ((event.clientX - rect.left) *
                          frame.image.naturalWidth) /
                          rect.width,
                      ),
                      frame.image.naturalWidth - 1,
                    ),
                    y: clamp(
                      Math.round(
                        ((event.clientY - rect.top) *
                          frame.image.naturalHeight) /
                          rect.height,
                      ),
                      frame.image.naturalHeight - 1,
                    ),
                  };
                  const normalized = imageToNormalized(clicked, frame.meta);
                  patch({
                    clicked,
                    marker: normalized,
                    x: String(normalized.x),
                    y: String(normalized.y),
                  });
                }}
              />
            </div>
            <div className="debug-card debug-info">
              <h2>Capture details</h2>
              {[
                [
                  "Image size",
                  `${frame.image.naturalWidth} × ${frame.image.naturalHeight} px`,
                ],
                [
                  ios ? "Shared frame size" : "Original screen size",
                  `${meta?.original_screen_width_pixels || meta?.source_width || meta?.width} × ${meta?.original_screen_height_pixels || meta?.source_height || meta?.height} px`,
                ],
                [
                  "Capture backend",
                  meta?.capture_backend === "sck"
                    ? "ScreenCaptureKit"
                    : meta?.capture_backend === "replaykit"
                      ? "ReplayKit"
                      : meta?.capture_backend || "-",
                ],
                ...(ios ? [] : [["ADB device", deviceLabel]]),
                ["Clicked pixel", pointLabel(state.clicked)],
                ["Normalized coordinates", pointLabel(state.marker)],
                ["Marker pixel", pointLabel(marker)],
              ].map(([name, value]) => (
                <div className="debug-info-item" key={name}>
                  <span className="debug-info-label">{name}</span>
                  <span className="debug-info-value">{value}</span>
                </div>
              ))}
            </div>
          </>
        )}
      </section>
    </>
  );
}
