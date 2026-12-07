import { atom } from "jotai/vanilla";
import type { DraftAttachment } from "../composer/attachments";
import { conversationAtom } from "../conversation/store";
import {
  isContextMarkerMessage,
  isToolMessage,
  toolGroupEntries,
} from "../conversation/projection";

export interface PendingSteer {
  id?: string;
  request_id?: string;
  content: string;
  timestamp?: string;
}
export interface ActiveRun {
  id: string;
  startedAt: number;
  steerable: boolean;
}
export interface ChatState {
  local: ActiveRun | null;
  external: ActiveRun | null;
  pending: PendingSteer | null;
  submitting: boolean;
  cancellingSteer: boolean;
  stopping: boolean;
  clearing: boolean;
  armedUntil: number;
}
export const chatStateAtom = atom<ChatState>({
  local: null,
  external: null,
  pending: null,
  submitting: false,
  cancellingSteer: false,
  stopping: false,
  clearing: false,
  armedUntil: 0,
});
export const draftTextAtom = atom("");
export const failedSendAtom = atom<{
  id: string;
  content: string;
  attachments: DraftAttachment[];
} | null>(null);
export const connectedAtom = atom(false);
export const activeRunAtom = atom(
  (get) => get(chatStateAtom).local || get(chatStateAtom).external,
);
export const steerableRunAtom = atom((get) => {
  const run = get(activeRunAtom);
  return run?.steerable ? run : null;
});
export interface VoiceStatus {
  available: boolean;
  state: string;
  route?: string;
  https_port?: number;
  muted: boolean;
  speaker_muted: boolean;
}
export interface VoiceLocalView {
  capturing: boolean;
  muted: boolean;
  speakerMuted: boolean;
  playing: boolean;
}
export interface VoiceState {
  status: VoiceStatus;
  local: VoiceLocalView | null;
  activity: string;
  stopping: boolean;
}
export const idleVoice: VoiceStatus = {
  available: false,
  state: "idle",
  muted: false,
  speaker_muted: false,
};
export const voiceStateAtom = atom<VoiceState>({
  status: idleVoice,
  local: null,
  activity: "idle",
  stopping: false,
});
export const voiceLevelAtom = atom(0);
export const voiceViewAtom = atom((get) => {
  const { status, local, activity, stopping } = get(voiceStateAtom);
  const active = Boolean(local) || status.state !== "idle";
  const connecting = local ? !local.capturing : status.state === "connecting";
  const muted = local ? local.muted : status.muted;
  const speakerMuted = local ? local.speakerMuted : status.speaker_muted;
  const current = local?.playing && activity === "idle" ? "speaking" : activity;
  const where = local
    ? ""
    : status.route === "web"
      ? " · audio in another browser"
      : " · audio on device";
  const label = connecting
    ? "Connecting…"
    : muted && speakerMuted
      ? "Microphone and speaker muted"
      : muted
        ? "Microphone muted"
        : speakerMuted && current === "speaking"
          ? "Speaker muted"
          : `${({ listening: "Listening", thinking: "Thinking", speaking: "Speaking" } as Record<string, string>)[current] || "Ready"}${where}`;
  return {
    available: status.available,
    active,
    connecting,
    muted,
    speakerMuted,
    activity: connecting
      ? "connecting"
      : muted && current === "listening"
        ? "idle"
        : current,
    label,
    stopping,
  };
});
export const activityLabelAtom = atom((get) => {
  if (get(chatStateAtom).stopping) return "Stopping…";
  const messages = get(conversationAtom);
  for (let index = messages.length - 1; index >= 0; index--) {
    const message = messages[index];
    if (isContextMarkerMessage(message)) continue;
    if (isToolMessage(message)) {
      let start = index;
      while (
        start > 0 &&
        (isToolMessage(messages[start - 1]) ||
          isContextMarkerMessage(messages[start - 1]))
      )
        start--;
      const pending = toolGroupEntries(
        messages.slice(start, index + 1).filter(isToolMessage),
      ).filter((entry) => entry.kind === "tool" && !entry.result);
      const last = pending[pending.length - 1];
      return last?.kind === "tool"
        ? `Running ${last.call?.tool_name || "tool"}`
        : "Thinking";
    }
    if (message.type === "assistant" && message.status === "streaming")
      return message.content ? "Writing" : "Reasoning";
    return "Thinking";
  }
  return "Thinking";
});
export interface RuntimeActions {
  send(fromKeyboard?: boolean): Promise<void>;
  stopRun(): Promise<void>;
  cancelSteer(): Promise<void>;
  clear(memory?: boolean): Promise<void>;
  startVoice(): Promise<void>;
  endVoice(): Promise<void>;
  toggleMute(): Promise<void>;
  toggleSpeaker(): Promise<void>;
}
export const runtimeActionsAtom = atom<RuntimeActions | null>(null);
export const conversationPagingAtom = atom<{
  loadOlder(): Promise<void>;
  hasOlder(): boolean;
} | null>(null);
