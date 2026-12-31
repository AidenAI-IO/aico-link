import { atom } from "jotai/vanilla";
import { requestJSON } from "../api/client";
import { queryAtom } from "../api/query";
import { notifyAtom } from "../notifications";

type Feedback = "like" | "dislike";

export interface FeedItem {
  id: string;
  title: string;
  body: string;
  emoji?: string;
  created_at: string;
  kind?: "ordinary" | "discovery";
  feedback_topic?: string;
  feedback?: Feedback | null;
  sources: { type: string; ref?: string; title?: string }[];
}

interface FeedPage {
  items: FeedItem[];
  next_before?: string;
}

// The board keeps at most 200 items. Read up to 100 per page and replace
// the list together so a refresh also removes items deleted on another client.
export const proactiveFeedAtom = queryAtom(async (signal, resetTimeout) => {
  const items = new Map<string, FeedItem>();
  let cursor = "";
  do {
    if (cursor) resetTimeout();
    const before = cursor ? `&before=${encodeURIComponent(cursor)}` : "";
    const page = await requestJSON<FeedPage>(`/api/feed?limit=100${before}`, {
      signal,
    });
    for (const item of page.items) items.set(item.id, item);
    cursor = page.next_before || "";
  } while (cursor && !signal.aborted);
  return [...items.values()];
});

type FeedChange =
  | { action: "delete"; item: FeedItem }
  | { action: "clear" | "reset" }
  | { action: "feedback"; item: FeedItem; value: Feedback };

function confirmation(change: FeedChange) {
  switch (change.action) {
    case "delete":
      return `Delete “${change.item.title}”, remove its feedback and cancel its pending notification?`;
    case "clear":
      return "Clear all feed items and cancel pending notifications? Recent feedback will still guide recommendations.";
    case "reset":
      return "Reset all feed feedback, including reactions on past items? Feed items will stay in place.";
    case "feedback":
      return null;
  }
}

export const changingFeedAtom = atom(false);
export const changeFeedAtom = atom(
  null,
  async (get, set, change: FeedChange) => {
    if (get(changingFeedAtom)) return;
    const question = confirmation(change);
    if (question && !window.confirm(question)) return;
    set(changingFeedAtom, true);
    const controller = new AbortController();
    const timeout = setTimeout(() => controller.abort(), 10000);
    try {
      const target =
        "item" in change
          ? `/api/feed/${encodeURIComponent(change.item.id)}`
          : "/api/feed";
      const voting = change.action === "feedback";
      const url = voting
        ? target + "/feedback"
        : change.action === "reset"
          ? "/api/feed-feedback"
          : target;
      const choice =
        voting && change.value !== change.item.feedback ? change.value : null;
      const response = await fetch(url, {
        method: choice ? "PUT" : "DELETE",
        ...(choice && {
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ value: choice }),
        }),
        signal: controller.signal,
      });
      // An item may have expired or been dismissed on the phone.
      if (
        !response.ok &&
        !(change.action === "delete" && response.status === 404)
      )
        throw new Error("Feed update failed");
      set(proactiveFeedAtom, (state) => {
        const data = state.data;
        if (!data) return state;
        switch (change.action) {
          case "delete":
            return {
              ...state,
              data: data.filter((row) => row.id !== change.item.id),
            };
          case "clear":
            return { ...state, data: [] };
          case "feedback":
            return {
              ...state,
              data: data.map((row) =>
                row.id === change.item.id ? { ...row, feedback: choice } : row,
              ),
            };
          case "reset":
            return {
              ...state,
              data: data.map((row) => ({ ...row, feedback: null })),
            };
        }
      });
    } catch {
      const errors = {
        feedback: "Could not save feedback.",
        reset: "Could not reset feedback.",
        clear: "Could not clear the feed.",
        delete: "Could not delete this feed item.",
      };
      set(notifyAtom, errors[change.action]);
    } finally {
      clearTimeout(timeout);
      set(changingFeedAtom, false);
      get(proactiveFeedAtom).refresh();
    }
  },
);
