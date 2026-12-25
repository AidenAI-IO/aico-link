import DOMPurify from "dompurify";
import { sharedURL } from "../conversation/presentation";
import type { SharedFile } from "./model";

const imageTypes: Record<string, string> = {
  png: "image/png",
  jpg: "image/jpeg",
  jpeg: "image/jpeg",
  gif: "image/gif",
  webp: "image/webp",
  bmp: "image/bmp",
  svg: "image/svg+xml",
};
const mediaTypes: Record<string, string> = {
  mp4: "video/mp4",
  webm: "video/webm",
  mov: "video/mp4",
  mp3: "audio/mpeg",
  wav: "audio/wav",
  m4a: "audio/mp4",
  ogg: "audio/ogg",
};
const textExtensions = new Set([
  "txt",
  "md",
  "markdown",
  "log",
  "csv",
  "tsv",
  "json",
  "jsonl",
  "yaml",
  "yml",
  "toml",
  "ini",
  "conf",
  "cfg",
  "xml",
  "css",
  "js",
  "mjs",
  "ts",
  "py",
  "go",
  "rs",
  "c",
  "h",
  "cc",
  "cpp",
  "hpp",
  "java",
  "kt",
  "swift",
  "sh",
  "bash",
  "zsh",
  "sql",
  "diff",
  "patch",
]);
export type PreviewKind =
  "image" | "pdf" | "html" | "video" | "audio" | "text" | "";
export interface Preview {
  kind: PreviewKind;
  text?: string;
  blob?: Blob;
  message?: string;
  truncated?: boolean;
}
export function extension(name: string) {
  return /\.([^.]+)$/.exec(name.toLowerCase())?.[1] || "";
}
export function previewKind(file: SharedFile): PreviewKind {
  const ext = extension(file.name);
  if (imageTypes[ext]) return "image";
  if (ext === "pdf") return "pdf";
  if (["html", "htm"].includes(ext)) return "html";
  if (mediaTypes[ext])
    return mediaTypes[ext].startsWith("video/") ? "video" : "audio";
  return textExtensions.has(ext) || file.mime_type?.startsWith("text/")
    ? "text"
    : "";
}
export async function readPreview(
  file: SharedFile,
  signal: AbortSignal,
  hover = false,
): Promise<Preview> {
  const kind = previewKind(file);
  const limit =
    kind === "text"
      ? hover
        ? 4096
        : 512 << 10
      : kind === "html"
        ? (hover ? 1 : 5) << 20
        : (hover ? 8 : 20) << 20;
  if (!kind || (hover && !["image", "html", "text"].includes(kind)))
    return {
      kind: "",
      message: "No preview for this file type. Download it to open it.",
    };
  if (file.size > limit && !(hover && kind === "text"))
    return {
      kind: "",
      message: "This file is too large to preview. Download it to open it.",
    };
  const url = sharedURL(file.download_url);
  if (!url) throw new Error("Invalid shared-file URL.");
  const response = await fetch(url, {
    signal,
    headers: hover && kind === "text" ? { Range: "bytes=0-4095" } : undefined,
  });
  if (!response.ok)
    throw new Error(
      response.status === 404
        ? "This file no longer exists."
        : "Preview failed.",
    );
  const reader = response.body?.getReader();
  const chunks: Uint8Array<ArrayBuffer>[] = [];
  let size = 0;
  const range = /bytes\s+\d+-(\d+)\/(\d+|\*)/i.exec(
    response.headers.get("Content-Range") || "",
  );
  let truncated =
    hover &&
    kind === "text" &&
    response.status === 206 &&
    (!range || range[2] === "*" || Number(range[1]) + 1 < Number(range[2]));
  if (reader) {
    try {
      while (true) {
        const { done, value } = await reader.read();
        if (done) break;
        if (size + value.length > limit) {
          if (hover && kind === "text") {
            truncated = true;
            chunks.push(value.slice(0, Math.max(0, limit - size)));
            size = limit;
            break;
          }
          throw new Error(
            "This file is too large to preview. Download it to open it.",
          );
        }
        chunks.push(value);
        size += value.length;
      }
    } finally {
      await reader.cancel();
      reader.releaseLock();
    }
  } else {
    const bytes = new Uint8Array(await response.arrayBuffer());
    if (bytes.length > limit) truncated = true;
    if (bytes.length > limit && !(hover && kind === "text"))
      throw new Error(
        "This file is too large to preview. Download it to open it.",
      );
    chunks.push(bytes.slice(0, limit));
  }
  const mime =
    imageTypes[extension(file.name)] ||
    mediaTypes[extension(file.name)] ||
    (kind === "pdf" ? "application/pdf" : "text/plain");
  const blob = new Blob(chunks, { type: mime });
  if (["text", "html"].includes(kind)) {
    const content = new Uint8Array(
      chunks.reduce((total, chunk) => total + chunk.length, 0),
    );
    let offset = 0;
    for (const chunk of chunks) {
      content.set(chunk, offset);
      offset += chunk.length;
    }
    return {
      kind,
      text: new TextDecoder().decode(content).replace(/\uFFFD+$/, ""),
      truncated,
    };
  }
  return { kind, blob };
}

// SVG draws shapes and fills defined elsewhere in the same document. Any other
// reference would leave it.
const purifier = DOMPurify(window);
purifier.addHook("uponSanitizeAttribute", (_, attribute) => {
  if (
    /^(xlink:)?href$/.test(attribute.attrName) &&
    !attribute.attrValue.startsWith("#")
  )
    attribute.keepAttr = false;
});

// The same generated file can also be opened from the files panel or a hover.
export function offlineDocument(html: string) {
  const body = purifier.sanitize(html, {
    WHOLE_DOCUMENT: true,
    USE_PROFILES: { html: true, svg: true },
    ADD_TAGS: ["use"],
    FORBID_TAGS: [
      "meta",
      "base",
      "link",
      "form",
      "iframe",
      "object",
      "embed",
      "a",
      "foreignObject",
    ],
    FORBID_ATTR: ["srcset", "target", "action", "ping"],
  });
  return `<!doctype html><meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; img-src data:; base-uri 'none'; form-action 'none'">${body}`;
}
