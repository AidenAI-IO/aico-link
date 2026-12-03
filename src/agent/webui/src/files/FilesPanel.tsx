import { useAtomValue, useSetAtom } from "jotai";
import { bytes } from "../resources/model";
import { deleteFileAtom, filesAtom, openFileAtom } from "./model";
import { Loading } from "../ui/Loading";

export function FilesPanel() {
  const query = useAtomValue(filesAtom);
  const open = useSetAtom(openFileAtom);
  const remove = useSetAtom(deleteFileAtom);
  const files = [...(query.data?.files || [])].sort((a, b) =>
    String(b.modified).localeCompare(String(a.modified)),
  );
  return (
    <section className="inspector-section" aria-labelledby="filesTitle">
      <h2 className="inspector-section-title" id="filesTitle">
        Shared files
      </h2>
      <ul className="inspector-list file-list" id="fileList">
        {files.map((file) => (
          <li
            className="inspector-row file-row"
            key={file.path}
            data-key={file.path}
          >
            <button
              type="button"
              className="inspector-row-main"
              title={
                file.kind === "directory"
                  ? "Open folder"
                  : `Preview · ${bytes(file.size)}`
              }
              onClick={() => open(file)}
            >
              <span className="inspector-row-name">
                {file.name}
                {file.kind === "directory" ? "/" : ""}
              </span>
              <span className="file-source">
                {file.kind === "directory"
                  ? "Folder"
                  : file.shared_by === "user"
                    ? "Shared by you"
                    : "Shared by Aico"}
              </span>
            </button>
            {file.kind !== "directory" && (
              <button
                type="button"
                className="inspector-row-remove"
                title="Delete file"
                aria-label={`Delete ${file.name}`}
                onClick={() => void remove(file)}
              >
                ×
              </button>
            )}
          </li>
        ))}
      </ul>
      {query.loading && !files.length && (
        <Loading label="Loading shared files" />
      )}
      {!query.loading && (!files.length || query.error) && (
        <p className="inspector-empty" id="fileEmpty">
          {query.error ? "Shared files are unavailable." : "No shared files."}
        </p>
      )}
    </section>
  );
}
