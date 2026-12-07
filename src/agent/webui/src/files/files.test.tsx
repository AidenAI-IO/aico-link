import { Provider, createStore } from "jotai";
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
} from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { FilesPanel } from "./FilesPanel";
import { FileModal } from "./FileModal";
import {
  fileStackAtom,
  filesAtom,
  openFileAtom,
  openFileLinkAtom,
  type SharedFile,
} from "./model";
import { readPreview, withPreviewBase } from "./preview";
import { noticesAtom } from "../notifications";

const json = (value: unknown) =>
  ({ ok: true, json: async () => value }) as Response;
const flush = () => act(() => vi.advanceTimersByTimeAsync(0));
const file = (name: string, extra: Partial<SharedFile> = {}): SharedFile => ({
  name,
  path: `/share/${name}`,
  download_url: `/share/${name}`,
  kind: "file",
  size: 5,
  ...extra,
});
beforeEach(() => {
  vi.useFakeTimers();
  vi.spyOn(document, "hidden", "get").mockReturnValue(false);
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("shared files", () => {
  it("keeps rows focused, navigates folder previews and restores the folder selection on Back", async () => {
    const folder = file("reports", {
      kind: "directory",
      download_url: undefined,
    });
    const report = file("report.html", {
      download_url: "/share/reports/report.html",
    });
    let unavailable = true;
    const fetch = vi.fn(async (url: string) => {
      if (url === "/api/files") {
        if (unavailable) throw new Error("offline");
        return json({ files: [folder] });
      }
      if (url.startsWith("/api/files?")) return json({ files: [report] });
      return new Response("<!doctype html><head></head><p>Report</p>");
    });
    vi.stubGlobal("fetch", fetch);
    const store = createStore();
    render(
      <Provider store={store}>
        <FilesPanel />
        <FileModal />
      </Provider>,
    );
    await flush();
    expect(screen.getByText("Shared files are unavailable.")).toBeTruthy();
    unavailable = false;
    act(() => store.get(filesAtom).refresh());
    await flush();
    const opener = screen.getByRole("button", { name: "reports/ Folder" });
    opener.focus();
    act(() => store.get(filesAtom).refresh());
    await flush();
    expect(document.activeElement).toBe(opener);
    fireEvent.click(opener);
    await flush();
    fireEvent.click(screen.getByRole("button", { name: /report.html/ }));
    await flush();
    const frame = screen.getByTitle("report.html");
    expect(frame.getAttribute("sandbox")).toBe("allow-scripts");
    expect(frame.getAttribute("srcdoc")).toContain(
      '/share/reports/report.html">',
    );
    expect(
      document.getElementById("fileModalBody")?.classList.contains("framed"),
    ).toBe(true);
    fireEvent.click(screen.getByRole("button", { name: "Back" }));
    await flush();
    expect(document.activeElement).toBe(
      screen.getByRole("button", { name: /report.html/ }),
    );
    const dialog = screen.getByRole("dialog");
    fireEvent.mouseDown(document.activeElement!);
    fireEvent.mouseUp(dialog);
    fireEvent.click(dialog);
    expect(screen.getByRole("dialog")).toBe(dialog);
    fireEvent.keyDown(document.activeElement!, { key: "Escape" });
    expect(document.activeElement).toBe(opener);
    fireEvent.click(opener);
    await flush();
    fireEvent.mouseDown(screen.getByRole("dialog"));
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("rejects a slower lookup after a later click and releases binary preview URLs on close", async () => {
    const requests: Array<{
      resolve(response: Response): void;
      signal: AbortSignal;
    }> = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(
        (_url: string, options: RequestInit) =>
          new Promise<Response>((resolve) =>
            requests.push({ resolve, signal: options.signal as AbortSignal }),
          ),
      ),
    );
    const store = createStore();
    const first = store.set(openFileLinkAtom, "/share/a/one.txt");
    const second = store.set(openFileLinkAtom, "/share/b/two.txt");
    expect(requests[0].signal.aborted).toBe(true);
    requests[1].resolve(json({ files: [file("two.txt")] }));
    await second;
    requests[0].resolve(json({ files: [file("one.txt")] }));
    await first;
    expect(store.get(fileStackAtom)[0].name).toBe("two.txt");
    const pending = store.set(openFileLinkAtom, "/share/c/old.txt");
    store.set(openFileAtom, file("direct.txt"));
    expect(requests[2].signal.aborted).toBe(true);
    requests[2].resolve(json({ files: [file("old.txt")] }));
    await pending;
    expect(store.get(fileStackAtom)[0].name).toBe("direct.txt");
    const create = vi.fn().mockReturnValue("blob:preview");
    const revoke = vi.fn();
    vi.stubGlobal(
      "URL",
      class extends URL {
        static createObjectURL = create;
        static revokeObjectURL = revoke;
      },
    );
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response(new Uint8Array([1, 2, 3]))),
    );
    store.set(fileStackAtom, [{ ...file("photo.png"), rel: "photo.png" }]);
    render(
      <Provider store={store}>
        <FileModal />
      </Provider>,
    );
    await flush();
    expect(screen.getByAltText("photo.png").getAttribute("src")).toBe(
      "blob:preview",
    );
    fireEvent.click(screen.getByRole("button", { name: "Close file preview" }));
    expect(revoke).toHaveBeenCalledWith("blob:preview");
  });

  it("enforces preview limits even when the listing understates the actual size", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response("x".repeat(513 << 10))),
    );
    await expect(
      readPreview(file("huge.txt"), new AbortController().signal),
    ).rejects.toThrow("too large");
  });

  it.each([
    {
      content: "x".repeat(8000),
      size: 1000,
      status: 200,
      range: "",
      truncated: true,
    },
    {
      content: "complete",
      size: 8000,
      status: 200,
      range: "",
      truncated: false,
    },
    {
      content: "x".repeat(4096),
      size: 1000,
      status: 206,
      range: "bytes 0-4095/8000",
      truncated: true,
    },
  ])(
    "marks hover truncation from actual bytes and Range responses: $status/$size/$truncated",
    async ({ content, size, status, range, truncated }) => {
      vi.stubGlobal(
        "fetch",
        vi.fn(
          async () =>
            new Response(content, {
              status,
              headers: { "Content-Range": range },
            }),
        ),
      );
      const preview = await readPreview(
        file("changing.txt", { size }),
        new AbortController().signal,
        true,
      );
      expect(preview.truncated).toBe(truncated);
      expect(preview.text).toBe(content.slice(0, 4096));
    },
  );

  it("reports current lookup timeouts instead of silently abandoning the click", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(
        (_url: string, options: RequestInit) =>
          new Promise((_resolve, reject) =>
            options.signal?.addEventListener("abort", () =>
              reject(new Error("aborted")),
            ),
          ),
      ),
    );
    const store = createStore();
    const pending = store.set(openFileLinkAtom, "/share/slow.txt");
    await vi.advanceTimersByTimeAsync(10000);
    await pending;
    expect(store.get(noticesAtom).map((notice) => notice.text)).toEqual([
      "Preview timed out. Please try again.",
    ]);
  });

  it.each([
    '<base href="../img/?a=1&amp;b=2">',
    '<base data-href="/unused/" href="../img/?a=1&amp;b=2">',
    '<base title="href=/unused/" href="../img/?a=1&amp;b=2">',
  ])(
    "resolves the actual base href while ignoring comments and raw-text markup: %s",
    (base) => {
      const html = `<!doctype html><!-- <head> --><script>"<base href=x>"</script><head>${base}</head>`;
      expect(withPreviewBase(html, "/share/report/index.html")).toBe(
        html.replace(
          "<head><base",
          `<head><base href="${window.location.origin}/share/img/?a=1&amp;b=2"><base`,
        ),
      );
    },
  );
  it("ignores head- and base-shaped text inside quoted attributes", () => {
    const html =
      '<!doctype html><meta name="example" content="<head><base href=\'/wrong/\'>"><head><title>Report</title></head>';
    expect(withPreviewBase(html, "/share/reports/index.html")).toBe(
      html.replace(
        "<head><title>",
        `<head><base href="${window.location.origin}/share/reports/index.html"><title>`,
      ),
    );
  });
});
