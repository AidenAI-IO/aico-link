import { atom } from "jotai/vanilla";
import { runtimeAtom } from "../state";
import { filesAtom, type SharedFile } from "../files/model";
import type { MessageAttachment } from "../conversation/types";

export interface DraftAttachment extends MessageAttachment {
  id: number;
  size: number;
  path?: string;
}
export interface ComposerHint {
  text: string;
  error?: boolean;
  sticky?: boolean;
  login?: boolean;
}
export const draftsAtom = atom<DraftAttachment[]>([]);
export const uploadPendingAtom = atom(false);
export const composerHintAtom = atom<ComposerHint>({ text: "" });
const uploadJobAtom = atom<AbortController | null>(null);
let attachmentId = 0;
export const maxImages = 4;
export const maxAttachments = 16;

export function imageFile(file: File) {
  return (
    file.type.toLowerCase().startsWith("image/") ||
    /\.(png|jpe?g|gif|webp|bmp|tiff?)$/i.test(file.name)
  );
}
export function clipboardImages(data: DataTransfer | null) {
  if (!data) return [];
  const files = Array.from(data.items || [])
    .filter((item) => item.kind === "file" && item.type.startsWith("image/"))
    .map((item) => item.getAsFile())
    .filter((file): file is File => Boolean(file));
  return files.length ? files : Array.from(data.files || []).filter(imageFile);
}
function imageType(file: File) {
  if (file.type.startsWith("image/")) return file.type.toLowerCase();
  const ext = /\.([^.]+)$/.exec(file.name.toLowerCase())?.[1] || "png";
  return (
    (
      {
        jpg: "image/jpeg",
        jpeg: "image/jpeg",
        tif: "image/tiff",
        tiff: "image/tiff",
      } as Record<string, string>
    )[ext] || `image/${ext}`
  );
}
function readImage(file: File, signal: AbortSignal) {
  return new Promise<string>((resolve, reject) => {
    const reader = new FileReader();
    const abort = () => {
      reader.abort();
      reject(new DOMException("Aborted", "AbortError"));
    };
    signal.addEventListener("abort", abort, { once: true });
    reader.onload = () => {
      signal.removeEventListener("abort", abort);
      resolve(String(reader.result));
    };
    reader.onerror = () => {
      signal.removeEventListener("abort", abort);
      reject(reader.error || new Error("Failed to read image."));
    };
    if (signal.aborted) abort();
    else reader.readAsDataURL(file);
  });
}
class UploadError extends Error {
  constructor(
    message: string,
    public loginRequired = false,
  ) {
    super(message);
  }
}
async function uploadFile(file: File, signal: AbortSignal) {
  if (file.size > 100 * 1024 * 1024)
    throw new Error(`File exceeds the 100 MiB limit: ${file.name}`);
  const form = new FormData();
  form.append("file", file, file.name);
  const controller = new AbortController();
  const abort = () => controller.abort();
  signal.addEventListener("abort", abort, { once: true });
  const timeout = setTimeout(abort, 300000);
  try {
    signal.throwIfAborted();
    const response = await fetch("/api/files", {
      method: "POST",
      body: form,
      signal: controller.signal,
    });
    if (!response.ok) {
      const text = await response.text();
      let code = "";
      try {
        code = JSON.parse(text).error;
      } catch {
        /* Plain HTTP error text. */
      }
      throw new UploadError(
        code === "lan_access_disabled"
          ? "LAN access is off. Connect over USB and enable it in Settings."
          : text || "Upload failed",
        response.status === 401 && code === "login_required",
      );
    }
    return (await response.json()) as SharedFile;
  } finally {
    clearTimeout(timeout);
    signal.removeEventListener("abort", abort);
  }
}
export const clearDraftsAtom = atom(null, (get, set) => {
  get(uploadJobAtom)?.abort();
  set(uploadJobAtom, null);
  set(uploadPendingAtom, false);
  set(draftsAtom, []);
  set(composerHintAtom, { text: "" });
});
export const removeDraftAtom = atom(null, (get, set, id: number) =>
  set(
    draftsAtom,
    get(draftsAtom).filter((draft) => draft.id !== id),
  ),
);

export const addAttachmentsAtom = atom(
  null,
  async (
    get,
    set,
    files: File[],
    source: "selected" | "pasted" = "selected",
  ) => {
    if (!files.length) return;
    if (get(uploadPendingAtom) || get(runtimeAtom).busy) {
      set(composerHintAtom, {
        text: "Attachments can be added after the current operation finishes.",
        error: true,
      });
      return;
    }
    const job = new AbortController();
    set(uploadJobAtom, job);
    set(uploadPendingAtom, true);
    let skipped = 0;
    let failed = 0;
    let firstError = "";
    let uploaded = false;
    try {
      for (const file of files) {
        if (get(uploadJobAtom) !== job) return;
        if (get(draftsAtom).length >= maxAttachments) {
          skipped++;
          continue;
        }
        try {
          let draft: DraftAttachment;
          if (imageFile(file)) {
            if (
              get(draftsAtom).filter((item) => item.kind === "image").length >=
              maxImages
            ) {
              skipped++;
              continue;
            }
            const id = ++attachmentId;
            const dataURL = await readImage(file, job.signal);
            const mime = imageType(file);
            const ext = mime === "image/jpeg" ? "jpg" : mime.slice(6);
            draft = {
              id,
              kind: "image",
              name:
                file.name.trim() ||
                `${source === "pasted" ? "pasted-image" : "image"}-${id}.${ext}`,
              mime_type: mime,
              data: dataURL.slice(dataURL.indexOf(",") + 1),
              size: file.size,
            };
          } else {
            set(composerHintAtom, {
              text: `Uploading ${file.name}…`,
              sticky: true,
            });
            const fileInfo = await uploadFile(file, job.signal);
            draft = {
              ...fileInfo,
              id: ++attachmentId,
              kind: "file",
              size: fileInfo.size ?? file.size,
            };
            uploaded = true;
          }
          if (get(uploadJobAtom) !== job || job.signal.aborted) return;
          set(draftsAtom, (items) => [...items, draft]);
        } catch (error) {
          if (job.signal.aborted) return;
          if (error instanceof UploadError && error.loginRequired) throw error;
          failed++;
          if (!firstError)
            firstError =
              error instanceof Error && error.name === "AbortError"
                ? "Upload timed out. Please try again."
                : error instanceof Error
                  ? error.message
                  : String(error);
        }
      }
      const hints = [
        failed
          ? `${failed} ${failed === 1 ? "file" : "files"} could not be attached. ${firstError}`
          : "",
        skipped
          ? `${skipped} ${skipped === 1 ? "file" : "files"} skipped. Attach up to ${maxImages} images and ${maxAttachments} files/images in total.`
          : "",
      ].filter(Boolean);
      set(composerHintAtom, { text: hints.join(" "), error: hints.length > 0 });
    } catch (error) {
      if (error instanceof UploadError && error.loginRequired)
        set(composerHintAtom, {
          text: "Sign in to upload files, then select the file again. ",
          error: true,
          sticky: true,
          login: true,
        });
    } finally {
      if (get(uploadJobAtom) === job) {
        set(uploadJobAtom, null);
        set(uploadPendingAtom, false);
      }
      if (uploaded) get(filesAtom).refresh();
    }
  },
);

export function attachmentPayload(items: DraftAttachment[]) {
  return items.map(
    ({
      kind,
      name,
      mime_type,
      data,
      size,
      path,
      download_url,
      transcript,
    }) => ({
      kind,
      name,
      mime_type,
      data,
      size,
      path,
      download_url,
      transcript: transcript || "",
    }),
  );
}
