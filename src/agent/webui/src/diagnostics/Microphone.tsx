import { useEffect, useRef, useState } from "react";
import "./microphone.css";

const modes = [
  {
    id: "processed",
    label: "Processed",
    detail: "Echo cancellation (AEC), noise reduction and microphone gain.",
  },
  {
    id: "raw",
    label: "Raw",
    detail:
      "Direct microphone signal without processing or digital gain. May sound quieter.",
  },
] as const;
type Mode = (typeof modes)[number]["id"];
type Phase = "idle" | "starting" | "recording" | "finishing";

function Preview({
  blob,
  label,
  mode,
}: {
  blob: Blob;
  label: string;
  mode: Mode;
}) {
  const [url, setURL] = useState("");
  useEffect(() => {
    const current = URL.createObjectURL(blob);
    setURL(current);
    return () => URL.revokeObjectURL(current);
  }, [blob]);
  if (!url) return null;
  return (
    <div className="mic-preview">
      <strong>{label}</strong>
      <a
        href={url}
        download={`board-mic-${mode}.wav`}
        aria-label={`Download ${label} WAV`}
      >
        Download WAV
      </a>
      <audio controls src={url} aria-label={`${label} recording`} />
    </div>
  );
}

export function MicrophonePanel() {
  const [mode, setMode] = useState<Mode>("processed");
  const [phase, setPhase] = useState<Phase>("idle");
  const [seconds, setSeconds] = useState(0);
  const [error, setError] = useState("");
  const [clips, setClips] = useState<Partial<Record<Mode, Blob>>>({});
  const socket = useRef<WebSocket | null>(null);
  const previews = useRef<HTMLDivElement>(null);

  useEffect(() => {
    function cancel() {
      const current = socket.current;
      socket.current = null;
      current?.close();
      setPhase("idle");
    }
    window.addEventListener("pagehide", cancel);
    return () => {
      window.removeEventListener("pagehide", cancel);
      cancel();
    };
  }, []);

  useEffect(() => {
    if (phase === "idle") return;
    const started = Date.now();
    const timer = setInterval(() => {
      const elapsed = Math.floor((Date.now() - started) / 1000);
      if (phase === "recording") {
        if (elapsed >= 60) setPhase("finishing");
        else setSeconds(elapsed);
        return;
      }
      // Allow 40s for board finalization, 75s for the WAV and 5s for transit.
      if (elapsed >= (phase === "finishing" ? 120 : 15)) {
        socket.current?.close();
        socket.current = null;
        setPhase("idle");
        setError("The board did not respond. Try again.");
      }
    }, 1000);
    return () => clearInterval(timer);
  }, [phase]);

  function start() {
    if (socket.current) return;
    previews.current
      ?.querySelectorAll("audio")
      .forEach((player) => player.pause());
    setError("");
    setSeconds(0);
    const protocol = location.protocol === "https:" ? "wss:" : "ws:";
    const ws = new WebSocket(
      `${protocol}//${location.host}/api/debug/microphone?mode=${mode}`,
    );
    socket.current = ws;
    setPhase("starting");
    ws.onmessage = ({ data }: MessageEvent<string | Blob>) => {
      if (socket.current !== ws) return;
      if (data === "recording") {
        setPhase("recording");
        return;
      }
      if (typeof data === "string") setError(data);
      else
        setClips((prev) => ({
          ...prev,
          [mode]: new Blob([data], { type: "audio/wav" }),
        }));
      socket.current = null;
      setPhase("idle");
      ws.close();
    };
    ws.onclose = () => {
      if (socket.current !== ws) return;
      socket.current = null;
      setPhase("idle");
      setError("Connection to the board lost. Try again.");
    };
  }

  function stop() {
    if (socket.current?.readyState !== WebSocket.OPEN) return;
    socket.current.send("stop");
    setPhase("finishing");
  }

  return (
    <>
      <h2>Board microphone</h2>
      <p className="debug-intro">
        Record up to 60 seconds on the board, not your browser. WAV · 16 kHz ·
        16-bit mono
      </p>
      <div className="debug-card">
        <fieldset disabled={phase !== "idle"}>
          <legend>Recording mode</legend>
          {modes.map(({ id, label, detail }) => (
            <label key={id}>
              <input
                type="radio"
                name="mode"
                checked={mode === id}
                onChange={() => setMode(id)}
              />
              <span>
                <strong>{label}</strong>
                <span className="mic-detail">{detail}</span>
              </span>
            </label>
          ))}
        </fieldset>
        <div className="mic-actions">
          <button
            className={`debug-button ${phase === "recording" ? "mic-stop" : "primary"}`}
            type="button"
            onClick={phase === "idle" ? start : stop}
            disabled={phase === "starting" || phase === "finishing"}
          >
            {phase === "idle"
              ? "Start recording"
              : phase === "starting"
                ? "Connecting…"
                : phase === "finishing"
                  ? "Finishing…"
                  : "Stop recording"}
          </button>
          <span role="status">
            {phase === "recording" && `Recording · ${seconds} / 60 s`}
          </span>
        </div>
        {error && (
          <p className="debug-status" role="alert">
            {error}
          </p>
        )}
      </div>
      <div ref={previews} className="debug-card">
        <h2>Preview</h2>
        <p className="debug-hint">
          The latest recording for each mode stays here until you leave this
          tab.
        </p>
        {modes.map(({ id, label }) => {
          const blob = clips[id];
          return (
            blob && <Preview key={id} blob={blob} mode={id} label={label} />
          );
        })}
      </div>
    </>
  );
}
