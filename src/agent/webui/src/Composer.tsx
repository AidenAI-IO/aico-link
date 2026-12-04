import { useAtom, useAtomValue, useSetAtom } from "jotai";
import { useEffect, useLayoutEffect, useRef } from "react";
import { runtimeAtom } from "./state";
import { composerViewAtom } from "./composer/view";
import { useBusySweep } from "./composer/useBusySweep";
import {
  draftTextAtom,
  runtimeActionsAtom,
  voiceViewAtom,
  failedSendAtom,
} from "./runtime/state";
import { DraftAttachments, ComposerHint } from "./composer/AttachmentDrafts";
import {
  addAttachmentsAtom,
  clipboardImages,
  maxAttachments,
  draftsAtom,
} from "./composer/attachments";

function Icon({
  className,
  children,
}: {
  className: string;
  children: React.ReactNode;
}) {
  return (
    <svg className={className} viewBox="0 0 24 24" aria-hidden="true">
      {children}
    </svg>
  );
}

export function Composer() {
  const view = useAtomValue(composerViewAtom);
  const actions = useAtomValue(runtimeActionsAtom);
  const voice = useAtomValue(voiceViewAtom);
  const [text, setText] = useAtom(draftTextAtom);
  const failed = useAtomValue(failedSendAtom);
  const setDrafts = useSetAtom(draftsAtom);
  const busy = useAtomValue(runtimeAtom).busy;
  const sweep = useBusySweep(busy);
  const addFiles = useSetAtom(addAttachmentsAtom);
  const fileButton = useRef<HTMLButtonElement>(null);
  const input = useRef<HTMLTextAreaElement>(null);
  const fileInput = useRef<HTMLInputElement>(null);
  const resize = () => {
    if (input.current) {
      input.current.style.height = "auto";
      input.current.style.height = `${Math.min(input.current.scrollHeight, 180)}px`;
    }
  };
  useLayoutEffect(resize, [text, view.count]);
  useEffect(() => {
    window.addEventListener("resize", resize);
    return () => window.removeEventListener("resize", resize);
  }, []);

  return (
    <form
      className="composer"
      data-attachment-count={view.count}
      data-draft-present={view.draft.trim() ? "true" : undefined}
      data-primary-mode={view.mode}
      onSubmit={(event) => {
        event.preventDefault();
        void actions?.send();
      }}
    >
      {failed && (
        <div className="send-recovery" role="status">
          <span>Message delivery was not confirmed.</span>
          <button
            type="button"
            disabled={busy || view.hasDraft}
            onClick={() => {
              if (view.hasDraft || busy) return;
              setText(failed.content);
              setDrafts(failed.attachments);
              input.current?.focus();
            }}
          >
            Restore failed message
          </button>
        </div>
      )}
      <div
        className={`composer-shell${sweep ? " busy" : ""}`}
        id="composerShell"
      >
        <input
          type="file"
          id="fileInput"
          ref={fileInput}
          className="hidden-input"
          multiple
          onChange={async (event) => {
            const input = event.currentTarget;
            const files = Array.from(event.currentTarget.files || []);
            event.currentTarget.value = "";
            await addFiles(files);
            requestAnimationFrame(() => {
              if (
                document.activeElement === document.body ||
                document.activeElement === input
              )
                fileButton.current?.focus({ preventScroll: true });
            });
          }}
        />
        <DraftAttachments />
        <textarea
          id="input"
          ref={input}
          className="composer-input"
          rows={1}
          placeholder={view.placeholder}
          value={text}
          onChange={(event) => setText(event.currentTarget.value)}
          onKeyDown={(event) => {
            if (
              event.key === "Enter" &&
              !event.shiftKey &&
              !event.nativeEvent.isComposing
            ) {
              event.preventDefault();
              void actions?.send(true);
            }
          }}
          onPaste={(event) => {
            const files = clipboardImages(event.clipboardData);
            if (files.length && !view.fileDisabled) {
              event.preventDefault();
              void addFiles(files, "pasted");
            }
          }}
        />
        <div className="composer-footer">
          <div className="composer-toolbar">
            <button
              type="button"
              className="composer-icon-btn"
              id="fileBtn"
              ref={fileButton}
              onClick={() => fileInput.current?.click()}
              disabled={view.fileDisabled}
              title={
                view.count >= maxAttachments
                  ? "Attachment limit reached"
                  : "Add file"
              }
              aria-label="Add file"
            >
              <Icon className="composer-add-icon">
                <path d="M12 5v14M5 12h14" />
              </Icon>
            </button>
            <ComposerHint />
          </div>
          <div className="composer-actions">
            <button
              type="button"
              className={`composer-icon-btn voice-toggle${voice.active ? "" : " hidden"}${voice.muted ? " off" : ""}`}
              id="voiceMuteBtn"
              onClick={() => void actions?.toggleMute()}
              title={voice.muted ? "Unmute microphone" : "Mute microphone"}
              aria-label={voice.muted ? "Unmute microphone" : "Mute microphone"}
              aria-pressed={voice.muted}
            >
              <Icon className="voice-icon-on">
                <rect x="9" y="3" width="6" height="11" rx="3" />
                <path d="M5.5 11a6.5 6.5 0 0 0 13 0M12 17.5V21" />
              </Icon>
              <Icon className="voice-icon-off">
                <path d="M15 9.5V6a3 3 0 0 0-5.7-1.3M9 9v2a3 3 0 0 0 4.6 2.5M5.5 11a6.5 6.5 0 0 0 10.4 5.2M18.5 11c0 .9-.2 1.8-.5 2.6M12 17.5V21M4 4l16 16" />
              </Icon>
            </button>
            <button
              type="button"
              className={`composer-icon-btn voice-toggle${voice.active ? "" : " hidden"}${voice.speakerMuted ? " off" : ""}`}
              id="voiceSpeakerBtn"
              onClick={() => void actions?.toggleSpeaker()}
              title={voice.speakerMuted ? "Unmute speaker" : "Mute speaker"}
              aria-label={
                voice.speakerMuted ? "Unmute speaker" : "Mute speaker"
              }
              aria-pressed={voice.speakerMuted}
            >
              <Icon className="voice-icon-on">
                <path d="M4 9.5v5h3.5L12 18.5v-13L7.5 9.5z" />
                <path d="M15.5 9a4 4 0 0 1 0 6M18 6.5a7.5 7.5 0 0 1 0 11" />
              </Icon>
              <Icon className="voice-icon-off">
                <path d="M4 9.5v5h3.5L12 18.5v-13L7.5 9.5z" />
                <path d="M16 9.5l5 5M21 9.5l-5 5" />
              </Icon>
            </button>
            <button
              type="submit"
              className="composer-primary-btn"
              id="sendBtn"
              title={view.label}
              aria-label={view.label}
              data-mode={view.mode}
              disabled={view.disabled || !actions}
            >
              <Icon className="primary-icon-send">
                <path d="M12 19V5M6 11l6-6 6 6" />
              </Icon>
              <Icon className="primary-icon-steer">
                <path d="M5 12h12M13 7l5 5-5 5" />
              </Icon>
              <Icon className="primary-icon-voice">
                <path d="M4 10v4M8 7v10M12 4v16M16 8v8M20 10.5v3" />
              </Icon>
              <Icon className="primary-icon-end">
                <path d="M6 6l12 12M18 6 6 18" />
              </Icon>
            </button>
          </div>
        </div>
      </div>
    </form>
  );
}
