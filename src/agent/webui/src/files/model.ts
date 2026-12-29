import { atom } from "jotai/vanilla";
import { queryAtom } from "../api/query";
import { requestJSON } from "../api/client";
import { notifyAtom } from "../notifications";
import { sharedURL } from "../conversation/presentation";

export interface SharedFile {
  name: string;
  path: string;
  kind?: string;
  size: number;
  modified?: string;
  mime_type?: string;
  shared_by?: string;
  download_url?: string;
}
export interface FileEntry extends SharedFile {
  fullscreen?: boolean;
  rel: string;
  focusKey?: string;
}
export const filesAtom = queryAtom(
  (signal) => requestJSON<{ files?: SharedFile[] }>("/api/files", { signal }),
  5000,
);
export const fileStackAtom = atom<FileEntry[]>([]);
export function fileLocation(href: string) {
  const path = sharedURL(href);
  if (!path || path.endsWith("/")) return null;
  const parts = path
    .slice("/share/".length)
    .split("/")
    .map((part) => {
      try {
        return decodeURIComponent(part);
      } catch {
        return part;
      }
    });
  const name = parts.pop();
  return name ? { folder: parts.join("/"), name, href: path } : null;
}
export function fileEntry(file: SharedFile, rel?: string): FileEntry {
  return { ...file, rel: rel ?? file.name };
}
const fileLookupAtom = atom<AbortController | null>(null);
export const openFileAtom = atom(null, (get, set, file: SharedFile) => {
  get(fileLookupAtom)?.abort();
  set(fileLookupAtom, null);
  set(fileStackAtom, [fileEntry(file)]);
});
export const deleteFileAtom = atom(null, async (get, set, file: SharedFile) => {
  if (!window.confirm(`Delete "${file.name}"? Links to it will stop working.`))
    return;
  try {
    const response = await fetch(
      `/api/files?path=${encodeURIComponent(file.path.replace(/^\/share\/?/, ""))}`,
      { method: "DELETE" },
    );
    if (!response.ok && response.status !== 404)
      throw new Error(await response.text());
  } catch (error) {
    set(
      notifyAtom,
      `Delete failed: ${error instanceof Error ? error.message : error}`,
    );
  }
  get(filesAtom).refresh();
});
// Open lookups live in the store. The last click wins, even if an earlier
// response arrives later.
export const openFileLinkAtom = atom(null, async (get, set, href: string) => {
  const location = fileLocation(href);
  if (!location) return;
  get(fileLookupAtom)?.abort();
  const controller = new AbortController();
  set(fileLookupAtom, controller);
  const timeout = setTimeout(() => {
    controller.abort();
    if (get(fileLookupAtom) === controller) {
      set(notifyAtom, "Preview timed out. Please try again.");
      set(fileLookupAtom, null);
    }
  }, 10000);
  try {
    const result = await requestJSON<{ files?: SharedFile[] }>(
      `/api/files${location.folder ? `?path=${encodeURIComponent(location.folder)}` : ""}`,
      { signal: controller.signal },
    );
    if (controller.signal.aborted || get(fileLookupAtom) !== controller) return;
    const file = result.files?.find(
      (item) => item.kind !== "directory" && item.name === location.name,
    );
    if (file)
      set(fileStackAtom, [
        fileEntry(file, [location.folder, file.name].filter(Boolean).join("/")),
      ]);
    else set(notifyAtom, `"${location.name}" no longer exists.`);
  } catch (error) {
    if (!controller.signal.aborted)
      set(
        notifyAtom,
        `Preview failed: ${error instanceof Error ? error.message : error}`,
      );
  } finally {
    clearTimeout(timeout);
    if (get(fileLookupAtom) === controller) set(fileLookupAtom, null);
  }
});
