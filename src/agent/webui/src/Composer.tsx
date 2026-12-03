import { useAtomValue, useSetAtom } from "jotai";
import { useRef } from "react";
import { composerAtom, runtimeAtom } from "./state";
import { DraftAttachments, ComposerHint } from "./composer/AttachmentDrafts";
import {
  addAttachmentsAtom,
  clipboardImages,
  draftsAtom,
  uploadPendingAtom,
  maxAttachments,
} from "./composer/attachments";

declare global {
  interface Window {
    sendMessage(): void;
    toggleRealtimeVoiceMute(): void;
    toggleRealtimeVoiceSpeaker(): void;
  }
}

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
  const snapshot = useAtomValue(composerAtom);
  const drafts = useAtomValue(draftsAtom);
  const uploading = useAtomValue(uploadPendingAtom);
  const busy = useAtomValue(runtimeAtom).busy;
  const addFiles = useSetAtom(addAttachmentsAtom);
  const fileButton = useRef<HTMLButtonElement>(null);

  return (
    <form
      className="composer"
      data-attachment-count={drafts.length}
      data-draft-present={snapshot.draft.trim() ? "true" : undefined}
      data-primary-mode={snapshot.mode}
      onSubmit={(event) => {
        event.preventDefault();
        window.sendMessage();
      }}
    >
      <div className="composer-shell" id="composerShell">
        <input
          type="file"
          id="fileInput"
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
          className="composer-input"
          rows={1}
          placeholder="Message Aico"
          onPaste={(event) => {
            const files = clipboardImages(event.clipboardData);
            if (files.length) {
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
              onClick={() => document.getElementById("fileInput")?.click()}
              disabled={uploading || busy || drafts.length >= maxAttachments}
              title={
                drafts.length >= maxAttachments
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
              className="composer-icon-btn voice-toggle hidden"
              id="voiceMuteBtn"
              onClick={() => window.toggleRealtimeVoiceMute()}
              title="Mute microphone"
              aria-label="Mute microphone"
              aria-pressed="false"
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
              className="composer-icon-btn voice-toggle hidden"
              id="voiceSpeakerBtn"
              onClick={() => window.toggleRealtimeVoiceSpeaker()}
              title="Mute speaker"
              aria-label="Mute speaker"
              aria-pressed="false"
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
              title="Send"
              aria-label="Send"
              data-mode="send"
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
