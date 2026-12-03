import { atom } from "jotai/vanilla";
import { draftsAtom, uploadPendingAtom, maxAttachments } from "./attachments";
import {
  activeRunAtom,
  chatStateAtom,
  draftTextAtom,
  steerableRunAtom,
  voiceViewAtom,
} from "../runtime/state";

export const composerViewAtom = atom((get) => {
  const chat = get(chatStateAtom);
  const voice = get(voiceViewAtom);
  const draft = get(draftTextAtom);
  const count = get(draftsAtom).length;
  const hasDraft = Boolean(draft.trim() || count);
  const steerable = Boolean(get(steerableRunAtom));
  const busy = Boolean(get(activeRunAtom)) || chat.stopping;
  const uploading = get(uploadPendingAtom);
  const mode = hasDraft
    ? steerable
      ? "steer"
      : "send"
    : voice.active
      ? "end"
      : steerable
        ? "steer"
        : voice.available
          ? "voice"
          : "send";
  const disabled =
    chat.clearing ||
    chat.stopping ||
    chat.cancellingSteer ||
    (mode === "send"
      ? uploading || !hasDraft || (busy && !chat.local)
      : mode === "steer"
        ? uploading || chat.submitting || !draft.trim()
        : mode === "voice"
          ? voice.stopping
          : voice.stopping);
  const label = (
    {
      send: "Send",
      steer: "Steer",
      voice: "Start voice",
      end: "End voice",
    } as const
  )[mode];
  return {
    draft,
    count,
    hasDraft,
    mode,
    label,
    disabled,
    fileDisabled: uploading || busy || count >= maxAttachments,
    placeholder: voice.active ? "Type a message…" : "Message Aico",
  };
});
