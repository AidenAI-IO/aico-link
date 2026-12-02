import { atom } from "jotai/vanilla";
import { projectConversationMessages } from "./projection";
import type { ConversationAction, ConversationMessage } from "./types";

export const conversationAtom = atom<ConversationMessage[]>([]);
export const dispatchConversationAtom = atom(
  null,
  (get, set, action: ConversationAction) => {
    const current = get(conversationAtom);
    const next = projectConversationMessages(current, action);
    if (next !== current) set(conversationAtom, next);
    return next;
  },
);
