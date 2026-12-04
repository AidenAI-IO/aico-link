import { useAtom } from "jotai";
import { StateDetails, ToolSection, Payload } from "./MessageContent";
import { Thumbnail, Thumbnails } from "./overlays";
import {
  markerContent,
  markerType,
  messageImages,
  payloadText,
  screenshot,
  type ConversationImage,
} from "./presentation";
import { messageIdentity, toolGroupEntries } from "./projection";
import { expandedToolEntriesAtom, openToolMessagesAtom } from "./store";
import type { ConversationMessage, ToolEntry } from "./types";

type Tool = Extract<ToolEntry, { kind: "tool" }>;
const nameOf = (entry: Tool) =>
  entry.call?.tool_name || entry.result?.tool_name || "tool";
const statusOf = (entry: Tool) =>
  !entry.result
    ? "pending"
    : entry.result.is_error || entry.result.tool_error
      ? "error"
      : "ok";

function Result({ message }: { message: ConversationMessage }) {
  const image = screenshot(message);
  if (!image)
    return (
      <ToolSection
        label={message.is_error || message.tool_error ? "Error" : "Result"}
        error={Boolean(message.is_error || message.tool_error)}
        text={message.content || ""}
      />
    );
  const metadata: [string, unknown][] = [
    ["Format", image.format || "jpeg"],
    ["Width", image.width],
    ["Height", image.height],
    ["Bytes", image.size],
  ];
  if (image.action_output) metadata.unshift(["Action", image.action_output]);
  return (
    <>
      <div className="tool-section">
        <div className="tool-section-label">Screenshot</div>
        <div className="tool-meta-grid">
          {metadata.map(([key, value]) => (
            <div className="tool-meta-item" key={key}>
              <div className="tool-meta-key">{key}</div>
              <div className="tool-meta-value">
                {value == null
                  ? ""
                  : typeof value === "object"
                    ? JSON.stringify(value)
                    : String(value)}
              </div>
            </div>
          ))}
        </div>
      </div>
      <div className="screenshot-preview">
        <img alt="Screenshot preview" src={messageImages(message)[0]?.src} />
      </div>
      <details className="tool-details">
        <summary>Raw payload</summary>
        <Payload text={message.content || ""} />
      </details>
    </>
  );
}

function Entry({
  entry,
  images,
  imagePositions,
  expanded,
  toggle,
}: {
  entry: ToolEntry;
  images: ConversationImage[];
  imagePositions: Map<string, number>;
  expanded: boolean;
  toggle(): void;
}) {
  const status = entry.kind === "tool" ? statusOf(entry) : "state";
  const entryImages =
    entry.kind === "marker"
      ? messageImages(entry.message)
      : entry.result
        ? messageImages(entry.result)
        : [];
  const owner = entry.kind === "marker" ? entry.message : entry.result;
  const index = owner ? (imagePositions.get(messageIdentity(owner)) ?? -1) : -1;
  const content = entry.kind === "marker" ? markerContent(entry.message) : "";
  return (
    <div className={`tool-entry ${status}${expanded ? " open" : ""}`}>
      <div className="tool-entry-head">
        <button
          type="button"
          className="tool-entry-row"
          data-tool-entry-key={entry.key}
          aria-expanded={expanded}
          onClick={toggle}
        >
          <span className="tool-entry-verb">
            {entry.kind === "tool"
              ? status === "pending"
                ? "Calling"
                : status === "error"
                  ? "Failed"
                  : "Called"
              : markerType(entry.message) === "notice"
                ? "Notice"
                : "State"}
          </span>
          <span className="tool-entry-name">
            {entry.kind === "tool"
              ? nameOf(entry)
              : entryImages.length
                ? entryImages.length === 1
                  ? "screenshot"
                  : `${entryImages.length} images`
                : ""}
          </span>
          <span className="tool-entry-preview">
            {entry.kind === "tool"
              ? payloadText(entry.call?.tool_input || "", true)
              : content.split("\n").find((line) => line.trim())}
          </span>
          <span className="tool-chevron" aria-hidden="true" />
        </button>
        {entryImages.length > 0 && (
          <Thumbnail
            images={index >= 0 ? images : entryImages}
            index={Math.max(0, index)}
          />
        )}
      </div>
      {expanded && (
        <div className="tool-entry-detail">
          {entry.kind === "marker" ? (
            <StateDetails message={entry.message} />
          ) : (
            <>
              {entry.call && (
                <ToolSection
                  label="Call"
                  text={entry.call.tool_input || "{}"}
                />
              )}
              {entry.result ? (
                <Result message={entry.result} />
              ) : (
                <div className="tool-section-label">Waiting for result…</div>
              )}
            </>
          )}
        </div>
      )}
    </div>
  );
}

export function ToolGroup({ messages }: { messages: ConversationMessage[] }) {
  const [openMessages, setOpenMessages] = useAtom(openToolMessagesAtom);
  const [expanded, setExpanded] = useAtom(expandedToolEntriesAtom);
  const keys = messages.map(messageIdentity);
  const open = keys.some((key) => openMessages.has(key));
  const entries = toolGroupEntries(messages);
  const tools = entries.filter((entry): entry is Tool => entry.kind === "tool");
  const pending = tools.filter((entry) => statusOf(entry) === "pending");
  const failed = tools.filter((entry) => statusOf(entry) === "error").length;
  const names = new Map<string, number>();
  tools.forEach((entry) =>
    names.set(nameOf(entry), (names.get(nameOf(entry)) || 0) + 1),
  );
  const details = [
    Array.from(names, ([name, count]) =>
      count > 1 ? `${name} ×${count}` : name,
    ).join(", "),
  ];
  const states = entries.length - tools.length;
  if (states) details.push(`${states} state update${states === 1 ? "" : "s"}`);
  const images: ConversationImage[] = [];
  const imagePositions = new Map<string, number>();
  messages.forEach((message) => {
    imagePositions.set(messageIdentity(message), images.length);
    images.push(...messageImages(message));
  });
  return (
    <article className={`tool-group${open ? " open" : ""}`}>
      <div className="tool-group-head">
        <button
          type="button"
          className={`tool-group-summary${pending.length ? " pending" : ""}`}
          aria-expanded={open}
          onClick={() =>
            setOpenMessages((current) => {
              const next = new Set(current);
              keys.forEach((key) => {
                if (open) next.delete(key);
                else next.add(key);
              });
              return next;
            })
          }
        >
          <span className="tool-group-title">
            {pending.length
              ? `Running ${nameOf(pending[pending.length - 1])}…`
              : `Ran ${tools.length} tool${tools.length === 1 ? "" : "s"}`}
          </span>
          <span className="tool-group-meta">
            {details.filter(Boolean).join(" · ")}
          </span>
          {failed > 0 && (
            <span className="tool-group-error">{failed} failed</span>
          )}
          <span className="tool-chevron" aria-hidden="true" />
        </button>
        <Thumbnails images={images} />
      </div>
      <div className="tool-group-list">
        {open &&
          entries.map((entry) => (
            <Entry
              key={entry.key}
              entry={entry}
              images={images}
              imagePositions={imagePositions}
              expanded={expanded.has(entry.key)}
              toggle={() =>
                setExpanded((current) => {
                  const next = new Set(current);
                  if (next.has(entry.key)) next.delete(entry.key);
                  else next.add(entry.key);
                  return next;
                })
              }
            />
          ))}
      </div>
    </article>
  );
}
