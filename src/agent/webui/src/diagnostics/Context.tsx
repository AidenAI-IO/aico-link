import { useAtomValue } from "jotai";
import { useEffect, useRef, useState } from "react";
import { contextAtom, type ContextDump } from "./model";
import { InventoryHeader } from "./shared";
import { Loading } from "../ui/Loading";

interface Attachment {
  role: string;
  name: string;
  mime: string;
}
function ContextColumn({
  role,
  dump,
  open,
}: {
  role: "user" | "backend";
  dump?: ContextDump;
  open(value: Attachment): void;
}) {
  return (
    <section className={role}>
      <div className="title">
        <h2>{role === "user" ? "User agent" : "Backend agent"}</h2>
        <span className="session">
          {dump?.session_id || "no active session"}
        </span>
      </div>
      <div key={dump?.session_id}>
        {dump?.messages?.length ? (
          dump.messages.map((message, index) => {
            const body = [
              message.content,
              message.tool_calls && JSON.stringify(message.tool_calls, null, 2),
              message.tool_results &&
                JSON.stringify(message.tool_results, null, 2),
            ]
              .filter(Boolean)
              .join("\n\n");
            return (
              <article
                className="message"
                data-role={message.role}
                key={message.id || `${message.role}:${index}`}
              >
                <div className="role">{message.role}</div>
                <div>{body}</div>
                {Boolean(message.attachments?.length) && (
                  <div className="attachments">
                    {message.attachments?.map((attachment, at) => {
                      const name = attachment.file_path?.split("/").pop();
                      return name ? (
                        <button
                          className="attachment"
                          type="button"
                          key={`${name}:${at}`}
                          title={attachment.mime_type || "attachment"}
                          aria-label={`Open ${name}`}
                          onClick={() =>
                            open({
                              role,
                              name,
                              mime: attachment.mime_type || "",
                            })
                          }
                        >
                          {attachment.mime_type?.startsWith("image/")
                            ? "▧"
                            : "↗"}
                        </button>
                      ) : null;
                    })}
                  </div>
                )}
                {message.usage && (
                  <div className="usage">
                    {(
                      [
                        ["Input", message.usage.input_tokens],
                        ["Output", message.usage.output_tokens],
                        ["Total", message.usage.total_tokens],
                      ] as const
                    ).map(([name, value]) => (
                      <span key={name}>
                        {name} <strong>{value || 0}</strong>
                      </span>
                    ))}
                  </div>
                )}
              </article>
            );
          })
        ) : (
          <div className="empty">No messages in this context.</div>
        )}
      </div>
    </section>
  );
}
function AttachmentDialog({
  value,
  close,
}: {
  value: Attachment;
  close(): void;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    const dialog = ref.current!;
    const previous = document.activeElement;
    dialog.showModal();
    return () => {
      dialog.close();
      if (previous instanceof HTMLElement && previous.isConnected)
        previous.focus({ preventScroll: true });
    };
  }, []);
  const url = `/api/context/attachment?role=${encodeURIComponent(value.role)}&attachment=${encodeURIComponent(value.name)}`;
  return (
    <dialog
      ref={ref}
      aria-labelledby="attachmentTitle"
      onCancel={(event) => {
        event.preventDefault();
        close();
      }}
      onClick={(event) => {
        if (event.target === event.currentTarget) close();
      }}
    >
      <div className="modal-head">
        <strong id="attachmentTitle">{value.name}</strong>
        <button
          className="modal-close"
          type="button"
          aria-label="Close attachment"
          onClick={close}
        >
          ×
        </button>
      </div>
      <div className="modal-body">
        {value.mime.startsWith("image/") ? (
          <img src={url} alt={value.name} />
        ) : value.mime.startsWith("audio/") ? (
          <audio controls src={url} />
        ) : value.mime.startsWith("video/") ? (
          <video controls src={url} />
        ) : (
          <iframe title={value.name} sandbox="" src={url} />
        )}
      </div>
    </dialog>
  );
}
export function ContextPage() {
  const query = useAtomValue(contextAtom);
  const [attachment, setAttachment] = useState<Attachment | null>(null);
  return (
    <>
      <InventoryHeader title="Context" query={query} />
      {query.error && (
        <p role="alert" className="error page-error">
          {query.error}
          {query.data ? " · Showing the last successful snapshot." : ""}
        </p>
      )}
      <main>
        {query.loading && !query.data ? (
          <Loading label="Loading context snapshot" lines={6} />
        ) : query.data ? (
          <>
            <ContextColumn
              role="user"
              dump={query.data?.user}
              open={setAttachment}
            />
            <ContextColumn
              role="backend"
              dump={query.data?.backend}
              open={setAttachment}
            />
          </>
        ) : null}
      </main>
      {attachment && (
        <AttachmentDialog
          value={attachment}
          close={() => setAttachment(null)}
        />
      )}
    </>
  );
}
