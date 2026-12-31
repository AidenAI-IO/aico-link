import { atom } from "jotai/vanilla";
import { requestJSON } from "../api/client";
import { queryAtom } from "../api/query";
import { notifyAtom } from "../notifications";

export interface FeedItem {
  id: string;
  title: string;
  body: string;
  emoji?: string;
  created_at: string;
  kind?: "discovery";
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

export const deletingFeedAtom = atom(false);
export const deleteFeedAtom = atom(
  null,
  async (get, set, item: FeedItem | null) => {
    if (get(deletingFeedAtom)) return;
    const question = item
      ? `Delete “${item.title}” and cancel its pending notification?`
      : "Clear all feed items and cancel all pending feed notifications?";
    if (!window.confirm(question)) return;
    set(deletingFeedAtom, true);
    const controller = new AbortController();
    const timeout = setTimeout(() => controller.abort(), 10000);
    try {
      const url = item
        ? `/api/feed/${encodeURIComponent(item.id)}`
        : "/api/feed";
      const response = await fetch(url, {
        method: "DELETE",
        signal: controller.signal,
      });
      // An item may have expired or been dismissed on the phone.
      if (!response.ok && !(item && response.status === 404))
        throw new Error("Delete failed");
      set(proactiveFeedAtom, (state) => ({
        ...state,
        data: item
          ? (state.data?.filter((row) => row.id !== item.id) ?? null)
          : [],
      }));
    } catch {
      set(
        notifyAtom,
        item ? "Could not delete this feed item." : "Could not clear the feed.",
      );
    } finally {
      clearTimeout(timeout);
      set(deletingFeedAtom, false);
      get(proactiveFeedAtom).refresh();
    }
  },
);
