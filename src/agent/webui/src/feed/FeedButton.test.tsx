import { createStore, Provider } from "jotai";
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { Notifications } from "../notifications";
import { createApplication } from "../runtime/application";
import { FeedButton } from "./FeedButton";
import { proactiveFeedAtom } from "./model";

const flight = {
  id: "flight",
  title: "Flight to Tokyo",
  created_at: "2026-12-10T07:10:00Z",
  body: "Terminal 2",
  sources: [{ type: "calendar" }],
};
const show = {
  ...flight,
  id: "show",
  kind: "discovery",
  title: "Photo exhibition",
  body: "Exhibition details. ".repeat(20),
  sources: [
    { type: "web", ref: "https://example.org/exhibit", title: "Tickets" },
    { type: "web", ref: "javascript:void(0)", title: "Invalid link" },
  ],
};
const button = (name: string) => screen.getByRole("button", { name });
const json = (value: unknown) => new Response(JSON.stringify(value));

async function waitForFocusedRowRemoval(title: string) {
  // The dialog restores focus in an effect after the row leaves the DOM.
  await waitFor(() => {
    expect(screen.queryByText(title)).toBeNull();
    expect(document.activeElement).toBe(button("Close feed"));
  });
}

beforeEach(() => {
  vi.spyOn(document, "hidden", "get").mockReturnValue(false);
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

it("times out each feed page independently and keeps the last complete list on failure", async () => {
  vi.useFakeTimers();
  const pageDelay = 2100;
  let stall = false;
  vi.stubGlobal("fetch", async (url: string, { signal }: RequestInit) => {
    const next = url.includes("before=");
    await new Promise<void>((resolve, reject) => {
      if (!next || !stall) setTimeout(resolve, pageDelay);
      signal?.addEventListener("abort", () => reject(new Error("Timed out")));
    });
    return json(
      next ? { items: [show] } : { items: [flight], next_before: "a" },
    );
  });
  const store = createStore();
  const read = () => store.get(proactiveFeedAtom);
  const stop = store.sub(proactiveFeedAtom, () => {});
  try {
    await vi.advanceTimersByTimeAsync(2 * pageDelay);
    expect(read()).toMatchObject({
      data: [flight, show],
      error: "",
      loading: false,
    });

    stall = true;
    read().refresh();
    await vi.advanceTimersByTimeAsync(pageDelay + 3999);
    expect(read().loading).toBe(true);
    await vi.advanceTimersByTimeAsync(1);
    expect(read()).toMatchObject({
      data: [flight, show],
      error: "Timed out",
      loading: false,
    });
  } finally {
    stop();
  }
});

it("loads all pages only while open and preserves an expanded item on a feed event", async () => {
  let semantic: Source | undefined;
  class Source {
    onmessage?: (event: { data: string }) => void;
    constructor(url: string) {
      if (url.startsWith("/api/events?")) semantic = this;
    }
    close() {}
  }
  vi.stubGlobal("EventSource", Source);
  let changed = false;
  const reads: string[] = [];
  const cursor = "2026-12-10T07:10:00+08:00~flight";
  vi.stubGlobal("fetch", async (url: string) => {
    if (!url.startsWith("/api/feed"))
      return json({
        session_id: "chat",
        revision: 0,
        start: 0,
        messages: [],
        state: "idle",
      });
    reads.push(url);
    if (changed)
      return json({ items: [{ ...show, title: "New opening hours" }] });
    const before = new URL(url, location.href).searchParams.get("before");
    if (before) return json({ items: before === cursor ? [show] : [] });
    return json({ items: [flight], next_before: cursor });
  });
  const store = createStore();
  const app = createApplication(store);
  const update = () =>
    semantic!.onmessage!({ data: JSON.stringify({ kind: "feed.updated" }) });
  try {
    app.start();
    render(
      <Provider store={store}>
        <FeedButton />
      </Provider>,
    );
    const opener = button("For you");
    opener.focus();
    update();
    expect(reads).toHaveLength(0);
    fireEvent.click(opener);
    await screen.findByText(show.title);
    expect(screen.getByText(flight.title)).toBeTruthy();
    fireEvent.click(button("Show more"));
    expect(screen.getByRole("link").getAttribute("href")).toBe(
      "https://example.org/exhibit",
    );
    button("Delete " + flight.title).focus();
    changed = true;
    act(update);
    await screen.findByText("New opening hours");
    await waitForFocusedRowRemoval(flight.title);
    expect(button("Show less")).toBeTruthy();
    fireEvent.keyDown(button("Close feed"), { key: "Escape" });
    expect(document.activeElement).toBe(opener);
    const count = reads.length;
    update();
    expect(reads).toHaveLength(count);
  } finally {
    app.dispose();
  }
});

it("confirms deletion, retains items on failure and handles empty DELETE responses", async () => {
  let items = [flight, show];
  const deletes: string[] = [];
  vi.stubGlobal("fetch", async (url: string, options?: RequestInit) => {
    if (options?.method !== "DELETE") return json({ items });
    deletes.push(url);
    if (deletes.length === 1) return new Response(null, { status: 503 });
    items =
      url === "/api/feed"
        ? []
        : items.filter((item) => url !== "/api/feed/" + item.id);
    return new Response(null, { status: 204 });
  });
  vi.spyOn(window, "confirm").mockReturnValueOnce(false).mockReturnValue(true);
  render(
    <Provider>
      <FeedButton />
      <Notifications />
    </Provider>,
  );
  fireEvent.click(button("For you"));
  await screen.findByText(flight.title);
  const remove = button("Delete " + flight.title);
  fireEvent.click(remove);
  expect(deletes).toHaveLength(0);
  fireEvent.click(remove);
  await screen.findByRole("alert");
  expect(screen.getByText(flight.title)).toBeTruthy();
  remove.focus();
  fireEvent.click(remove);
  await waitForFocusedRowRemoval(flight.title);
  expect(screen.getByText(show.title)).toBeTruthy();
  const clear = button("Clear all");
  await waitFor(() => expect(clear.hasAttribute("disabled")).toBe(false));
  fireEvent.click(clear);
  await screen.findByText("No feed items yet.");
  expect(deletes).toEqual([
    "/api/feed/flight",
    "/api/feed/flight",
    "/api/feed",
  ]);
});

it("sets, changes, withdraws and resets feedback without removing the item", async () => {
  let feedback: string | null = null;
  const writes: string[] = [];
  vi.spyOn(window, "confirm").mockReturnValue(true);
  vi.stubGlobal("fetch", async (url: string, options?: RequestInit) => {
    if (!options?.method) return json({ items: [{ ...show, feedback }] });
    writes.push(options.method + " " + url);
    if (options.method === "PUT") {
      feedback = JSON.parse(String(options.body)).value;
      return json({ ...show, feedback });
    }
    feedback = null;
    return new Response(null, { status: 204 });
  });
  render(
    <Provider>
      <FeedButton />
    </Provider>,
  );
  fireEvent.click(button("For you"));
  await screen.findByText(show.title);
  const like = button("Like " + show.title);
  const dislike = button("Dislike " + show.title);
  for (const [control, value] of [
    [like, "like"],
    [dislike, "dislike"],
    [dislike, null],
    [like, "like"],
    [button("Reset feedback"), null],
  ] as const) {
    fireEvent.click(control);
    await waitFor(() => {
      expect(feedback).toBe(value);
      expect(like.getAttribute("aria-pressed")).toBe(String(value === "like"));
      expect(dislike.getAttribute("aria-pressed")).toBe(
        String(value === "dislike"),
      );
      expect(button("Reset feedback").hasAttribute("disabled")).toBe(false);
    });
  }
  expect(writes).toEqual([
    "PUT /api/feed/show/feedback",
    "PUT /api/feed/show/feedback",
    "DELETE /api/feed/show/feedback",
    "PUT /api/feed/show/feedback",
    "DELETE /api/feed-feedback",
  ]);
});
