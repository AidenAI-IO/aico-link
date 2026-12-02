import { useAtomValue } from "jotai";
import { runtimeAtom } from "./state";

declare global {
  interface Window {
    cancelCurrentRun(event: React.MouseEvent<HTMLButtonElement>): void;
    cancelPendingSteer(): void;
    markStopRunPointer(event: React.PointerEvent<HTMLButtonElement>): void;
  }
}

export function ActivityLayer() {
  const runtime = useAtomValue(runtimeAtom);

  return (
    <>
      <div
        className="loading"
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
            Thinking
          </span>
          <span
            className="activity-time"
            id="activityTime"
            aria-hidden="true"
          />
          <button
            type="button"
            className="stop-run-btn"
            id="stopRunBtn"
            onPointerDown={(event) => window.markStopRunPointer(event)}
            onClick={(event) => window.cancelCurrentRun(event)}
            disabled
          >
            Stop
          </button>
        </div>
      </div>

      <div
        className="pending-steer hidden"
        id="pendingSteer"
        role="status"
        aria-live="polite"
        data-shared-pending={runtime.steerPending || undefined}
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
          <div className="pending-steer-text" id="pendingSteerText" />
        </div>
        <button
          type="button"
          className="pending-steer-cancel"
          id="cancelSteerBtn"
          onClick={() => window.cancelPendingSteer()}
          title="Cancel steer"
          aria-label="Cancel steer"
        >
          <svg viewBox="0 0 24 24" aria-hidden="true">
            <path d="M7 7l10 10M17 7 7 17" />
          </svg>
        </button>
      </div>

      <section
        className="voice-stage hidden"
        id="voiceStage"
        aria-live="polite"
        data-shared-active={runtime.voiceActive || undefined}
      >
        <div
          className="voice-orb"
          id="voiceOrb"
          data-activity="connecting"
          aria-hidden="true"
        >
          <span className="voice-orb-cloud" />
          <span className="voice-orb-cloud voice-orb-cloud-alt" />
        </div>
        <div className="voice-status" id="voiceStatus">
          Connecting…
        </div>
      </section>
    </>
  );
}
