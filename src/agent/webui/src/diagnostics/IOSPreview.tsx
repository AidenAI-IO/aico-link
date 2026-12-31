import { PreviewHelp, StreamStatus, type PreviewStats } from "./PreviewDetails";
import { startAdbVideo } from "./adbVideo";
import { attachIOSGestures, type Frame } from "./iosGestures";
import type { Point } from "./coordinates";
import { sendIOSControl, useIOSControl } from "./IOSControl";
import { useEffect, useRef, useState, useEffectEvent } from "react";

export function IOSPreview() {
  const canvas = useRef<HTMLCanvasElement>(null);
  const [paused, setPaused] = useState(false);
  const [hidden, setHidden] = useState(document.hidden);
  const [stats, setStats] = useState<PreviewStats>();
  const [backend, setBackend] = useState("");
  const [portrait, setPortrait] = useState(false);
  const [message, setMessage] = useState("");
  const toolbarBusy = useRef(false);
  const [busy, setBusy] = useState(false);
  const [typing, setTyping] = useState(false);
  const [text, setText] = useState("");
  const live = useRef<Frame | null>(null);
  const [contacts, setContacts] = useState<[Point, Point] | null>(null);
  const [geometry, setGeometry] = useState("");
  const control = useIOSControl(
    !!stats && !paused && !hidden,
    backend,
    portrait,
    !hidden && !paused,
  );
  const { peer } = control;
  async function send(action: object, gestureFrame?: Frame) {
    const frame = gestureFrame ?? live.current;
    if (!peer || busy || typing || document.hidden) return;
    if (
      !frame ||
      !live.current ||
      performance.now() - live.current.rendered > 2000
    ) {
      setMessage("Waiting for a fresh frame.");
      return;
    }
    const { source, frame_seq, width, height } = frame;
    toolbarBusy.current = !gestureFrame;
    setBusy(true);
    setMessage("");
    try {
      const result = await sendIOSControl(
        AbortSignal.timeout(control.wda ? 32000 : 8000),
        {
          ...action,
          peer,
          source,
          frame_seq,
          width,
          height,
        },
      );
      if (!result.ok) setMessage(result.error || "Action failed.");
      else {
        setMessage("Sent");
        return true;
      }
    } catch {
      setMessage("Action outcome unknown. Check the phone before retrying.");
    } finally {
      toolbarBusy.current = false;
      setBusy(false);
    }
  }
  useEffect(() => {
    setMessage("");
    setText("");
  }, [peer]);
  const single = useEffectEvent((action: object, frame: Frame) => {
    return send(action, frame);
  });
  useEffect(() => {
    const surface = canvas.current;
    if (!surface || !peer) return;
    return attachIOSGestures(surface, peer, {
      frame: () => (toolbarBusy.current ? null : live.current),
      single: (action, frame) => single(action, frame),
      show: setContacts,
      status: setMessage,
      typing: setTyping,
    });
  }, [peer, geometry]);
  useEffect(() => {
    const visibility = () => {
      setHidden(document.hidden);
      setStats(undefined);
    };
    document.addEventListener("visibilitychange", visibility);
    return () => document.removeEventListener("visibilitychange", visibility);
  }, []);
  useEffect(() => {
    const surface = canvas.current;
    const ctx = surface?.getContext("2d");
    if (!surface || !ctx || paused || hidden) return;
    const url = new URL("/api/coordinate-debug/ios-frame", location.href);
    url.protocol = location.protocol === "https:" ? "wss:" : "ws:";
    let stopVideo: (() => void) | undefined;
    let fallback = false;
    let current: WebSocket | undefined;
    let retry: ReturnType<typeof setTimeout>;
    let watchdog: ReturnType<typeof setTimeout>;
    let disposed = false;
    const startVideo = () => {
      if (disposed) return;
      live.current = null;
      surface.width = 0;
      surface.height = 0;
      setPortrait(false);
      setBackend("adb");
      setStats({ source: "Connecting H.264…" });
      const resumeJPEG = () => {
        stopVideo = undefined;
        live.current = null;
        fallback = true;
        setStats(undefined);
        connect();
      };
      try {
        stopVideo = startAdbVideo((video, frame, rate, receiver) => {
          const { videoWidth: width, videoHeight: height } = video;
          if (surface.width !== width || surface.height !== height) {
            surface.width = width;
            surface.height = height;
          }
          setGeometry(width + "x" + height);
          setPortrait(width < height);
          ctx.drawImage(video, 0, 0);
          live.current = frame;
          setStats((prev) =>
            prev?.receiver === receiver &&
            prev.fps === rate &&
            prev.size === width + " × " + height
              ? prev
              : {
                  source: "Wireless ADB · H.264",
                  size: width + " × " + height,
                  fps: rate,
                  receiver,
                },
          );
        }, resumeJPEG);
      } catch {
        resumeJPEG();
      }
    };
    const connect = () => {
      const ws = new WebSocket(url);
      current = ws;
      let tag = "";
      let count = 0;
      let start = 0;
      let decoding = Promise.resolve();
      const disconnected = () => {
        if (current !== ws) return;
        live.current = null;

        current = undefined;
        clearTimeout(watchdog);
        ws.close();
        setStats(undefined);
        fallback = false;
        retry = setTimeout(connect, 1000);
      };
      const resetTimeout = () => {
        clearTimeout(watchdog);
        watchdog = setTimeout(disconnected, 4500);
      };
      resetTimeout();
      ws.onclose = disconnected;
      ws.onopen = () => {
        // Keep one frame in transit while decoding the previous one.
        ws.send("next");
        ws.send("next");
      };
      ws.onmessage = ({ data }) => {
        if (current !== ws) return;
        if (typeof data === "string") {
          tag = data;
          return;
        }
        const [source, seq] = tag.split(":");
        if (source !== "adb") fallback = false;
        if (
          source === "adb" &&
          !fallback &&
          typeof RTCPeerConnection !== "undefined"
        ) {
          current = undefined;
          clearTimeout(watchdog);
          // Release the JPEG slot before negotiating WebRTC. A second
          // browser may already own the other preview slot.
          ws.onclose = () => {
            if (!disposed) startVideo();
          };
          ws.close();
          return;
        }
        decoding = decoding
          .then(async () => {
            const bitmap = await createImageBitmap(data);
            try {
              if (current !== ws || ws.readyState !== WebSocket.OPEN) return;
              const { width, height } = bitmap;
              if (surface.width !== width || surface.height !== height) {
                setGeometry(width + "x" + height);
                setPortrait(width < height);
                surface.width = width;
                surface.height = height;
              }
              ctx.drawImage(bitmap, 0, 0);
              resetTimeout();
              ws.send("next");
              const now = performance.now();
              if (live.current && source !== live.current.source) {
                start = 0;
              }
              live.current = {
                width,
                height,
                source,
                frame_seq: Number(seq),
                rendered: now,
              };
              count++;
              if (!start || now - start >= 1000) {
                setBackend(source);
                setStats({
                  source:
                    source === "adb"
                      ? "Wireless ADB · JPEG"
                      : source === "airplay"
                        ? "AirPlay"
                        : source === "sck"
                          ? "ScreenCaptureKit"
                          : source === "projection"
                            ? "MediaProjection"
                            : "ReplayKit",
                  size: width + " × " + height,
                  fps: start
                    ? ((1000 * count) / (now - start)).toFixed(1)
                    : undefined,
                });
                count = 0;
                start = now;
              }
            } finally {
              bitmap.close();
            }
          })
          .catch(disconnected);
      };
    };
    const probe = new AbortController();
    const cancelProbe = setTimeout(() => probe.abort(), 3000);
    if (typeof RTCPeerConnection !== "undefined") {
      fetch("/api/coordinate-debug/adb-video?codec=h264", {
        method: "HEAD",
        cache: "no-store",
        signal: probe.signal,
      }).then(
        (response) => {
          if (disposed) return;
          if (response.status === 204) startVideo();
          else connect();
        },
        () => {
          if (!disposed) connect();
        },
      );
    } else connect();
    return () => {
      disposed = true;
      clearTimeout(cancelProbe);
      probe.abort();
      clearTimeout(watchdog);
      clearTimeout(retry);
      stopVideo?.();
      live.current = null;

      const old = current;
      current = undefined;
      old?.close();
    };
  }, [paused, hidden]);
  const disabled = !peer || busy || typing || !!contacts;
  return (
    <>
      <header className="topbar">
        <div className="preview-heading">
          <div className="topbar-title">
            <span className="brand-dot" aria-hidden="true" />
            <div>
              <h1>Video Preview</h1>
              <span className="topbar-subtitle">
                {backend === "adb" || backend === "projection"
                  ? "ANDROID"
                  : backend
                    ? "IPHONE"
                    : "PHONE"}{" "}
                · {control.wda ? "WDA" : peer ? "BLE CONTROL" : "PREVIEW"}
              </span>
            </div>
          </div>
          <PreviewHelp />
        </div>
        <a className="new-chat-btn" href="/debug#coordinate">
          Open Debug
        </a>
      </header>
      <main className="ios-preview">
        <div className="ios-toolbar">
          <StreamStatus
            stats={
              stats ?? {
                source: paused ? "Preview paused" : "Waiting for phone",
              }
            }
          />
          {control.toggle}
          <button
            className="debug-button preview-playback"
            onClick={() => {
              setStats(undefined);
              setPaused(!paused);
            }}
          >
            {paused ? "Resume preview" : "Pause preview"}
          </button>
        </div>
        <div className="ios-stage">
          {control.alert}
          <div className="ios-surface" hidden={!stats}>
            <canvas
              hidden={!stats}
              role={peer ? "application" : "img"}
              aria-label="Live phone screen"
              tabIndex={peer ? 0 : undefined}
              ref={canvas}
              className={peer ? "interactive" : undefined}
              onContextMenu={(e) => {
                if (peer) e.preventDefault();
              }}
            />
            {contacts?.map(({ x, y }, index) => (
              <span
                aria-hidden="true"
                className="ios-finger"
                key={index}
                style={{ left: x / 10 + "%", top: y / 10 + "%" }}
              />
            ))}
          </div>
          {!stats && (
            <span>
              {paused
                ? "Sharing continues on your phone."
                : "Start screen sharing in Aico App."}
            </span>
          )}
        </div>
        <div className="ios-actions">
          <button
            className="debug-button"
            disabled={disabled}
            onClick={() => void send({ type: "home" })}
          >
            Home
          </button>
          <button
            className="debug-button"
            disabled={disabled}
            onClick={() => void send({ type: "app_switch" })}
          >
            App switcher
          </button>
          <form
            onSubmit={(e) => {
              e.preventDefault();
              if (!text || disabled) return;
              if (!control.wda && /[^ -~]/.test(text)) {
                setMessage("Use the phone keyboard for non-ASCII text.");
                return;
              }
              void send({ type: "keyboard_text", text }).then((ok) => {
                if (ok) setText((current) => (current === text ? "" : current));
              });
            }}
          >
            <input
              aria-label="Keyboard text"
              placeholder={
                control.wda ? "Text · 512 max" : "ASCII text · 16 max"
              }
              maxLength={control.wda ? 512 : 16}
              disabled={disabled}
              value={text}
              onChange={(e) => setText(e.currentTarget.value)}
            />
            <button className="debug-button" disabled={disabled || !text}>
              Type
            </button>
          </form>
          {["backspace", "enter"].map((key) => (
            <button
              key={key}
              className="debug-button"
              disabled={disabled}
              onClick={() => void send({ type: "keyboard_tap", keys: [key] })}
            >
              {key === "enter" ? "Enter" : "Backspace"}
            </button>
          ))}
          <span className="preview-feedback" aria-live="polite">
            {peer ? (busy ? "Sending…" : message || "Ready") : "View only"}
          </span>
        </div>
      </main>
    </>
  );
}
