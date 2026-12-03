import { atom } from "jotai/vanilla";
import type { ConversationMessage } from "./types";

export const conversationAtom = atom<ConversationMessage[]>([]);
export const conversationLiveAtom = atom(false);
export const conversationPrependAtom = atom(false);
export const openToolMessagesAtom = atom(new Set<string>());
export const expandedToolEntriesAtom = atom(new Set<string>());
