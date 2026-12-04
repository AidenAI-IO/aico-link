import { Provider, createStore } from "jotai";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  addAttachmentsAtom,
  attachmentPayload,
  clearDraftsAtom,
  composerHintAtom,
  draftsAtom,
  uploadPendingAtom,
} from "./attachments";
import { DraftAttachments, ComposerHint } from "./AttachmentDrafts";
import { sharedURL } from "../conversation/presentation";
import { Markdown } from "../conversation/Markdown";
import { Attachments } from "../conversation/MessageContent";

const file = (name: string, type = "", content = "bytes") => {
  const result = new File([content], name, { type });
  Object.defineProperty(result, "arrayBuffer", {
    configurable: true,
    value: async () => new TextEncoder().encode(content).buffer,
  });
  return result;
};
beforeEach(() => {
  vi.stubGlobal(
    "FileReader",
    class {
      result = "";
      error: unknown;
      onload = () => {};
      onerror = () => {};
      abort() {}
      readAsDataURL(file: File) {
        void file.arrayBuffer().then(
          (bytes) => {
            this.result = `data:${file.type || "application/octet-stream"};base64,${btoa(String.fromCharCode(...new Uint8Array(bytes)))}`;
            this.onload();
          },
          (error) => {
            this.error = error;
            this.onerror();
          },
        );
      }
    },
  );
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("attachment uploads", () => {
  it.each(["http", "network", "oversize", "image", "timeout"])(
    "keeps successful mixed attachments after an individual %s failure",
    async (failure) => {
      const failed = file(failure === "image" ? "failed.png" : "failed.csv");
      if (failure === "image")
        Object.defineProperty(failed, "arrayBuffer", {
          value: async () => {
            throw new Error("Image could not be read");
          },
        });
      if (failure === "oversize")
        Object.defineProperty(failed, "size", { value: 100 * 1024 * 1024 + 1 });
      const fetch = vi.fn(async (_url: string, options: RequestInit) => {
        const name = (options.body as FormData).get("file") as File;
        if (name.name === "failed.csv") {
          if (failure === "network") throw new Error("Network unavailable");
          if (failure === "timeout")
            throw new DOMException("Aborted", "AbortError");
          return { ok: false, text: async () => "Storage full" };
        }
        return {
          ok: true,
          json: async () => ({
            name: name.name,
            path: `/share/${name.name}`,
            kind: "file",
            size: name.size,
          }),
        };
      });
      vi.stubGlobal("fetch", fetch);
      const store = createStore();
      store.set(draftsAtom, [
        {
          id: 0,
          kind: "file",
          name: "existing.csv",
          path: "/share/existing.csv",
          size: 4,
        },
      ]);
      await store.set(addAttachmentsAtom, [
        failed,
        file("PHOTO.JPG", "", "jpg"),
        file("report.csv"),
      ]);
      const drafts = store.get(draftsAtom);
      expect(drafts.map((item) => item.name)).toEqual([
        "existing.csv",
        "PHOTO.JPG",
        "report.csv",
      ]);
      expect(drafts[1]).toMatchObject({
        kind: "image",
        mime_type: "image/jpeg",
        data: btoa("jpg"),
      });
      expect(attachmentPayload(drafts)[2]).toMatchObject({
        path: "/share/report.csv",
        data: undefined,
      });
      expect(store.get(composerHintAtom).text).toContain(
        "1 file could not be attached.",
      );
      expect(store.get(uploadPendingAtom)).toBe(false);
    },
  );

  it.each([
    [4, 0, 4, 1],
    [0, 15, 1, 15],
    [0, 16, 0, 16],
  ])(
    "honors image and total limits for %i images and %i files",
    async (images, files, expectedImages, expectedFiles) => {
      vi.stubGlobal(
        "fetch",
        vi.fn(async () => ({
          ok: true,
          json: async () => ({ name: "report.csv", path: "/share/report.csv" }),
        })),
      );
      const store = createStore();
      store.set(draftsAtom, [
        ...Array.from({ length: images }, (_, id) => ({
          id,
          kind: "image",
          size: 5,
        })),
        ...Array.from({ length: files }, (_, id) => ({
          id: 100 + id,
          kind: "file",
          size: 5,
        })),
      ]);
      await store.set(addAttachmentsAtom, [
        file("photo.png"),
        file("report.csv"),
      ]);
      expect(
        store.get(draftsAtom).filter((item) => item.kind === "image"),
      ).toHaveLength(expectedImages);
      expect(
        store.get(draftsAtom).filter((item) => item.kind === "file"),
      ).toHaveLength(expectedFiles);
      expect(store.get(composerHintAtom).text).toContain("4 images and 16");
    },
  );

  it("serializes image reads, aborts a cleared batch, and rejects its late completion", async () => {
    let finish: ((buffer: ArrayBuffer) => void) | undefined;
    const photo = file("photo.png");
    Object.defineProperty(photo, "arrayBuffer", {
      value: () =>
        new Promise<ArrayBuffer>((resolve) => {
          finish = resolve;
        }),
    });
    vi.stubGlobal("fetch", vi.fn());
    const store = createStore();
    const pending = store.set(addAttachmentsAtom, [photo], "pasted");
    expect(store.get(uploadPendingAtom)).toBe(true);
    await store.set(addAttachmentsAtom, [file("report.csv")]);
    expect(fetch).not.toHaveBeenCalled();
    store.set(clearDraftsAtom);
    finish!(new Uint8Array([1, 2, 3]).buffer);
    await pending;
    expect(store.get(draftsAtom)).toEqual([]);
    expect(store.get(uploadPendingAtom)).toBe(false);
  });

  it("clears canceled upload progress and never lets its completion erase a newer job", async () => {
    const requests: Array<{ resolve(value: unknown): void }> = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(() => new Promise((resolve) => requests.push({ resolve }))),
    );
    const store = createStore();
    const old = store.set(addAttachmentsAtom, [file("old.csv")]);
    expect(store.get(composerHintAtom).text).toBe("Uploading old.csv…");
    store.set(clearDraftsAtom);
    expect(store.get(composerHintAtom).text).toBe("");
    const current = store.set(addAttachmentsAtom, [file("new.csv")]);
    requests[0].resolve({
      ok: true,
      json: async () => ({ name: "old.csv", path: "/share/old.csv" }),
    });
    await old;
    expect(store.get(composerHintAtom).text).toBe("Uploading new.csv…");
    requests[1].resolve({
      ok: true,
      json: async () => ({ name: "new.csv", path: "/share/new.csv" }),
    });
    await current;
    expect(store.get(draftsAtom).map((draft) => draft.name)).toEqual([
      "new.csv",
    ]);
  });

  it.each([
    [401, "login_required", true],
    [401, "maintenance_session_required", false],
    [403, "lan_access_disabled", false],
  ])(
    "handles upload authorization %i/%s without losing the draft",
    async (status, code, login) => {
      const fetch = vi.fn(async () => ({
        ok: false,
        status,
        text: async () => JSON.stringify({ error: code }),
      }));
      vi.stubGlobal("fetch", fetch);
      const store = createStore();
      store.set(draftsAtom, [
        { id: 0, kind: "file", name: "existing.csv", size: 4 },
      ]);
      await store.set(addAttachmentsAtom, [
        file("report.csv"),
        file("later.csv"),
      ]);
      expect(store.get(draftsAtom)).toHaveLength(1);
      expect(Boolean(store.get(composerHintAtom).login)).toBe(login);
      if (login) expect(fetch).toHaveBeenCalledTimes(1);
      render(
        <Provider store={store}>
          <ComposerHint />
          <DraftAttachments />
        </Provider>,
      );
      expect(screen.getByText("existing.csv")).toBeTruthy();
      expect(Boolean(screen.queryByRole("link", { name: "Sign in" }))).toBe(
        login,
      );
      if (login)
        expect(
          screen.getByRole("link", { name: "Sign in" }).getAttribute("target"),
        ).toBe("_blank");
      fireEvent.click(
        screen.getByRole("button", { name: "Remove existing.csv" }),
      );
      expect(store.get(draftsAtom)).toHaveLength(0);
    },
  );

  it("keeps attachment and markdown shared links on the board and rejects executable and external URLs", () => {
    expect(sharedURL(`${window.location.origin}/share/report.csv`)).toBe(
      "/share/report.csv",
    );
    for (const bad of [
      "https://evil.test/share/file",
      `${window.location.protocol}//${window.location.hostname}:8000/share/report.csv`,
      "javascript:alert(1)",
      "//evil.test/share/file",
      "file:///share/file",
      "/other/file",
    ])
      expect(sharedURL(bad)).toBe("");
    render(
      <Provider store={createStore()}>
        <Markdown text="[Report](/share/report.csv) and /share/a%20b.txt。" />
        <Attachments
          items={[
            {
              kind: "file",
              name: "notes.csv",
              download_url: "/share/notes.csv",
            },
            { kind: "file", name: "gone.csv" },
          ]}
        />
      </Provider>,
    );
    expect(
      screen.getByRole("link", { name: "Report" }).getAttribute("href"),
    ).toBe("/share/report.csv");
    expect(
      screen.getByRole("link", { name: "notes.csv" }).getAttribute("target"),
    ).toBe("_blank");
    expect(screen.queryByText("gone.csv")).toBeNull();
  });
});
