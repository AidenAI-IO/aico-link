import { Loading } from "../ui/Loading";
import { useAtom, useAtomValue, useSetAtom } from "jotai";
import { useLayoutEffect, useMemo, useRef } from "react";
import { queryAtom } from "../api/query";
import { requestJSON } from "../api/client";
import { Modal } from "../ui/Modal";
import { bytes } from "../resources/model";
import { taskTime } from "../tasks/model";
import { sharedURL } from "../conversation/presentation";
import {
  fileEntry,
  fileStackAtom,
  type FileEntry,
  type SharedFile,
} from "./model";
import { readPreview } from "./preview";
import { FilePreview } from "./FilePreview";

export function fileMeta(file: SharedFile, withTime = false) {
  return [
    bytes(file.size),
    file.shared_by === "user" ? "Shared by you" : "Shared by Aico",
    withTime && file.modified ? taskTime(file.modified) : "",
  ]
    .filter(Boolean)
    .join(" · ");
}
function FolderPreview({ folder }: { folder: FileEntry }) {
  const query = useMemo(
    () =>
      queryAtom((signal) =>
        requestJSON<{ files?: SharedFile[] }>(
          `/api/files?path=${encodeURIComponent(folder.rel)}`,
          { signal },
        ),
      ),
    [folder.rel],
  );
  const { data, loading, error } = useAtomValue(query);
  const setStack = useSetAtom(fileStackAtom);
  const root = useRef<HTMLUListElement>(null);
  useLayoutEffect(() => {
    if (data && folder.focusKey)
      Array.from(root.current?.children || [])
        .find((item) => (item as HTMLElement).dataset.key === folder.focusKey)
        ?.querySelector("button")
        ?.focus();
  }, [data, folder.focusKey]);
  if (error)
    return <p className="file-preview-message">Could not list this folder.</p>;
  if (!data && loading) return <Loading label="Loading folder" />;
  if (!data) return null;
  const entries = [...(data.files || [])].sort(
    (a, b) =>
      Number(b.kind === "directory") - Number(a.kind === "directory") ||
      a.name.localeCompare(b.name, undefined, { numeric: true }),
  );
  if (!entries.length)
    return <p className="file-preview-message">This folder is empty.</p>;
  return (
    <ul className="inspector-list file-folder-list" ref={root}>
      {entries.map((entry) => (
        <li
          className="inspector-row file-row"
          key={entry.name}
          data-key={entry.name}
        >
          <button
            type="button"
            className="inspector-row-main"
            title={
              entry.kind === "directory"
                ? "Open folder"
                : `Preview · ${bytes(entry.size)}`
            }
            onClick={() =>
              setStack((stack) => [
                ...stack.slice(0, -1),
                { ...folder, focusKey: entry.name },
                fileEntry(entry, `${folder.rel}/${entry.name}`),
              ])
            }
          >
            <span className="inspector-row-name">
              {entry.name}
              {entry.kind === "directory" ? "/" : ""}
            </span>
            <span className="file-source">
              {entry.kind === "directory" ? "Folder" : bytes(entry.size)}
            </span>
          </button>
        </li>
      ))}
    </ul>
  );
}
function PreviewContent({ entry }: { entry: FileEntry }) {
  const query = useMemo(
    () => queryAtom((signal) => readPreview(entry, signal)),
    [entry],
  );
  const { data, loading, error } = useAtomValue(query);
  const framed = Boolean(
    data && !data.message && ["html", "pdf"].includes(data.kind),
  );
  // Card framing follows the preview state, not merely its extension: loading
  // and failed previews retain the normal padded, scrolling message layout.
  useLayoutEffect(() => {
    const card = document.querySelector("#fileModal .file-modal-card");
    card?.classList.toggle("framed", framed);
    return () => card?.classList.remove("framed");
  }, [framed]);
  return (
    <div
      className={`file-modal-body${framed ? " framed" : ""}`}
      id="fileModalBody"
    >
      {error ? (
        <p className="file-preview-message">{error}</p>
      ) : !data && loading ? (
        <Loading label="Loading file preview" />
      ) : data ? (
        <FilePreview file={entry} preview={data} />
      ) : null}
    </div>
  );
}
function FileDialog() {
  const [stack, setStack] = useAtom(fileStackAtom);
  const entry = stack[stack.length - 1];
  const parent = stack[stack.length - 2];
  const directory = entry.kind === "directory";
  const close = () => setStack([]);
  const heading = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    if (stack.length > 1)
      heading.current
        ?.querySelector<HTMLButtonElement>("#fileModalBack")
        ?.focus();
  }, [stack.length]);
  return (
    <Modal
      id="fileModal"
      titleId="fileModalTitle"
      className={
        entry.fullscreen ? "file-modal-card fullscreen" : "file-modal-card"
      }
      close={close}
    >
      <div className="state-detail-header" ref={heading}>
        <button
          type="button"
          className={`state-detail-close file-modal-back${parent ? "" : " hidden"}`}
          id="fileModalBack"
          aria-label="Back"
          title={parent ? `Back to ${parent.name}` : ""}
          onClick={() => {
            setStack((current) => current.slice(0, -1));
            if (stack.length === 2)
              heading.current
                ?.querySelector<HTMLButtonElement>("#fileModalClose")
                ?.focus();
          }}
        >
          ‹
        </button>
        <div className="file-modal-heading">
          <div className="message-role" id="fileModalMeta">
            {directory
              ? ["Folder", taskTime(entry.modified)].filter(Boolean).join(" · ")
              : fileMeta(entry, true)}
          </div>
          <strong id="fileModalTitle">
            {entry.name}
            {directory ? "/" : ""}
          </strong>
        </div>
        <div className="file-modal-actions">
          {!directory && (
            <a
              className="file-download-btn"
              id="fileModalDownload"
              href={sharedURL(entry.download_url)}
              download={entry.name}
            >
              Download
            </a>
          )}
          <button
            type="button"
            data-autofocus
            className="state-detail-close"
            id="fileModalClose"
            aria-label="Close file preview"
            onClick={close}
          >
            ×
          </button>
        </div>
      </div>
      {directory ? (
        <div className="file-modal-body" id="fileModalBody">
          <FolderPreview key={entry.rel} folder={entry} />
        </div>
      ) : (
        <PreviewContent key={entry.rel} entry={entry} />
      )}
    </Modal>
  );
}
export function FileModal() {
  return useAtomValue(fileStackAtom).length ? <FileDialog /> : null;
}
