import { useAtom, useAtomValue, useSetAtom } from "jotai";
import { useEffect } from "react";
import { attachmentSource } from "../conversation/presentation";
import { composerHintAtom, draftsAtom, removeDraftAtom } from "./attachments";

function sizeLabel(size: number) {
  const units = ["B", "KB", "MB", "GB"];
  let unit = 0;
  while (size >= 1024 && unit < units.length - 1) {
    size /= 1024;
    unit++;
  }
  return `${unit ? size.toFixed(1) : Math.round(size)} ${units[unit]}`;
}
export function DraftAttachments() {
  const drafts = useAtomValue(draftsAtom);
  const remove = useSetAtom(removeDraftAtom);
  return (
    <div className="draft-attachments" id="draftAttachments">
      {drafts.map((draft) => {
        const title =
          draft.kind === "image"
            ? "Image"
            : draft.kind === "audio"
              ? "Audio"
              : "Attachment";
        return (
          <div className="draft-attachment" key={draft.id}>
            {draft.kind === "image" && (
              <img
                alt={draft.name || "Image attachment"}
                src={attachmentSource(draft)}
              />
            )}
            {draft.kind === "audio" && (
              <audio controls src={attachmentSource(draft)} />
            )}
            <div className="draft-attachment-copy">
              <div className="draft-attachment-name">{draft.name || title}</div>
              <div className="draft-attachment-meta">
                {title} · {sizeLabel(draft.size)}
              </div>
            </div>
            <button
              type="button"
              className="draft-remove"
              aria-label={`Remove ${draft.name || title}`}
              onClick={(event) => {
                const row = event.currentTarget.closest(".draft-attachment");
                const next =
                  row?.nextElementSibling?.querySelector<HTMLElement>(
                    "button",
                  ) ||
                  row?.previousElementSibling?.querySelector<HTMLElement>(
                    "button",
                  ) ||
                  document.getElementById("input");
                remove(draft.id);
                next?.focus({ preventScroll: true });
              }}
            >
              Remove
            </button>
          </div>
        );
      })}
    </div>
  );
}
export function ComposerHint() {
  const [hint, setHint] = useAtom(composerHintAtom);
  useEffect(() => {
    if (!hint.text || hint.sticky) return;
    const timer = setTimeout(
      () => setHint((current) => (current === hint ? { text: "" } : current)),
      2800,
    );
    return () => clearTimeout(timer);
  }, [hint, setHint]);
  return (
    <div
      className={`composer-hint${hint.error ? " error" : ""}`}
      id="composerHint"
      aria-live="polite"
    >
      {hint.text}
      {hint.login && (
        <a
          href="/login?next=%2Fshare%2F"
          target="_blank"
          rel="noopener noreferrer"
        >
          Sign in
        </a>
      )}
    </div>
  );
}
