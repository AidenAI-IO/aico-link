import { useSetAtom } from "jotai";
import { useEffect, useRef, useState } from "react";
import { Markdown } from "./Markdown";
import { galleryAtom } from "./overlays";
import { SharedLink } from "../files/SharedLink";
import {
  attachmentSource,
  markerContent,
  markerType,
  payloadText,
  sharedURL,
  stateRows,
} from "./presentation";
import type { ConversationMessage, MessageAttachment } from "./types";

export function CollapsibleLine({
  text,
  speech = false,
  streaming = false,
}: {
  text: string;
  speech?: boolean;
  streaming?: boolean;
}) {
  const [expanded, setExpanded] = useState(false);
  const label = speech ? "Spoken aloud" : "Reasoning";
  return (
    <div
      className={`collapsible-line ${speech ? "tts-block" : "message-reasoning"}${expanded ? " expanded" : ""}${streaming ? " streaming" : ""}`}
      role="button"
      tabIndex={0}
      aria-label={label}
      aria-expanded={expanded}
      title={expanded ? label : label + " · click to show all"}
      onClick={(event) => {
        const selection = window.getSelection();
        if (
          selection &&
          !selection.isCollapsed &&
          event.currentTarget.contains(selection.anchorNode)
        )
          return;
        setExpanded((value) => !value);
      }}
      onKeyDown={(event) => {
        if (event.key === "Enter" || event.key === " ") {
          event.preventDefault();
          setExpanded((value) => !value);
        }
      }}
    >
      <span
        className={`line-icon ${speech ? "tts-icon" : "reasoning-icon"}`}
        aria-hidden="true"
      />
      <span className={`line-text ${speech ? "tts-text" : "reasoning-text"}`}>
        {text}
      </span>
    </div>
  );
}

export function Attachments({ items = [] }: { items?: MessageAttachment[] }) {
  const show = useSetAtom(galleryAtom);
  if (!items.length) return null;
  return (
    <div className="message-attachments">
      {items.map((item, index) => {
        if (item.kind === "image") {
          const src = attachmentSource(item);
          if (!src) return null;
          const zoom = () =>
            show({
              images: [{ src, caption: item.name || "Image" }],
              index: 0,
            });
          return (
            <img
              key={index}
              className="attachment-image zoomable"
              src={src}
              alt={item.name || "Image attachment"}
              tabIndex={0}
              role="button"
              aria-label={`View ${item.name || "image"} full size`}
              onClick={zoom}
              onKeyDown={(event) => {
                if (event.key === "Enter" || event.key === " ") {
                  event.preventDefault();
                  zoom();
                }
              }}
            />
          );
        }
        if (item.kind === "audio")
          return (
            <div className="attachment-card" key={index}>
              <audio controls src={attachmentSource(item)} />
              {item.transcript && (
                <div className="attachment-transcript">
                  Transcript: {item.transcript}
                </div>
              )}
            </div>
          );
        const href = sharedURL(item.download_url);
        return href ? (
          <SharedLink
            key={index}
            className="shared-file-link"
            href={href}
            target="_blank"
            rel="noopener noreferrer"
          >
            {item.name || decodeName(href)}
          </SharedLink>
        ) : null;
      })}
    </div>
  );
}

function decodeName(path: string) {
  const name = path.split("/").pop() || "File";
  try {
    return decodeURIComponent(name);
  } catch {
    return name;
  }
}

export function StateDetails({ message }: { message: ConversationMessage }) {
  const content = markerContent(message);
  const rows = markerType(message) === "state" ? stateRows(content) : null;
  return (
    <>
      {rows ? (
        <table className="state-detail-table">
          <tbody>
            {rows.map((row, index) => (
              <tr key={index}>
                <th scope="row">{row.key}</th>
                <td>{row.value}</td>
              </tr>
            ))}
          </tbody>
        </table>
      ) : content ? (
        <pre className="state-detail-copy">{content}</pre>
      ) : null}
      <Attachments items={message.attachments} />
      {!content && !message.attachments?.length && (
        <div className="state-detail-empty">
          No {markerType(message)} details.
        </div>
      )}
    </>
  );
}

// Tokenize formatted JSON into React text nodes; raw output never becomes HTML.
export function Payload({ text }: { text: string }) {
  const formatted = payloadText(text);
  const tokens = formatted.split(
    /("(?:\\.|[^"\\])*"(?=\s*:)|"(?:\\.|[^"\\])*"|-?\b\d+(?:\.\d+)?(?:[eE][+-]?\d+)?\b|\btrue\b|\bfalse\b|\bnull\b)/g,
  );
  return (
    <pre className="tool-block json-highlight">
      {tokens.map((token, index) => {
        const kind = token.startsWith('"')
          ? /^\s*:/.test(tokens[index + 1] || "")
            ? "key"
            : "string"
          : /^(true|false)$/.test(token)
            ? "boolean"
            : token === "null"
              ? "null"
              : /^-?\d/.test(token)
                ? "number"
                : "";
        return kind ? (
          <span key={index} className={`json-${kind}`}>
            {token}
          </span>
        ) : (
          token
        );
      })}
    </pre>
  );
}

export function ToolSection({
  label,
  text,
  error = false,
}: {
  label: string;
  text: string;
  error?: boolean;
}) {
  return (
    <div className="tool-section">
      <div className={`tool-section-label${error ? " error" : ""}`}>
        {label}
      </div>
      <Payload text={text} />
    </div>
  );
}

export function Recording({
  file,
  duration,
}: {
  file: string;
  duration?: number;
}) {
  const [status, setStatus] = useState<"idle" | "playing" | "error">("idle");
  const audio = useRef<HTMLAudioElement | null>(null);
  useEffect(
    () => () => {
      audio.current?.pause();
    },
    [],
  );
  const playing = status === "playing";
  const label = playing
    ? "Pause recording"
    : status === "error"
      ? "Retry playback"
      : "Play recording";

  function togglePlayback() {
    if (playing) {
      audio.current?.pause();
      setStatus("idle");
      return;
    }
    if (!audio.current || status === "error") {
      const player = new Audio(
        "/api/audio/" + encodeURIComponent(file.split("/").pop() || file),
      );
      audio.current = player;
      player.onended = () => setStatus("idle");
      player.onerror = () => setStatus("error");
    }
    setStatus("playing");
    void audio.current.play().catch((error) => {
      if (error.name !== "AbortError") setStatus("error");
    });
  }

  return (
    <button
      className="message-voice audio-playback-btn"
      type="button"
      aria-label={label}
      title={duration ? `${label} · ${(duration / 1000).toFixed(1)}s` : label}
      onClick={togglePlayback}
    >
      <svg
        width="10"
        height="10"
        viewBox="0 0 12 12"
        fill="currentColor"
        aria-hidden="true"
      >
        <path d={playing ? "M2 1h3v10H2zM7 1h3v10H7z" : "M2 1v10l9-5z"} />
      </svg>
      {status === "error" ? "Retry" : "Voice"}
    </button>
  );
}

export { Markdown };
