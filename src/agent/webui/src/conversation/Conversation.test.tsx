import { Provider, createStore } from "jotai";
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  within,
} from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { Conversation, ConversationStateModal } from "./Conversation";
import {
  conversationAtom,
  conversationLiveAtom,
  conversationPrependAtom,
} from "./store";
import { selectedTaskAtom } from "../tasks/model";
import type { ConversationMessage } from "./types";

const message = (
  id: string,
  type: string,
  content: string,
): ConversationMessage => ({
  id,
  type,
  content,
  timestamp: "2026-12-02T08:00:00Z",
});

function mount(messages: ConversationMessage[]) {
  const store = createStore();
  store.set(conversationAtom, messages);
  const view = render(
    <Provider store={store}>
      <section id="conversation">
        <Conversation />
      </section>
      <ConversationStateModal />
    </Provider>,
  );
  const update = (messages: ConversationMessage[], live = true) =>
    act(() => {
      store.set(conversationLiveAtom, live);
      store.set(conversationPrependAtom, false);
      store.set(conversationAtom, messages);
    });
  return { ...view, store, update };
}

beforeEach(() => {
  vi.stubGlobal("matchMedia", () => ({
    matches: true,
    addEventListener() {},
    removeEventListener() {},
  }));
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("React conversation", () => {
  it("sends one answer and lets the row report the outcome", async () => {
    const fetch = vi.fn(async () => new Response("{}"));
    vi.stubGlobal("fetch", fetch);
    const row = (status: string, answer?: string): ConversationMessage => ({
      ...message("takeover:task-1", "takeover", "Which folder?"),
      status,
      takeover: {
        task_id: "task-1",
        type: "choice",
        instruction: "Which folder?",
        options: [
          { id: "1", label: "Photos" },
          { id: "2", label: "Videos" },
        ],
        answer,
      },
    });
    const view = mount([row("waiting")]);
    const outcome = screen.getByRole("status");
    expect(outcome.textContent).toBe("");
    for (const name of ["Videos", "Photos"])
      await act(async () => {
        fireEvent.click(screen.getByRole("button", { name }));
      });
    expect(fetch).toHaveBeenCalledTimes(1);
    expect(fetch).toHaveBeenCalledWith(
      "/api/agent-tasks/task-1/takeover",
      expect.objectContaining({ body: '{"option_id":"2"}' }),
    );
    view.update([row("answered", "2")]);
    expect(screen.queryByRole("button", { name: "Videos" })).toBeNull();
    expect(screen.getByRole("status")).toBe(outcome);
    expect(outcome.textContent).toBe("✓ Videos");
  });

  it("shows a user recording once alongside other attachments", () => {
    const transcript = "Read this document";
    const play = vi.fn().mockResolvedValue(undefined);
    const pause = vi.fn();
    const Audio = vi.fn(function () {
      return { play, pause };
    });
    vi.stubGlobal("Audio", Audio);
    const { container } = mount([
      {
        ...message("input", "user", transcript),
        source: "voice",
        audio_file: "recording.wav",
        attachments: [
          { kind: "audio", transcript },
          { kind: "file", name: "notes.txt", download_url: "/share/notes.txt" },
        ],
      },
    ]);
    expect(screen.getByText(transcript, { exact: false }).textContent).toBe(
      transcript,
    );
    expect(container.querySelector("audio")).toBeNull();
    expect(screen.getByRole("link", { name: "notes.txt" })).toBeTruthy();
    const button = screen.getByRole("button", { name: "Play recording" });
    expect(screen.getByText("Voice")).toBe(button);
    fireEvent.click(button);
    fireEvent.click(screen.getByRole("button", { name: "Pause recording" }));
    expect(pause).toHaveBeenCalledOnce();
    fireEvent.click(button);
    expect(play).toHaveBeenCalledTimes(2);
    expect(Audio).toHaveBeenCalledOnce();
  });

  it("keeps displaying tool output when screenshot metadata has unexpected JSON values", () => {
    mount([
      { ...message("call", "tool_call", ""), tool_name: "screenshot" },
      {
        ...message(
          "result",
          "tool_result",
          JSON.stringify({
            format: "png",
            data: "aGVsbG8=",
            width: { unexpected: true },
            action_output: { toString: "done" },
          }),
        ),
        tool_name: "screenshot",
      },
    ]);
    fireEvent.click(screen.getByRole("button", { name: /Ran 1 tool/ }));
    fireEvent.click(screen.getByRole("button", { name: /Called screenshot/ }));
    expect(screen.getByText("Screenshot")).toBeTruthy();
    expect(
      screen.getByRole("img", { name: "Screenshot preview" }),
    ).toBeTruthy();
  });
  it("opens the owning state image when identical bytes have different captions", () => {
    const states = ["First", "Second"].map((name, index) => ({
      ...message(`state-${index}`, "state", `step: ${name}`),
      attachments: [
        { kind: "image", name, mime_type: "image/png", data: "aGVsbG8=" },
      ],
    }));
    const view = mount([
      { ...message("result", "tool_result", "{}"), tool_name: "probe" },
      ...states,
    ]);
    fireEvent.click(screen.getByRole("button", { name: /Ran 1 tool/ }));
    const entries = view.container.querySelectorAll<HTMLElement>(".tool-entry");
    fireEvent.click(
      within(entries[2]).getByRole("button", { name: "View Second" }),
    );
    const gallery = screen.getByRole("dialog", { name: "Image viewer" });
    expect(within(gallery).getByRole("img", { name: "Second" })).toBeTruthy();
    fireEvent.click(
      within(gallery).getByRole("button", { name: "Previous image" }),
    );
    expect(within(gallery).getByRole("img", { name: "First" })).toBeTruthy();
    fireEvent.keyDown(gallery, { key: "Escape" });
  });
  it("updates streamed text in the same node and retains expanded reasoning, spoken text, and tool details after completion", () => {
    const draft = {
      ...message(
        "reply",
        "assistant",
        "<tts>Spoken text</tts>Visible **text**",
      ),
      status: "streaming",
      reasoning_content: "Reasoning",
    };
    const call = {
      ...message("call", "tool_call", ""),
      tool_name: "weather",
      tool_input: '{"city":"Singapore"}',
    };
    const view = mount([message("input", "user", "question"), draft, call]);
    const reply = view.container.querySelector(".message.assistant");
    fireEvent.click(screen.getByRole("button", { name: "Reasoning" }));
    fireEvent.click(screen.getByRole("button", { name: "Spoken aloud" }));
    fireEvent.click(screen.getByRole("button", { name: /Running weather/ }));
    fireEvent.click(screen.getByRole("button", { name: /Calling weather/ }));
    const entry = screen.getByRole("button", { name: /Calling weather/ });
    entry.focus();
    const final = {
      ...draft,
      status: "",
      content: "<tts>Spoken text continues</tts>Visible **final** text",
      usage: { total_tokens: 8 },
    };
    view.update([
      message("input", "user", "question"),
      final,
      call,
      {
        ...message("result", "tool_result", '{"condition":"Sunny"}'),
        tool_name: "weather",
      },
    ]);
    expect(view.container.querySelector(".message.assistant")).toBe(reply);
    expect(
      screen
        .getByRole("button", { name: "Reasoning" })
        .getAttribute("aria-expanded"),
    ).toBe("true");
    expect(
      screen.getByRole("button", { name: "Spoken aloud" }).textContent,
    ).toContain("Spoken text continues");
    expect(
      screen
        .getByRole("button", { name: "Spoken aloud" })
        .getAttribute("aria-expanded"),
    ).toBe("true");
    expect(screen.getByText("final").tagName).toBe("STRONG");
    expect(screen.getByText("Total 8")).toBeTruthy();
    expect(screen.getByRole("button", { name: /Called weather/ })).toBe(entry);
    expect(document.activeElement).toBe(entry);
    expect(entry.getAttribute("aria-expanded")).toBe("true");
    expect(screen.getByText('"Sunny"')).toBeTruthy();
    // Loading an earlier call changes the group's first key. Shared expansion
    // state keeps the already-open tool and its details visible after remount.
    view.update([
      message("input", "user", "question"),
      final,
      { ...call, id: "earlier", tool_name: "earlier" },
      call,
      {
        ...message("result", "tool_result", '{"condition":"Sunny"}'),
        tool_name: "weather",
      },
    ]);
    expect(
      screen
        .getByRole("button", { name: /Called weather/ })
        .getAttribute("aria-expanded"),
    ).toBe("true");
    expect(screen.getByText('"Sunny"')).toBeTruthy();
    expect(document.activeElement).toBe(
      screen.getByRole("button", { name: /Called weather/ }),
    );
  });

  it("renders safe Markdown links and literal HTML, then clears all conversation rows", () => {
    const view = mount([
      message(
        "reply",
        "assistant",
        `# Title\n<script>alert(1)</script>\n\n[file](/share/a%20b.txt) [unsafe](javascript:alert(1)) [other port](${window.location.protocol}//${window.location.hostname}:8443/share/manual/)\n\n\`\`\`html\n<tts>code</tts>\n\`\`\``,
      ),
    ]);
    expect(view.container.querySelector("script")).toBeNull();
    expect(screen.getByText(/<script>/)).toBeTruthy();
    expect(
      screen.getByRole("link", { name: "file" }).getAttribute("href"),
    ).toBe("/share/a%20b.txt");
    expect(screen.queryByRole("link", { name: "unsafe" })).toBeNull();
    expect(
      screen.getByRole("link", { name: "other port" }).getAttribute("href"),
    ).toBe(
      `${window.location.protocol}//${window.location.hostname}:8443/share/manual/`,
    );
    expect(view.container.querySelector("pre code")?.textContent).toBe(
      "<tts>code</tts>",
    );
    expect(screen.queryByRole("button", { name: "Spoken aloud" })).toBeNull();
    view.update([], false);
    expect(view.container.querySelectorAll(".message")).toHaveLength(0);
    expect(
      screen
        .getByText("Ask a question or run a task.")
        .closest(".empty-state")
        ?.classList.contains("hidden"),
    ).toBe(false);
  });

  it("keeps state details current and restores focus after nested image navigation", () => {
    const state = {
      ...message("state", "state", "<state>device: phone\nmode: ready</state>"),
      attachments: [
        {
          kind: "image",
          name: "Screen",
          mime_type: "image/png",
          data: "aGVsbG8=",
        },
      ],
    };
    const view = mount([state]);
    const trigger = screen.getByRole("button", { name: /State device/ });
    trigger.focus();
    fireEvent.click(trigger);
    const dialog = screen.getByRole("dialog", { name: "State" });
    expect(within(dialog).getByText("ready")).toBeTruthy();
    const image = within(dialog).getByRole("button", {
      name: /View Screen full size/,
    });
    image.focus();
    fireEvent.keyDown(image, { key: "Enter" });
    const gallery = screen.getByRole("dialog", { name: "Image viewer" });
    expect(document.activeElement).toBe(
      within(gallery).getByRole("button", { name: "Close image" }),
    );
    fireEvent.keyDown(gallery, { key: "Escape" });
    expect(screen.queryByRole("dialog", { name: "Image viewer" })).toBeNull();
    expect(document.activeElement).toBe(image);
    expect(document.body.classList.contains("state-modal-open")).toBe(true);
    view.update([{ ...state, content: "device: phone\nmode: updated" }]);
    expect(within(dialog).getByText("updated")).toBeTruthy();
    fireEvent.keyDown(dialog, { key: "Escape" });
    expect(document.activeElement).toBe(trigger);
    expect(document.body.classList.contains("state-modal-open")).toBe(false);
  });

  it("preserves scrolling performed during an older-page request and follows new text only near the bottom", () => {
    const current = message("current", "assistant", "answer");
    const view = mount([current]);
    const conversation =
      view.container.querySelector<HTMLElement>("#conversation")!;
    Object.defineProperties(conversation, {
      clientHeight: { get: () => 200 },
      scrollHeight: {
        get: () => view.container.querySelectorAll(".message").length * 1000,
      },
    });
    conversation.scrollTop = 500;
    fireEvent.scroll(conversation);
    act(() => {
      view.store.set(conversationPrependAtom, true);
      view.store.set(conversationAtom, [
        message("older", "user", "older"),
        current,
      ]);
    });
    expect(conversation.scrollTop).toBe(1500);
    view.update([
      message("older", "user", "older"),
      { ...current, content: "updated answer" },
    ]);
    expect(conversation.scrollTop).toBe(1500);
    conversation.scrollTop = 1800;
    fireEvent.scroll(conversation);
    view.update([
      message("older", "user", "older"),
      { ...current, content: "newest answer" },
    ]);
    expect(conversation.scrollTop).toBe(2000);
  });
});

it("keeps one clickable task preview without progress or result text", () => {
  const card = {
    ...message("one", "card", "Find a cafe"),
    kind: "task",
    schema_version: 1,
    title: "Find a cafe\nCheck opening hours",
    task_id: "t1",
    status: "queued",
    data: { summary: "" },
  };
  const view = mount([card]);
  const preview = screen.getByText("Find a cafe");
  expect(screen.getByRole("status").textContent).toBe("Queued");
  expect(screen.getByRole("time").getAttribute("datetime")).toBe(
    card.timestamp,
  );
  view.update([
    { ...card, status: "running", data: { summary: "Checking hours" } },
  ]);
  expect(screen.getByRole("status").textContent).toBe("Working");
  expect(screen.queryByText("Checking hours")).toBeNull();
  view.update([
    { ...card, status: "completed", data: { summary: "Open until six" } },
  ]);
  expect(screen.getByText("Find a cafe")).toBe(preview);
  expect(screen.getByRole("status").textContent).toBe("Done");
  expect(screen.queryByText("Open until six")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: /Find a cafe/ }));
  expect(view.store.get(selectedTaskAtom)).toBe("t1");
});

it("falls back to text for unsupported task card versions", () => {
  mount([
    {
      ...message("one", "card", "Plain fallback"),
      kind: "task",
      schema_version: 2,
      task_id: "t1",
      status: "completed",
      title: "Unsupported",
      data: { handoff: false },
    },
  ]);
  expect(screen.getByText("Plain fallback")).toBeTruthy();
  expect(screen.queryByRole("button", { name: /Unsupported/ })).toBeNull();
});

it("opens a result directly from conversation history", async () => {
  const { fileStackAtom } = await import("../files/model");
  const file = {
    name: "Sales.html",
    size: 100,
    download_url: "/share/Sales.html",
  };
  const view = mount([
    {
      ...message("r", "card", "Sales"),
      kind: "result",
      schema_version: 1,
      title: "Sales",
      data: { view: "file", file },
    },
  ]);
  fireEvent.click(screen.getByRole("button", { name: /Sales/ }));
  expect(view.store.get(fileStackAtom)[0]).toMatchObject({
    ...file,
    fullscreen: true,
  });
});

it("pages through every picture of a result, starting at the one opened", async () => {
  const { galleryAtom } = await import("./overlays");
  const images = Array.from({ length: 6 }, (_, i) => ({
    file: { name: `${i}.png`, size: 1, download_url: `/share/${i}.png` },
  }));
  const view = mount([
    {
      ...message("p", "card", "0.png"),
      kind: "result",
      schema_version: 1,
      data: { view: "images", images },
    },
  ]);
  expect(screen.getByText("+2")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: /picture 4 \/ 6/ }));
  expect(view.store.get(galleryAtom)).toMatchObject({ index: 3 });
  expect(view.store.get(galleryAtom)?.images).toHaveLength(6);
});

it("still opens the hidden pictures when every one in the grid is gone", async () => {
  const { galleryAtom } = await import("./overlays");
  const images = Array.from({ length: 6 }, (_, i) => ({
    file: { name: `${i}.png`, size: 1, download_url: `/share/${i}.png` },
  }));
  const view = mount([
    {
      ...message("p", "card", "0.png"),
      kind: "result",
      schema_version: 1,
      data: { view: "images", images },
    },
  ]);
  for (let i = 0; i < 4; i++) fireEvent.error(screen.getByAltText(`${i}.png`));
  const buttons = screen.getAllByRole<HTMLButtonElement>("button", {
    name: /View picture/,
  });
  expect(buttons.map((button) => button.disabled)).toEqual([
    true,
    true,
    true,
    false,
  ]);
  fireEvent.click(screen.getByRole("button", { name: /picture 5 \/ 6/ }));
  expect(view.store.get(galleryAtom)).toMatchObject({ index: 4 });
});

it("opens a chart full screen and closes it with Escape", () => {
  mount([
    {
      ...message("c", "card", "steps"),
      kind: "result",
      schema_version: 1,
      title: "steps",
      data: {
        view: "bar",
        unit: "count",
        points: [
          { label: "2026-12-22", value: 4000 },
          { label: "2026-12-23", value: 9000 },
        ],
      },
    },
  ]);
  fireEvent.click(screen.getByRole("button", { name: /full screen Steps/ }));
  const dialog = screen.getByRole("dialog", { name: "Steps" });
  fireEvent.keyDown(dialog.querySelector("svg[role=img]")!, {
    key: "ArrowLeft",
  });
  expect(dialog.querySelector(".result-value")?.textContent).toContain("4,000");
  fireEvent.keyDown(dialog, { key: "Escape" });
  expect(screen.queryByRole("dialog", { name: "Steps" })).toBeNull();
});
