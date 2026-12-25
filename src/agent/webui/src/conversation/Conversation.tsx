import { useAtom, useAtomValue } from "jotai";
import {
  Component,
  useCallback,
  memo,
  useLayoutEffect,
  useMemo,
  useRef,
  type ReactNode,
  type RefObject,
} from "react";
import {
  Attachments,
  CollapsibleLine,
  Markdown,
  Recording,
  StateDetails,
} from "./MessageContent";
import {
  activeStateAtom,
  ImageViewer,
  Thumbnails,
  trapOverlayKey,
  useOverlay,
} from "./overlays";
import {
  markerContent,
  markerType,
  messageImages,
  splitSpeechText,
  timeLabel,
  tokenCount,
} from "./presentation";
import {
  groupConversationItems,
  isContextMarkerMessage,
  isControlMessage,
  messageIdentity,
} from "./projection";
import {
  conversationAtom,
  conversationLiveAtom,
  conversationPrependAtom,
} from "./store";
import { ResultCard } from "./ResultCard";
import { TaskCard } from "./TaskCard";
import { TakeoverCard } from "./TakeoverCard";
import { ToolGroup } from "./ToolGroup";
import { ConversationScroll, useRevealedMessage } from "./useRevealedMessage";
import type { ConversationMessage } from "./types";
import { conversationPagingAtom } from "../runtime/state";

function Message({
  message,
  live,
}: {
  message: ConversationMessage;
  live: boolean;
}) {
  const type = message.type || "assistant";
  // The recording button already plays the user turn's audio attachment.
  const attachments =
    type === "user" && message.audio_file
      ? message.attachments?.filter((item) => item.kind !== "audio")
      : message.attachments;
  const visible = useRevealedMessage(message, live);
  const segments = useMemo(
    () =>
      splitSpeechText(
        visible.content,
        message.status === "streaming" ||
          visible.content !== (message.content || ""),
      ),
    [visible.content, message.content, message.status],
  );
  const role =
    type === "episode_status"
      ? "Task"
      : type === "proactive"
        ? "Aico · Proactive"
        : type === "role_output"
          ? `Role · ${message.role || "agent"}`
          : "Aico";
  return (
    <article
      className={`message ${type}`}
      data-message-id={messageIdentity(message)}
    >
      <div className="message-shell">
        <div className="message-body">
          {type !== "assistant" && type !== "user" && (
            <div className="message-role">{role}</div>
          )}
          <Attachments items={attachments} />
          {visible.reasoning && <CollapsibleLine text={visible.reasoning} />}
          {type === "user" || type === "steer" ? (
            <div className="message-copy">{message.content}</div>
          ) : (
            <div className="message-copy">
              {segments.map((segment, index) =>
                segment.speech ? (
                  <CollapsibleLine
                    key={`speech:${index}`}
                    speech
                    streaming={segment.open}
                    text={segment.text.trim()}
                  />
                ) : segment.text.trim() ? (
                  <Markdown key={`text:${index}`} text={segment.text} />
                ) : null,
              )}
            </div>
          )}
          <div className="message-footer">
            {message.status === "interrupted" && (
              <span className="message-status">Interrupted</span>
            )}
            {message.audio_file ? (
              <Recording
                key={message.audio_file}
                file={message.audio_file}
                duration={message.audio_duration_ms}
              />
            ) : (
              message.source === "voice" && (
                <span className="message-voice" title="Voice message">
                  Voice
                </span>
              )
            )}
            {timeLabel(message.timestamp) && (
              <div className="message-time">{timeLabel(message.timestamp)}</div>
            )}
            {message.usage && (
              <div className="message-usage" title="Reply token usage">
                {(
                  [
                    ["Input", message.usage.input_tokens],
                    ["Output", message.usage.output_tokens],
                    ["Total", message.usage.total_tokens],
                  ] as const
                ).map(([label, value]) => (
                  <span className="message-usage-item" key={label}>
                    {label} {tokenCount(value)}
                  </span>
                ))}
              </div>
            )}
          </div>
        </div>
      </div>
    </article>
  );
}
const MessageRow = memo(Message);

function Marker({ message }: { message: ConversationMessage }) {
  const [active, setActive] = useAtom(activeStateAtom);
  const key = messageIdentity(message);
  const label = markerType(message) === "notice" ? "Notice" : "State";
  const preview =
    markerContent(message)
      .split("\n")
      .find((line) => line.trim()) ||
    (message.attachments?.length ? "attachment" : "");
  return (
    <article
      className={`state-divider ${markerType(message)}-divider${active === key ? " open" : ""}`}
    >
      <div className="state-divider-head">
        <button
          type="button"
          className="state-divider-button"
          aria-controls="stateModal"
          aria-expanded={active === key}
          onClick={() => setActive(active === key ? "" : key)}
        >
          <span className="state-divider-label">{label}</span>
          <span className="state-divider-preview">{preview}</span>
        </button>
        <Thumbnails images={messageImages(message)} />
      </div>
    </article>
  );
}

export function ConversationStateModal() {
  const messages = useAtomValue(conversationAtom);
  const [active, setActive] = useAtom(activeStateAtom);
  const message = messages.find((item) => messageIdentity(item) === active);
  const root = useRef<HTMLDivElement>(null);
  useOverlay(Boolean(message), root);
  useLayoutEffect(() => {
    if (active && !message) setActive("");
  }, [active, message, setActive]);
  const label =
    message && markerType(message) === "notice" ? "Notice" : "State";
  return (
    <div
      className={`state-modal${message ? "" : " hidden"}`}
      id="stateModal"
      hidden={!message}
      role="dialog"
      aria-modal="true"
      aria-labelledby="stateModalTitle"
      ref={root}
      onMouseDown={(event) => {
        if (event.target === event.currentTarget) setActive("");
      }}
      onKeyDown={(event) => trapOverlayKey(event, () => setActive(""))}
    >
      <section className="state-modal-card">
        <div className="state-detail-header">
          <div>
            <div className="message-role" id="stateModalKicker">
              {label} details
            </div>
            <strong id="stateModalTitle">{label}</strong>
          </div>
          <button
            type="button"
            id="stateModalClose"
            className="state-detail-close"
            aria-label="Close state details"
            onClick={() => setActive("")}
          >
            ×
          </button>
        </div>
        <div
          className={`state-detail-body${message?.attachments?.length ? " has-attachments" : ""}`}
          id="stateModalBody"
        >
          {message && <StateDetails message={message} />}
        </div>
      </section>
    </div>
  );
}

class ScrollSnapshot {
  top = 0;
  height = 0;
  focusedEntry: string | null = null;
  capture(element: HTMLElement) {
    this.top = element.scrollTop;
    this.height = element.scrollHeight;
    this.focusedEntry = element.contains(document.activeElement)
      ? document.activeElement?.getAttribute("data-tool-entry-key") || null
      : null;
  }
}

// A class boundary captures scroll measurements before React mutates the DOM.
// Function layout effects run after mutation and cannot measure a prepend.
class ScrollBoundary extends Component<
  {
    messages: ConversationMessage[];
    prepend: boolean;
    sticky: RefObject<boolean>;
    onRender(): void;
    children: ReactNode;
  },
  Record<string, never>,
  ScrollSnapshot | null
> {
  getSnapshotBeforeUpdate(
    previous: Readonly<{ messages: ConversationMessage[] }>,
  ) {
    const element = document.getElementById("conversation");
    if (!element || previous.messages === this.props.messages) return null;
    const snapshot = new ScrollSnapshot();
    snapshot.capture(element);
    return snapshot;
  }
  componentDidUpdate(
    _previous: unknown,
    _state: unknown,
    snapshot: ScrollSnapshot | null,
  ) {
    const element = document.getElementById("conversation");
    if (!element || !snapshot) return;
    if (this.props.prepend)
      element.scrollTop = snapshot.top + element.scrollHeight - snapshot.height;
    else if (this.props.sticky.current)
      element.scrollTop = element.scrollHeight;
    else element.scrollTop = snapshot.top;
    if (snapshot.focusedEntry && !element.contains(document.activeElement)) {
      Array.from(
        element.querySelectorAll<HTMLButtonElement>("[data-tool-entry-key]"),
      )
        .find((button) => button.dataset.toolEntryKey === snapshot.focusedEntry)
        ?.focus({ preventScroll: true });
    }
    queueMicrotask(this.props.onRender);
  }
  render() {
    return this.props.children;
  }
}

export function Conversation() {
  const messages = useAtomValue(conversationAtom);
  const live = useAtomValue(conversationLiveAtom);
  const prepend = useAtomValue(conversationPrependAtom);
  const sticky = useRef(true);
  const paging = useAtomValue(conversationPagingAtom);
  const fillOlder = useCallback(() => {
    const element = document.getElementById("conversation");
    if (
      element &&
      paging?.hasOlder() &&
      element.scrollHeight <= element.clientHeight + 110
    )
      void paging.loadOlder();
  }, [paging]);
  useLayoutEffect(fillOlder, [fillOlder, messages]);
  useLayoutEffect(() => {
    const element = document.getElementById("conversation");
    if (!element) return;
    const scroll = () => {
      sticky.current =
        element.scrollHeight - element.scrollTop - element.clientHeight < 72;
      if (element.scrollTop < 110 && paging?.hasOlder())
        void paging.loadOlder();
    };
    element.addEventListener("scroll", scroll, { passive: true });
    return () => element.removeEventListener("scroll", scroll);
  }, [paging]);
  const items = useMemo(
    () =>
      groupConversationItems(
        messages.filter((message) => !isControlMessage(message)),
      ),
    [messages],
  );
  return (
    <ConversationScroll value={sticky}>
      <ScrollBoundary
        messages={messages}
        prepend={prepend}
        sticky={sticky}
        onRender={fillOlder}
      >
        <div className="conversation-inner">
          <div
            className={`empty-state${items.length ? " hidden" : ""}`}
            id="emptyState"
          >
            <h3>Aico</h3>
            <p>Ask a question or run a task.</p>
          </div>
          <div className="message-list" id="messages">
            {items.map((item) =>
              item.type === "tools" ? (
                <ToolGroup key={`tools:${item.key}`} messages={item.messages} />
              ) : isContextMarkerMessage(item.message) ? (
                <Marker
                  key={messageIdentity(item.message)}
                  message={item.message}
                />
              ) : item.message.type === "card" &&
                item.message.kind === "result" ? (
                <ResultCard
                  key={messageIdentity(item.message)}
                  message={item.message}
                />
              ) : item.message.type === "card" ? (
                <TaskCard
                  key={messageIdentity(item.message)}
                  message={item.message}
                />
              ) : item.message.type === "takeover" && item.message.takeover ? (
                <TakeoverCard
                  key={messageIdentity(item.message)}
                  message={item.message}
                  takeover={item.message.takeover}
                />
              ) : (
                <MessageRow
                  key={messageIdentity(item.message)}
                  message={item.message}
                  live={live && item.message.type === "assistant"}
                />
              ),
            )}
          </div>
        </div>
      </ScrollBoundary>
      <ImageViewer />
    </ConversationScroll>
  );
}
