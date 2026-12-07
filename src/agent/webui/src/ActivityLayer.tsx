import { useAtomValue } from "jotai";
import {
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type CSSProperties,
} from "react";
import { runtimeAtom } from "./state";
import {
  activeRunAtom,
  activityLabelAtom,
  chatStateAtom,
  runtimeActionsAtom,
  voiceLevelAtom,
  voiceViewAtom,
} from "./runtime/state";

function VoiceOrb() {
  const level = useAtomValue(voiceLevelAtom);
  const voice = useAtomValue(voiceViewAtom);
  return (
    <div
      className="voice-orb"
      id="voiceOrb"
      data-activity={voice.activity}
      style={{ "--voice-level": level } as CSSProperties}
      aria-hidden="true"
    >
      <span className="voice-orb-cloud" />
      <span className="voice-orb-cloud voice-orb-cloud-alt" />
    </div>
  );
}
function VoiceStage() {
  const voice = useAtomValue(voiceViewAtom);
  const root = useRef<HTMLElement>(null);
  useEffect(() => {
    document.body.classList.toggle("voice-mode", voice.active);
    if (voice.active) {
      const conversation = document.getElementById("conversation");
      if (conversation) conversation.scrollTop = conversation.scrollHeight;
    }
    return () => document.body.classList.remove("voice-mode");
  }, [voice.active]);
  useLayoutEffect(() => {
    const content = root.current?.closest<HTMLElement>(".workspace-content");
    const conversation = document.getElementById("conversation");
    if (!content || !conversation) return;
    const place = () =>
      content.style.setProperty(
        "--voice-stage-bottom",
        `${Math.max(0, content.getBoundingClientRect().bottom - conversation.getBoundingClientRect().bottom)}px`,
      );
    place();
    const observer = new ResizeObserver(place);
    observer.observe(content);
    observer.observe(conversation);
    return () => {
      observer.disconnect();
      content.style.removeProperty("--voice-stage-bottom");
    };
  }, []);
  return (
    <section
      className={`voice-stage${voice.active ? "" : " hidden"}`}
      id="voiceStage"
      aria-live="polite"
      data-shared-active={voice.active || undefined}
      ref={root}
    >
      <VoiceOrb />
      <div className="voice-status" id="voiceStatus">
        {voice.label}
      </div>
    </section>
  );
}
export function ActivityLayer() {
  const runtime = useAtomValue(runtimeAtom);
  const state = useAtomValue(chatStateAtom);
  const run = useAtomValue(activeRunAtom);
  const actions = useAtomValue(runtimeActionsAtom);
  const label = useAtomValue(activityLabelAtom);
  const [now, setNow] = useState(Date.now());
  useEffect(() => {
    if (!runtime.busy) return;
    setNow(Date.now());
    const timer = setInterval(() => setNow(Date.now()), 250);
    return () => clearInterval(timer);
  }, [runtime.busy, run?.id]);
  const seconds = Math.max(
    0,
    Math.floor((now - (run?.startedAt || now)) / 1000),
  );
  return (
    <>
      <div
        className={`loading${runtime.busy ? " active" : ""}`}
        id="loading"
        data-shared-busy={runtime.busy || undefined}
      >
        <div className="activity">
          <span className="activity-wave" aria-hidden="true">
            <i />
            <i />
            <i />
            <i />
            <i />
          </span>
          <span
            className="activity-label"
            id="activityLabel"
            role="status"
            aria-live="polite"
          >
            {label}
          </span>
          <span className="activity-time" id="activityTime" aria-hidden="true">
            {seconds < 60
              ? `${seconds}s`
              : `${Math.floor(seconds / 60)}m ${String(seconds % 60).padStart(2, "0")}s`}
          </span>
          <button
            type="button"
            className="stop-run-btn"
            id="stopRunBtn"
            disabled={!runtime.busy || state.stopping || !actions}
            onClick={() => void actions?.stopRun()}
          >
            {state.stopping
              ? "Stopping…"
              : state.armedUntil
                ? "Click again to stop"
                : "Stop"}
          </button>
        </div>
      </div>
      <div
        className={`pending-steer${state.pending ? "" : " hidden"}`}
        id="pendingSteer"
        role="status"
        aria-live="polite"
        data-shared-pending={Boolean(state.pending) || undefined}
      >
        <svg
          className="pending-steer-icon"
          viewBox="0 0 24 24"
          aria-hidden="true"
        >
          <path d="M5 12h12M13 7l5 5-5 5" />
        </svg>
        <div className="pending-steer-copy">
          <span className="pending-steer-label">
            Steer queued · applies at the next step
          </span>
          <div className="pending-steer-text" id="pendingSteerText">
            {state.pending?.content}
          </div>
        </div>
        <button
          type="button"
          className="pending-steer-cancel"
          id="cancelSteerBtn"
          onClick={() => void actions?.cancelSteer()}
          disabled={
            state.submitting ||
            state.cancellingSteer ||
            !state.pending ||
            !actions
          }
          title="Cancel steer"
          aria-label="Cancel steer"
        >
          <svg viewBox="0 0 24 24" aria-hidden="true">
            <path d="M7 7l10 10M17 7 7 17" />
          </svg>
        </button>
      </div>
      <VoiceStage />
    </>
  );
}
