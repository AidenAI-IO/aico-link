import { useLayoutEffect, useState } from "react";
import { withPreviewBase, type Preview } from "./preview";
import type { SharedFile } from "./model";

export function FilePreview({
  file,
  preview,
  hover = false,
}: {
  file: SharedFile;
  preview: Preview;
  hover?: boolean;
}) {
  const [url, setURL] = useState("");
  const blob = preview.blob;
  useLayoutEffect(() => {
    if (!blob) {
      setURL("");
      return;
    }
    const current = URL.createObjectURL(blob);
    setURL(current);
    return () => URL.revokeObjectURL(current);
  }, [blob]);
  const prefix = hover ? "shared-link-preview" : "file-preview";
  if (preview.message)
    return <p className="file-preview-message">{preview.message}</p>;
  if (preview.kind === "html")
    return (
      <iframe
        className={`${prefix}-html`}
        sandbox="allow-scripts"
        referrerPolicy="no-referrer"
        title={file.name || "HTML preview"}
        tabIndex={hover ? -1 : undefined}
        srcDoc={withPreviewBase(preview.text || "", file.download_url)}
      />
    );
  if (preview.kind === "text")
    return (
      <pre className={`${prefix}-text`}>
        {(preview.text || (hover ? "(empty file)" : "")) +
          (preview.truncated ? "\n…" : "")}
      </pre>
    );
  if (!url) return null;
  if (preview.kind === "image")
    return (
      <img
        className={`${prefix}-image`}
        src={url}
        alt={hover ? "" : file.name}
      />
    );
  if (preview.kind === "pdf")
    return <iframe className="file-preview-pdf" src={url} title={file.name} />;
  if (preview.kind === "video")
    return <video className="file-preview-video" controls src={url} />;
  if (preview.kind === "audio")
    return <audio className="file-preview-audio" controls src={url} />;
  return null;
}
